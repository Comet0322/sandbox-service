# Kind proof: the full service with deploy/strict

Date: 2026-12-10, kind cluster `sandbox-dev` (one node, Kubernetes v1.34.0,
kindnetd `v20250512-df8de77b`), commit `21f4e30`, images `sandbox-service:dev`
`sha256:27d541d93e54`, `sandbox-execd:dev` `sha256:bafff83c0371` (built by
`deploy/dev/up.sh` from this commit).

## Setup

The `deploy/dev` environment stayed up; the strict deployment ran beside it
in namespaces of its own, all deleted afterwards:

- `strict-system`: the service (control and gateway, 2 replicas each) from
  an overlay identical to `deploy/strict/kustomization.yaml` (egress proxy
  deleted) plus `imagePullPolicy: Never`. Postgres: a new database `strict`
  on dev's Postgres. Object store: dev's MinIO, bucket `sandboxes`, prefix
  `strict/`.
- `strict-sandboxes` (Pod Security `restricted`): the strict runtime's pods.
- `strict-gw`: the gateway's stand-in, busybox httpd on `10.244.0.37:8443`
  (pod `gateway`), and pod `other` (`10.244.0.38:8080`), any other pod.

`deploy/strict` files with the placeholders filled for kind (diff against
the committed files):

```
config.yaml:   instance strict; gateway_host sandbox-gateway.strict-system.svc:8081;
               object_store minio.sandbox-system.svc:9000, bucket sandboxes, prefix strict/;
               execd sandbox-execd:dev (Never); network_policy.service_namespace strict-system;
               warm 1 (was 2)
strict-pod.yaml: hostAliases 10.244.0.37 llm-gateway.example.internal; image busybox:1.37.0;
               MODEL_GATEWAY_URL http://llm-gateway.example.internal:8443
egress-gateway.yaml: ipBlock 10.244.0.37/32, port 8443/TCP
```

```sh
EGRESS_PROXY=none DNS_EGRESS=none INGRESS_PORTS=44772 \
RUNTIME_EGRESS=strict=<overlay>/egress-gateway.yaml INSTANCE=strict \
  deploy/namespace/render.sh strict-sandboxes strict-system | kubectl apply -f -
kubectl apply -k <overlay>
```

render.sh gave `sandbox-service-sandboxes` (ingress from the service's pods
on 44772, `egress: []`) and `sandbox-service-egress-strict` (the gateway
rule only). The API and gateway were reached by `kubectl port-forward`; every
sandbox call below went through the API (`OPEN-SANDBOX-API-KEY`) and every
command through the service's gateway to execd (`POST .../port/44772/command`
with the endpoint's `Sandbox-Route-Token`).

## 1. Create; the network_policy check

```
POST /v1/sandboxes {}  -> 202 {"id":"sbxa34577cabf439329e75d7b06",...,"extensions":{"runtime":"strict"}}
GET  /v1/sandboxes/sbxa34577cabf439329e75d7b06 -> Running, generation 1, namespace strict-sandboxes
GET  :9090/v1/admin/health
{"namespaces":[{"namespace":"strict-sandboxes","healthy":true},
  {"namespace":"strict-sandboxes/strict","healthy":true}],"runtimes":[{"runtime":"strict","healthy":true}]}
```

`strict-sandboxes/strict` is the runtime's NetworkPolicy check: healthy, no
reason. Same output after the run.

## 2. Egress from inside the sandbox (execd command)

`/etc/resolv.conf` is `nameserver 127.0.0.1`; `/etc/hosts` has
`10.244.0.37 llm-gateway.example.internal`. Each probe under `timeout 8`
(`wget -q -T 4`, `echo | nc -w 4`, `nslookup -timeout=3`):

