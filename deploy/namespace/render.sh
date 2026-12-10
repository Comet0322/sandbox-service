#!/usr/bin/env sh
# Prints the objects one sandbox namespace needs, to pipe into kubectl apply:
#   - Role and RoleBinding: the service's ServiceAccount may create, delete,
#     get, list and watch pods there, read the anchor Deployment, and get,
#     list and watch NetworkPolicies (read only: config.yaml's
#     network_policy checks them);
#   - the anchor Deployment (no replicas) the pods name as their owner;
#   - NetworkPolicies: sandbox pods accept traffic only from the service's
#     pods (on INGRESS_PORTS only, when given: space separated ports or
#     ranges such as 44772 45000-64999), and reach only DNS (none with
#     DNS_EGRESS=none: deploy/strict) and the egress proxy (its pods in
#     SERVICE_NS, port PROXY_PORT, default 3128; none with EGRESS_PROXY=none,
#     for a service without egress_proxy: deploy/strict), plus their
#     runtime's infra: RUNTIME_EGRESS (space separated runtime=file pairs, each
#     file a YAML list of NetworkPolicy egress rules) gives each named
#     runtime's pods, and only those (selected by the sandbox-service/runtime
#     label), a NetworkPolicy of its own. NetworkPolicies add up per pod, so a
#     runtime gets the base egress plus its own and never another runtime's.
#     INSTANCE (config.yaml's instance) narrows those policies to that
#     deployment's pods, for namespaces two deployments share. A runtime's
#     file is also its infra_egress in config.yaml. The internet is reached
#     through the proxy only: no file gives it;
#   - the ServiceAccounts named in SANDBOX_SERVICE_ACCOUNTS (space separated),
#     for runtimes whose pods carry their own identity in a mesh (a template's
#     serviceAccountName). They hold no token and no permissions.
#
#   deploy/namespace/render.sh SANDBOX_NS SERVICE_NS | kubectl apply -f -
#
# Sandbox pods never reach the object store: the service moves snapshots
# through execd itself.
set -eu
ns=${1:?sandbox namespace}
svc=${2:?service namespace}
proxy_port=${PROXY_PORT:-3128}
if [ -n "${EXTRA_EGRESS_FILE:-}" ]; then
	echo "render.sh: EXTRA_EGRESS_FILE is gone: give each runtime its infra in RUNTIME_EGRESS (and infra_egress)" >&2
	exit 1
fi
if [ -n "${OBJECT_STORE_NAMESPACE:-}${OBJECT_STORE_CIDR:-}${OBJECT_STORE_PORT:-}" ]; then
	echo "render.sh: OBJECT_STORE_* are gone: sandbox pods no longer reach the object store" >&2
	exit 1
fi
case $proxy_port in '' | *[!0-9]*) echo "render.sh: PROXY_PORT '$proxy_port' is not a port" >&2; exit 1 ;; esac
case ${EGRESS_PROXY:-on} in on | none) ;; *) echo "render.sh: EGRESS_PROXY '$EGRESS_PROXY' is not on or none" >&2; exit 1 ;; esac
case ${DNS_EGRESS:-on} in on | none) ;; *) echo "render.sh: DNS_EGRESS '$DNS_EGRESS' is not on or none" >&2; exit 1 ;; esac
isport() { # n: 1 to 65535
	case $1 in '' | *[!0-9]* | 0*) return 1 ;; esac
	[ "${#1}" -le 5 ] && [ "$1" -le 65535 ]
}
set -f # service account names, not patterns
label() { # name what: refuses anything but a DNS-1123 label
	case $1 in
	'' | *[!a-z0-9-]* | -* | *-) echo "render.sh: $2 '$1' is not a DNS-1123 label" >&2; exit 1 ;;
	esac
}
for sa in ${SANDBOX_SERVICE_ACCOUNTS:-}; do label "$sa" "service account"; done
[ -z "${INSTANCE:-}" ] || label "$INSTANCE" "instance"
ingress_ports=""
for p in ${INGRESS_PORTS:-}; do
	case $p in
	*-*)
		lo=${p%%-*} hi=${p#*-}
		{ isport "$lo" && isport "$hi" && [ "$lo" -lt "$hi" ]; } || { echo "render.sh: INGRESS_PORTS entry '$p' is not a port or a range lo-hi" >&2; exit 1; }
		ingress_ports="$ingress_ports{port: $lo, endPort: $hi, protocol: TCP}, " ;;
	*)
		isport "$p" || { echo "render.sh: INGRESS_PORTS entry '$p' is not a port or a range lo-hi" >&2; exit 1; }
		ingress_ports="$ingress_ports{port: $p, protocol: TCP}, " ;;
	esac
