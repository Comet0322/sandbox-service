#!/usr/bin/env bash
# Builds the images, loads them into the kind cluster and deploys the
# service with Postgres, MinIO and three sandbox namespaces (sbx-a and sbx-b
# with RBAC, sbx-c without). Rerunning keeps the secrets and redeploys.
#
#   deploy/dev/up.sh
#
# Control rolls out with a rolling update (deploy/service). CONTROL_RECREATE=1
# deploys it with Recreate instead (deploy/dev-recreate): to upgrade an
# environment that runs v0.1.0 (docs/DEPLOYMENT.md "Upgrading from v0.1.0").
#
# KIND names the kind binary (or a stand-in that can "load docker-image");
# KIND_CLUSTER the cluster (default sandbox-dev). MINIO_BINARY, when set, is
# a prebuilt minio server copied into the image instead of building it.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
kind=${KIND:-kind}
cluster=${KIND_CLUSTER:-sandbox-dev}
svc=sandbox-system
# Secrets per cluster: .state for sandbox-dev, .state-<cluster> for another.
state=$here/.state; [ "${KIND_CLUSTER:-sandbox-dev}" = sandbox-dev ] || state=$state-$KIND_CLUSTER
mkdir -p "$state" && chmod 700 "$state"

echo "== images"
docker build -q -t sandbox-service:dev "$root" >/dev/null
docker build -q -t sandbox-execd:dev -f "$root/Dockerfile.execd" "$root" >/dev/null
docker build -q -t egress-proxy:dev -f "$root/Dockerfile.egress-proxy" "$root" >/dev/null
if [ -n "${MINIO_BINARY:-}" ]; then
	ctx=$(mktemp -d)
	cp "$MINIO_BINARY" "$ctx/minio"
	printf 'FROM alpine:3.22\nCOPY minio /usr/local/bin/minio\nUSER 65532:65532\nENTRYPOINT ["/usr/local/bin/minio"]\n' >"$ctx/Dockerfile"
	docker build -q -t sandbox-dev-minio:dev "$ctx" >/dev/null
	rm -rf "$ctx"
elif ! docker image inspect sandbox-dev-minio:dev >/dev/null 2>&1; then
	docker build -q -t sandbox-dev-minio:dev -f "$here/Dockerfile.minio" "$here" >/dev/null
fi
for img in busybox:1.37.0 node:22-slim postgres:16; do
	docker image inspect "$img" >/dev/null 2>&1 || docker pull -q "$img" >/dev/null
done
"$kind" load docker-image --name "$cluster" sandbox-service:dev sandbox-execd:dev egress-proxy:dev sandbox-dev-minio:dev busybox:1.37.0 node:22-slim postgres:16 >/dev/null

echo "== namespaces"
for ns in $svc sbx-a sbx-b sbx-c; do
	kubectl create namespace "$ns" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
done
for ns in sbx-a sbx-b sbx-c; do
	kubectl label namespace "$ns" --overwrite pod-security.kubernetes.io/enforce=restricted pod-security.kubernetes.io/warn=restricted >/dev/null
done
# A stand-in for the model (LLM) gateway, in a namespace of its own: only the
# runtimes whose egress names it reach it (the multica runtime, below).
kubectl create namespace sandbox-dev-llm --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n sandbox-dev-llm apply -f - >/dev/null <<'LLM'
apiVersion: apps/v1
kind: Deployment
metadata: {name: llm}
spec:
  selector: {matchLabels: {app: llm}}
  template:
    metadata: {labels: {app: llm}}
    spec:
      automountServiceAccountToken: false
      securityContext: {runAsNonRoot: true, runAsUser: 65532, seccompProfile: {type: RuntimeDefault}}
      containers:
        - name: llm
          image: busybox:1.37.0
          command: ["sh", "-c", "mkdir -p /tmp/www && echo llm-ok > /tmp/www/index.html && exec httpd -f -p 8080 -h /tmp/www"]
          securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: ["ALL"]}}
---
apiVersion: v1
kind: Service
metadata: {name: llm}
spec:
  selector: {app: llm}
  ports: [{port: 8080}]
