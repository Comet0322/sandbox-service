# 嚴格版沙箱（strict）

**在公司內部部署這個服務時，必須使用這個嚴格版本。** `deploy/examples` 的設定會經由
egress proxy 開放沙箱連到網際網路，只適合公司外部或測試用途。

嚴格版的沙箱只能連到一個地方：一個指定的 gateway（例如公司的模型/LLM gateway），經由
`hostAliases` 寫死的位址。沒有 DNS，也連不到物件儲存：快照的每個 byte 都由服務自己經 execd
搬運。進入沙箱的連線只接受來自本服務的 pod，而且只能連到 execd 的 port。

## 檔案

| 檔案 | 用途 |
| --- | --- |
| `config.yaml` | 服務設定：沒有 `egress_proxy`，有 `network_policy`，有一個 `strict` runtime（`infra_egress: egress-gateway.yaml`），沒有 `image_override`。 |
| `egress-gateway.yaml` | 唯一一條額外的出站規則：gateway 的位址和 port。它同時是 runtime 的 `infra_egress`，也是 render.sh 的 `RUNTIME_EGRESS`。 |
| `strict-pod.yaml` | runtime 的 pod 範本：沒有 ServiceAccount token、沒有 service links、不注入 Istio、沒有 DNS（`dnsPolicy: None`，nameserver 是沒人在聽的 `127.0.0.1`）、用 `hostAliases` 指到 gateway。 |
| `kustomization.yaml` | 服務本身的 overlay，刪掉 egress proxy 的 Deployment、Service 和 ServiceAccount。 |

## 允許什麼

出站（沙箱 pod 連出去）：

- **gateway**：只有 `egress-gateway.yaml` 寫的那一個位址和 port。就這樣。

沒有 DNS（`DNS_EGRESS=none`，pod 範本的 nameserver 是沒人在聽的 `127.0.0.1`），沒有物件儲存：pause 時服務經
execd 的檔案 API 把封存檔下載回來再串流到物件儲存，resume 時把它串流進 restore init
container 裡的 execd 再解開（`internal/engine/snapshot.go`）。沙箱 pod 拿不到任何物件儲存的
URL 或憑證。

入站（連到沙箱 pod）：

- 只接受服務自己的 pod（`app.kubernetes.io/name: sandbox-service`，在服務的 namespace），
  也就是 gateway 和 control 兩種 pod，而且只到 `INGRESS_PORTS` 列的 port。
  - gateway 轉送 client 的 execd 請求和 runtime 宣告的 `ports`。
  - control 也要連 execd：檢查 pod 是否 ready、綁定 sandbox、pause 時下快照指令。
    所以 control 不能拿掉。
- `INGRESS_PORTS` 一般填 `44772`（execd）。`execd: workload` 的 runtime 再加 `44773`
  （服務用的 sidecar execd）。runtime 有 `ports` 時，把它們也加上（範圍寫成 `45000-64999`）。

## 擋掉什麼

- 網際網路：沒有 egress proxy（不部署，pod 也沒有 `HTTP_PROXY`），NetworkPolicy 也沒有任何
  通往外部的規則。
- 叢集裡的其他服務，包括 Kubernetes API、同 namespace 的其他 pod、其他 namespace。
- gateway 的其他 port、其他位址，包括物件儲存和 DNS。
- create 帶 `networkPolicy`（runtime 沒有 `egress`，回 400）。
- client 自己帶 image（沒有 `image_override`）。
- 從服務以外的 pod 連進沙箱，或連到 `INGRESS_PORTS` 以外的 port。

如果有人在沙箱的 namespace 多加一條 NetworkPolicy 讓沙箱連到更多地方，control 會發現
（`network_policy` 檢查），之後這個 runtime 的 create 和 resume 都回 503
`RUNTIME_UNHEALTHY`，直到那條 policy 被刪掉。

## 操作者要填什麼

所有標 `PLACEHOLDER` 的地方，最重要的是：

1. **gateway**：`egress-gateway.yaml` 的 `cidr`（一個 `/32`；gateway 有多個 IP 就每個
   IP 一條規則，不要用會涵蓋其他主機的網段）和 port。gateway 在叢集內的話，改用檔案裡註解的
   namespace + pod selector 寫法。`strict-pod.yaml` 的 `hostAliases` 和 `MODEL_GATEWAY_URL`
   要跟它一致。
2. **namespace**：服務的 namespace（`sandbox-system`）和沙箱的 namespace
   （`strict-sandboxes`）。沙箱的 namespace 只放 strict runtime，不放其他 runtime。
3. **物件儲存**：`object_store`。只有服務連得到，沙箱 pod 連不到。
4. image、`gateway_host`、client 的 key、`instance`。

## 部署

```sh
# 1. 每個沙箱 namespace：Role、anchor、NetworkPolicy（沒有 proxy、沒有 DNS，入站只到 execd）
EGRESS_PROXY=none DNS_EGRESS=none INGRESS_PORTS=44772 \
RUNTIME_EGRESS=strict=deploy/strict/egress-gateway.yaml INSTANCE=prod \
  deploy/namespace/render.sh strict-sandboxes sandbox-system | kubectl apply -f -

# 2. 服務本身（沒有 egress proxy）
kubectl apply -k deploy/strict   # 或你部署 repo 裡的這份 overlay
```

