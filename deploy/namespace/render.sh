#!/usr/bin/env sh
# Prints the objects one sandbox namespace needs, to pipe into kubectl apply:
#   - Role and RoleBinding: the service's ServiceAccount may create, delete,
#     get, list and watch pods there, and read the anchor Deployment;
#   - the anchor Deployment (no replicas) the pods name as their owner;
#   - NetworkPolicies: sandbox pods accept traffic only from the service's
#     pods, and reach only DNS and the object store, plus their runtime's
#     own egress: RUNTIME_EGRESS (space separated runtime=file pairs, each
#     file a YAML list of NetworkPolicy egress rules) gives each named
#     runtime's pods, and only those (selected by the sandbox-service/runtime
#     label), a NetworkPolicy of its own. NetworkPolicies add up per pod, so a
#     runtime gets the base egress plus its own and never another runtime's.
#     INSTANCE (config.yaml's instance) narrows those policies to that
#     deployment's pods, for namespaces two deployments share.
#     EXTRA_EGRESS_FILE, the same kind of list, still applies to every
#     sandbox pod in the namespace: never put the model (LLM) gateway in it;
#   - the ServiceAccounts named in SANDBOX_SERVICE_ACCOUNTS (space separated),
#     for runtimes whose pods carry their own identity in a mesh (a template's
#     serviceAccountName). They hold no token and no permissions.
#
#   deploy/namespace/render.sh SANDBOX_NS SERVICE_NS | kubectl apply -f -
#
# Object store egress: OBJECT_STORE_NAMESPACE (+ OBJECT_STORE_PORT, default
# 9000) for one inside the cluster, or OBJECT_STORE_CIDR for one outside.
set -eu
ns=${1:?sandbox namespace}
svc=${2:?service namespace}
port=${OBJECT_STORE_PORT:-9000}
set -f # service account names, not patterns
label() { # name what: refuses anything but a DNS-1123 label
	case $1 in
	'' | *[!a-z0-9-]* | -* | *-) echo "render.sh: $2 '$1' is not a DNS-1123 label" >&2; exit 1 ;;
	esac
}
for sa in ${SANDBOX_SERVICE_ACCOUNTS:-}; do label "$sa" "service account"; done
[ -z "${INSTANCE:-}" ] || label "$INSTANCE" "instance"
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
  egress:
    - to:
        - namespaceSelector: {}
          podSelector: {matchLabels: {k8s-app: kube-dns}}
      ports: [{port: 53, protocol: UDP}, {port: 53, protocol: TCP}]
EOF
if [ -n "${OBJECT_STORE_NAMESPACE:-}" ]; then
cat <<EOF
    - to:
        - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: $OBJECT_STORE_NAMESPACE}}
      ports: [{port: $port, protocol: TCP}]
EOF
elif [ -n "${OBJECT_STORE_CIDR:-}" ]; then
cat <<EOF
    - to:
        - ipBlock: {cidr: $OBJECT_STORE_CIDR}
      ports: [{port: $port, protocol: TCP}]
EOF
fi
if [ -n "${EXTRA_EGRESS_FILE:-}" ]; then
	rules "$EXTRA_EGRESS_FILE"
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