LLM
# Each runtime's own egress (render.sh RUNTIME_EGRESS), on the host at the
# kind network's gateway: multica pods reach sandbox-manager's e2e manager
# and the model gateway's stand-in; oma pods reach OMA (8792) and never the
# model gateway, though both runtimes share sbx-b.
gw=$(docker network inspect kind -f '{{range .IPAM.Config}}{{if .Gateway}}{{.Gateway}} {{end}}{{end}}' | tr ' ' '\n' | grep -m1 '\.')
printf -- '- to: [{ipBlock: {cidr: %s/32}}]\n  ports: [{port: 8796, protocol: TCP}]\n- to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: sandbox-dev-llm}}}]\n  ports: [{port: 8080, protocol: TCP}]\n' "$gw" >"$state/egress-multica.yaml"
printf -- '- to: [{ipBlock: {cidr: %s/32}}]\n  ports: [{port: 8792, protocol: TCP}]\n' "$gw" >"$state/egress-oma.yaml"
# Every sandbox pod reaches the egress proxy. Until the NetworkPolicies
# close direct egress (PR1d), generic pods also reach the internet directly
# on 80 and 443: the baseline the proxy's added latency is measured against.
printf -- '- to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: %s}}, podSelector: {matchLabels: {app.kubernetes.io/component: egress-proxy}}}]\n  ports: [{port: 3128, protocol: TCP}]\n' "$svc" >"$state/egress-proxy.yaml"
printf -- '- to: [{ipBlock: {cidr: 0.0.0.0/0, except: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16]}}]\n  ports: [{port: 80, protocol: TCP}, {port: 443, protocol: TCP}]\n' >"$state/egress-generic.yaml"
for ns in sbx-a sbx-b; do
	# The oma runtime's pods (sbx-b) run under their own service account.
	SANDBOX_SERVICE_ACCOUNTS=$([ "$ns" = sbx-b ] && echo oma-sandbox || true) \
	RUNTIME_EGRESS="multica=$state/egress-multica.yaml oma=$state/egress-oma.yaml generic=$state/egress-generic.yaml" INSTANCE=dev \
	EXTRA_EGRESS_FILE=$state/egress-proxy.yaml \
	OBJECT_STORE_NAMESPACE=$svc "$root/deploy/namespace/render.sh" "$ns" "$svc" | kubectl apply -f - >/dev/null
done
sed "s|MANAGER_HOST|$gw|" "$here/multica-pod.yaml.in" >"$here/multica-pod.yaml"

echo "== secrets"
gen() { [ -s "$state/$1" ] || (umask 077 && openssl rand -hex "${2:-32}" >"$state/$1"); }
for f in master-key payload-key client-e2e client-e2e-other client-oma client-manager client-resolver client-egress-proxy postgres-password s3-secret-key; do gen "$f"; done
[ -s "$state/s3-access-key" ] || (umask 077 && echo "sandbox-$(openssl rand -hex 4)" >"$state/s3-access-key")
(umask 077 && printf 'postgres://sandbox:%s@postgres.%s.svc:5432/sandbox?sslmode=disable' "$(cat "$state/postgres-password")" "$svc" >"$state/database-url")
kubectl -n $svc create secret generic sandbox-dev-infra --dry-run=client -o yaml \
	--from-file=postgres-password="$state/postgres-password" --from-file=s3-access-key="$state/s3-access-key" \
	--from-file=s3-secret-key="$state/s3-secret-key" | kubectl apply -f - >/dev/null
kubectl -n $svc create secret generic sandbox-service-secrets --dry-run=client -o yaml \
	--from-file=database-url="$state/database-url" --from-file=master-key="$state/master-key" \
	--from-file=payload-key="$state/payload-key" --from-file=s3-access-key="$state/s3-access-key" \
	--from-file=s3-secret-key="$state/s3-secret-key" --from-file=client-e2e="$state/client-e2e" \
	--from-file=client-e2e-other="$state/client-e2e-other" --from-file=client-oma="$state/client-oma" \
	--from-file=client-manager="$state/client-manager" --from-file=client-resolver="$state/client-resolver" \
	--from-file=client-egress-proxy="$state/client-egress-proxy" | kubectl apply -f - >/dev/null
kubectl -n $svc create secret generic egress-proxy-secrets --dry-run=client -o yaml \
	--from-file=resolver-key="$state/client-egress-proxy" | kubectl apply -f - >/dev/null

echo "== deploy"
overlay=$here
[ "${CONTROL_RECREATE:-}" = 1 ] && overlay=$root/deploy/dev-recreate
kubectl apply -k "$overlay" >/dev/null
kubectl -n $svc rollout status statefulset/postgres --timeout=180s >/dev/null
kubectl -n $svc rollout status deployment/minio --timeout=180s >/dev/null
kubectl -n $svc rollout restart deployment/sandbox-service deployment/sandbox-gateway deployment/egress-proxy >/dev/null
kubectl -n $svc rollout status deployment/sandbox-service --timeout=240s >/dev/null
kubectl -n $svc rollout status deployment/sandbox-gateway --timeout=240s >/dev/null
kubectl -n $svc rollout status deployment/egress-proxy --timeout=240s >/dev/null
echo "ready: API on svc/sandbox-service:8080, gateway on svc/sandbox-gateway:8081, egress proxy on svc/egress-proxy:3128 (namespace $svc); secrets in $state"