render.sh 的參數要和 `config.yaml` 的 `network_policy` 一致（`service_namespace`），
`RUNTIME_EGRESS` 的檔案就是 runtime 的 `infra_egress`。
`INSTANCE` 就是 `config.yaml` 的 `instance`。

## 怎麼驗證

先確認 policy 都在、runtime 是健康的：

```sh
kubectl get networkpolicy -n strict-sandboxes
# sandbox-service-sandboxes、sandbox-service-egress-strict 兩條
kubectl -n sandbox-system port-forward deploy/sandbox-service 9090 &
curl -s localhost:9090/v1/admin/health   # strict 這個 runtime 沒有 reason
kubectl get deploy,svc -n sandbox-system | grep egress-proxy   # 應該沒有輸出
```

建一個 sandbox（用 API），找到它的 pod，從 pod 裡面試連線（workload image 裡要有
`curl`；沒有的話換 `wget -T 5`）：

```sh
POD=$(kubectl get pod -n strict-sandboxes -l sandbox-service/runtime=strict \
  -o jsonpath='{.items[0].metadata.name}')
x() { kubectl exec -n strict-sandboxes "$POD" -c work -- sh -c "$1"; }

x 'env | grep -i _proxy'                                   # 沒有輸出
x 'nslookup example.com'                                    # 擋掉：沒有 DNS
x 'curl -sS -m 5 -o /dev/null -w "%{http_code}\n" https://llm-gateway.example.internal/'  # 允許：有 HTTP 狀態碼
x 'curl -sS -m 5 https://example.com/'                     # 擋掉：timeout
x 'curl -sS -m 5 -k https://kubernetes.default.svc/'       # 擋掉：timeout
x 'curl -sS -m 5 http://sandbox-service.sandbox-system.svc:8080/'  # 擋掉：timeout
```

入站：服務以外的 pod 連不到 execd：

```sh
IP=$(kubectl get pod -n strict-sandboxes "$POD" -o jsonpath='{.status.podIP}')
kubectl run -n sandbox-system np-probe --rm -i --restart=Never --image=busybox:1.37.0 \
  -- wget -q -T 3 -O- "http://$IP:44772/ping"   # 擋掉：timeout（這個 pod 沒有服務的 label）
```

檢查本身：加一條更寬的 policy，create 應該回 503，刪掉後恢復：

```sh
kubectl apply -n strict-sandboxes -f - <<'EOF'
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: too-wide}
spec:
  podSelector: {}
  policyTypes: [Egress]
  egress: [{}]
EOF
curl -s localhost:9090/v1/admin/health   # strict: NetworkPolicy strict-sandboxes/too-wide ...
kubectl delete networkpolicy -n strict-sandboxes too-wide
```

不需要整套服務、只驗證 NetworkPolicy 本身的做法和結果記在
`docs/evidence/kind-strict-netpol.md`（kind 叢集 `sandbox-dev`）。

最後把測試建的 sandbox 刪掉，`port-forward` 關掉。

## 已知限制

- **CNI 必須執行 NetworkPolicy。** Calico、Cilium 會；flannel 不會；kind 的 kindnet 舊版
  不會，新版（kind v0.24 起）會。不會執行的 CNI 上，這些 policy 存在但沒有效果，沙箱什麼都
  連得到，而且服務的檢查不會發現（它只讀 policy，不測連線）。部署後一定要跑上面的驗證。
  本機 `sandbox-dev` 的 kindnetd `v20250512-df8de77b` 有執行（見 evidence）。
- **沙箱連得到自己所在 node 上的 Kubernetes API 和 kubelet。** NetworkPolicy 規定 pod 連到
  自己所在 node 的流量一律放行，所以 API server 或 kubelet（:10250）跟沙箱在同一個 node 時擋不掉
  （kind 實測：`docs/evidence/kind-strict-full.md`）。沙箱沒有 token，只能匿名存取，這條路也
  通不到公司外面。叢集管理者要確認：API server 關掉匿名存取（`--anonymous-auth=false`）或只開
  健康檢查，kubelet 不接受匿名請求（kubeadm 預設）；或用 Calico／Cilium 的 host 端規則擋掉。
- **gateway 是唯一的出口。** 沙箱可以送任何東西給 gateway。gateway 必須驗證呼叫者，而且不能
  替沙箱去抓任意 URL（不能是開放的 proxy 或有 fetch 工具），否則它就是通往外面的路。
- **入站只有 render.sh 的 policy 管。** 服務的檢查只看出站規則；有人加一條入站 policy 讓
  其他 pod 連進沙箱，不會被發現。沙箱 namespace 的 NetworkPolicy 寫入權限要只給部署的人。
- **idlePolicy 的 activeProbe** 只能用 `INGRESS_PORTS` 裡的 port；其他 port 的 probe 會連
  不到，服務會當成「還在忙」而不自動 pause（fail-safe）。
- `INGRESS_PORTS` 的範圍（`endPort`）需要 Kubernetes 1.25 以上。