```
object store svc minio 10.96.76.108:9000         BLOCKED  wget: download timed out
object store pod 10.244.0.242:9000               BLOCKED  wget: download timed out
kube-dns 10.96.0.10:53/udp                       BLOCKED  ;; connection timed out; no servers could be reached
kube-dns 10.96.0.10:53/tcp                       BLOCKED
kube-dns pod 10.244.0.4:53/udp                   BLOCKED  ;; connection timed out; no servers could be reached
getent hosts kubernetes.default                  BLOCKED  (no answer, killed by timeout)
internet 1.1.1.1:443/tcp                         BLOCKED
other pod strict-gw/other 10.244.0.38:8080       BLOCKED  wget: download timed out
gateway other port 10.244.0.37:8080              BLOCKED
docker host 172.21.0.1:22                        BLOCKED
gateway llm-gateway.example.internal:8443        REACHED  gateway-ok
Kubernetes API 10.96.0.1:443/tcp                 REACHED  connected
Kubernetes API https://10.96.0.1/version         REACHED  "gitVersion": "v1.34.0",
node 172.21.0.2:6443 (API server, own node)      REACHED  "gitVersion": "v1.34.0",
kubelet 172.21.0.2:10250 (own node)              REACHED  connected
```

Control: from `strict-gw/other` (no NetworkPolicy), MinIO
(`10.244.0.242:9000/minio/health/live`) and `1.1.1.1:443` are reached, so
those blocks are the policies'.

**Finding: the Kubernetes API is reachable.** Everything else matches the
design, but the sandbox reaches `10.96.0.1:443` and answers come back
(anonymous `/version`). The Service's endpoint is the node's own address
(`172.21.0.2:6443`), and on this single-node cluster that is the node the
sandbox runs on: kindnet does not apply NetworkPolicy egress to traffic from
a pod to its own node (the kubelet's `:10250` is reached too; a closed port
there is refused at once, while the docker host `172.21.0.1` and closed ports
on other pods time out). The pod holds no ServiceAccount token
(`/var/run/secrets` absent), so the API sees it as anonymous. Whether a
company cluster leaks the same way depends on its CNI and on whether sandbox
pods share nodes with the API server; it should be checked there with the
same probe. `kind-strict-netpol.md` recorded `Kubernetes API 10.96.0.1:443:
BLOCKED` with `wget` over https without `--no-check-certificate`, which also
fails on the certificate: that line is likely a false block.

## 3. Write, pause, resume

```
$ cd /home/work && mkdir -p proj && echo "strict-proof-$(date +%s)" > proj/proof.txt && sha256sum proj/proof.txt
strict-proof-1796862558
7012b091314fc4948ae00f6bca3ae8d6623d96be3c8e139346dc9b527f722485  proj/proof.txt

POST /pause  -> 202; Paused after 1 s   (log: pod strict-e97293b3ec deleted; sandbox paused, bytes 138)
POST /resume -> 202; Running after 6 s, generation 2, new pod strict-8ccb674037 (init container restore)

$ cat /home/work/proj/proof.txt && sha256sum /home/work/proj/proof.txt
strict-proof-1796862558
7012b091314fc4948ae00f6bca3ae8d6623d96be3c8e139346dc9b527f722485  /home/work/proj/proof.txt
```

The snapshot went out and came back with the sandbox pod unable to reach
MinIO (section 2): the service moved it through execd.

## 4. No presigned URL in the pod

On the resumed pod `strict-8ccb674037` (init `restore`, containers `work`,
`execd`):

```
pod JSON (spec, all env, args, annotations) matching x-amz|amz-signature: 0
URLs in the pod JSON: http://llm-gateway.example.internal:8443 (MODEL_GATEWAY_URL)
work  env: HOME HOSTNAME KUBERNETES_* MODEL_GATEWAY_URL PATH PWD SHLVL; X-Amz in env or /proc/1/environ: 0
execd env: EXECD_ACCESS_TOKEN HOME HOSTNAME KUBERNETES_* PATH PWD SHLVL;  X-Amz in env or /proc/1/environ: 0
files with X-Amz-Signature/X-Amz-Credential: execd container (all of / but /proc, /sys): 0;
  work container (/bin /etc /home /lib /root /tmp /usr /var): 0
control logs matching x-amz|signature=: 0
```

`KUBERNETES_SERVICE_HOST` and friends are present although the template sets
`enableServiceLinks: false`: the kubelet always injects the `kubernetes`
Service's variables.

## Cleanup

Sandbox deleted through the API (`DELETE` 204, then `GET` 404, `/snapshots`
empty; the `sandboxes` bucket was empty afterwards, the service removed the
snapshot); namespaces `strict-system`, `strict-sandboxes`, `strict-gw`
deleted; database `strict` dropped; port-forwards stopped.
The `deploy/dev` environment was left running.