done
seen=" "
for pair in ${RUNTIME_EGRESS:-}; do
	case $pair in
	*=?*) ;;
	*) echo "render.sh: RUNTIME_EGRESS entry '$pair' is not runtime=file" >&2; exit 1 ;;
	esac
	label "${pair%%=*}" "runtime"
	case $seen in *" ${pair%%=*} "*) echo "render.sh: runtime ${pair%%=*} is named twice in RUNTIME_EGRESS" >&2; exit 1 ;; esac
	seen="$seen${pair%%=*} "
	[ -r "${pair#*=}" ] || { echo "render.sh: cannot read ${pair#*=} for runtime ${pair%%=*}" >&2; exit 1; }
done
# Egress rules, indented under a policy's egress:, always newline-terminated.
rules() { awk '{ print "    " $0 }' "$1"; }
cat <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: sandbox-service, namespace: $ns}
rules:
  - apiGroups: [""]
    resources: [pods]
    verbs: [create, delete, get, list, watch]
  - apiGroups: [apps]
    resources: [deployments]
    resourceNames: [sandbox-pods]
    verbs: [get]
  - apiGroups: [networking.k8s.io]
    resources: [networkpolicies]
    verbs: [get, list, watch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: sandbox-service, namespace: $ns}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: sandbox-service}
subjects:
  - {kind: ServiceAccount, name: sandbox-service, namespace: $svc}
---
# The anchor: never runs anything. The service's pods here name it as their
# owner, so tools that follow owners show them under it and deleting it
# deletes them.
apiVersion: apps/v1
kind: Deployment
metadata: {name: sandbox-pods, namespace: $ns}
spec:
  replicas: 0
  selector: {matchLabels: {app.kubernetes.io/name: sandbox-pods-anchor}}
  template:
    metadata: {labels: {app.kubernetes.io/name: sandbox-pods-anchor}}
    spec:
      automountServiceAccountToken: false
      securityContext: {runAsNonRoot: true, runAsUser: 65532, seccompProfile: {type: RuntimeDefault}}
      containers:
        - name: anchor
          image: registry.k8s.io/pause:3.10
          securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: ["ALL"]}}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: sandbox-service-sandboxes, namespace: $ns}
spec:
  podSelector:
    matchLabels: {app.kubernetes.io/managed-by: sandbox-service}
  policyTypes: [Ingress, Egress]
  ingress:
    - from:
        - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: $svc}}
          podSelector: {matchLabels: {app.kubernetes.io/name: sandbox-service}}
EOF
[ -z "$ingress_ports" ] || echo "      ports: [${ingress_ports%, }]"
# With neither DNS nor the proxy, "egress: []": no egress at all.
if [ "${DNS_EGRESS:-on}" = none ] && [ "${EGRESS_PROXY:-on}" = none ]; then
	echo "  egress: []"
else
	echo "  egress:"
fi
if [ "${DNS_EGRESS:-on}" = on ]; then
cat <<EOF
    - to:
        - namespaceSelector: {}
          podSelector: {matchLabels: {k8s-app: kube-dns}}
      ports: [{port: 53, protocol: UDP}, {port: 53, protocol: TCP}]
EOF
fi
if [ "${EGRESS_PROXY:-on}" = on ]; then
cat <<EOF
    - to:
        - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: $svc}}
          podSelector: {matchLabels: {app.kubernetes.io/name: egress-proxy, app.kubernetes.io/part-of: sandbox-service}}
      ports: [{port: $proxy_port, protocol: TCP}]
EOF
fi
for pair in ${RUNTIME_EGRESS:-}; do
	rt=${pair%%=*}
cat <<EOF
---
# The $rt runtime's own egress: its pods only.
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: sandbox-service-egress-$rt, namespace: $ns}
spec:
  podSelector:
    matchLabels: {app.kubernetes.io/managed-by: sandbox-service, sandbox-service/runtime: $rt${INSTANCE:+, sandbox-service/instance: $INSTANCE}}
  policyTypes: [Egress]
  egress:
EOF
	rules "${pair#*=}"
done
for sa in ${SANDBOX_SERVICE_ACCOUNTS:-}; do
cat <<EOF
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: $sa, namespace: $ns}
automountServiceAccountToken: false
EOF
done
