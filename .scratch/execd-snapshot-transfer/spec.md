# Execd 快照傳輸實作與驗證計畫

讓 sandbox-service 經由內部 execd 傳輸 workspace 快照，把 object store 憑證和連線留在 service。保留目前的 `emptyDir`、`tar.zst`、snapshot catalog 和 lifecycle API。公司環境的驗收包含撤掉 sandbox Pod 的 object store egress，並在尖峰下維持 manager 的派工速度。

## 基準與權限

- 實作以遠端已發布的 sandbox-service `v0.4.0`（`3122681`）為基線。相容性驗證涵蓋公司目前的 sandbox-manager `v0.2.0` 和最新發布的 `v0.3.0`（`b80aa8b`）。公司實際 sandbox-service image commit 與 runtime 設定在 canary 前核對。
- Manager `v0.2.0` 的 release notes 記錄搭配 service `v0.3.0` 的驗證。Manager `v0.3.0` 的發布檢查未跑真實 sandbox-service scenarios，將 `v0.3.0` manager 搭配新 service 的實測列為驗收項目。
- 現行 service 已能建立 Pod 並呼叫內部 execd sidecar。Sidecar 和 workload 共用 snapshot volume。Restore 目前由 init container 拿 presigned GET 解壓。新的流程沿用 Pod 層權限，無須新增 `pods/exec`，也無須新增 PVC、CRD 或節點元件。
- 將網路政策變更交給現有 namespace 部署流程。Repo 的 service Role 對 NetworkPolicy 只有讀取權限。先核對 service 至 sidecar 的 ingress、service 至 object store 的 egress 和 Pod 現有的 storage allow rules。程式可先在 kind 驗證，公司的隔離驗收須等 storage allow rules 實際撤除。

程式入口見 [snapshot.go](../../internal/engine/snapshot.go)、[ops.go](../../internal/engine/ops.go)、[kube.go](../../internal/kube/kube.go) 和 [namespace Role](../../deploy/namespace/render.sh)。

## 實作順序

### 1. 傳輸與認證

- 以 operator 管理的 runtime 設定逐步啟用，例如 `snapshot.transport: execd`。第一批公司 runtime 採 `execd: workload` 和 `start: on_bind`，在 config validation 明確檢查。把傳輸模式納入 pod hash 檢查，確認新舊 warm Pod 的採用規則。
- 確認公司釘住的 execd 版本可在**內部 sidecar 完成認證後**下載、上傳和執行固定的打包／解壓命令。檢查 `/files/upload` 的 multipart 解析是否使用暫存，實測 sidecar 的磁碟、body 和 timeout 上限。Service 的 HTTP client 逐段串流、傳遞取消訊號並限制讀取量。先沿用現有檔案 API，依實測決定是否需要替換傳輸端點。
- 用目前 operation lease 和 Pod 身分取得目標，核對 Pod UID 與 sandbox generation。內部 sidecar 使用綁定 sandbox generation 的專用憑證，與 client execd 及 task 的憑證分開。Snapshot staging 放在 sidecar 專用的暫存卷。限制 ingress 來源和 port，確認外部 gateway 路由無法取得 sidecar 的檔案或命令 API。
- 快照含原始碼。公司上線前確認 service 與內部 sidecar 之間有可驗證的傳輸加密及服務身分。現行 service client 使用 HTTP。可沿用已驗證的 mesh mTLS，或由服務本身提供 TLS。NetworkPolicy 負責限制可達性。

### 2. 擷取快照

1. Service 用內部 execd 在 sidecar 暫存區打包。沿用 runtime 設定的 include、exclude 和檔案權限語意。Pause 先停止派新任務。對仍在寫入的 workspace，明確定義靜止點，遇到打包期間檔案變動則失敗或重試。獨立 snapshot API 也要驗證其一致性契約。
2. Service 拉回 archive，以串流計算實際長度和 SHA-256，走 service 的 object store client 上傳。每次擷取使用獨立 object key，限制壓縮後位元組、時間和並行數。上傳完成後，只有仍持有 lease 的操作能持久化 `READY`、大小和 checksum。
3. Pause 繼續走既有狀態機。確認快照已可用，且未因新活動取消，才刪除舊 Pod。失敗保留原 Pod 供使用或重試，清掉部分上傳與暫存。清理只能處理該次 attempt 擁有的 object。

### 3. 還原快照

1. Resume 讀取既有 `READY` 記錄並保留快照引用。建立下一 generation 的新 Pod 和乾淨的 `emptyDir`。Execd 模式省去下載用 init container 和 Pod spec 裡的 URL。
2. 等待 service 專用 execd 可用。拆開目前的 `bind`，先初始化內部 sidecar。Workload execd 等待 `on_bind`，對外 gateway 仍依 `Resuming` 狀態限制流量。
3. Service 從 object store 讀取 archive，經 sidecar 檔案 API 傳到暫存區。驗證實際大小、SHA-256 和完整傳輸，再由固定命令以非 root 身分還原到 snapshot volume。將 archive 當成 sandbox 可控制的資料。解壓器限制展開位元組、檔案數和時間，拒絕越界路徑、越界連結及特殊檔案。保留工作區內合法 symlink 和既有快照所需的權限語意。
4. 將還原完成記錄綁到 Pod UID、generation 和 snapshot ID，再 bind workload 並啟動 daemon。持久化 `Running` 後才解除外部路由限制和釋放 pause snapshot 引用。獨立快照維持原 retention。Manager 繼續等待 daemon 註冊後派工。
5. 傳輸或解壓中斷時，丟掉部分還原的 Pod，用保留的快照在乾淨 volume 重試。若 service 在 bind 送出後重啟，先核對還原記錄和目前綁定，讓接手者能完成狀態更新，避免在已啟動的 workspace 上再次解壓或重啟 daemon。

### 4. 資源控制與觀測

- 以每 replica 的 snapshot transfer 配額起步，記錄整個部署的並行上限。排隊時間也算進 restore 預算，並與 manager 的 `SANDBOX_POD_START_TIMEOUT` 對照。傳輸使用獨立的並行上限和逾時，避免大型 restore 阻塞 lifecycle API。
- 記錄排隊、Pod 就緒、下載／上傳、解壓、bind 和 daemon 註冊的耗時，以及 archive 大小、失敗類型、重試與清理結果。檢查 log、metrics 和 Pod spec 都沒有憑證、presigned URL 或 archive 內容。
- 先量同步恢復時的 service 頻寬、CPU、記憶體及 sidecar 暫存使用量。若搬運流量在合理限流下仍拖慢 lifecycle API，再將資料傳輸移到獨立程序，沿用原本的生命週期和授權流程。

## 驗證矩陣

| 場景 | 驗收條件 |
|---|---|
| 既有快照 | 用目前版本產生 archive，改用 execd 模式恢復。檔案內容、include／exclude、可執行權限及合法 workspace symlink 符合既有語意。 |
| 正常 pause/resume | 舊 Pod 在 `READY` 持久化後刪除。新 Pod 使用同一 sandbox ID 和下一 generation。用 daemon 啟動探針確認首個動作即可讀到還原檔案，manager 只派送一次。另驗證獨立 snapshot 建立與 restore。 |
| 部分失敗與 HA | 分別在上傳完成前、`READY` 落盤前、解壓中、還原完成後、bind 回應遺失後，以及寫入 `Running` 前殺掉 service replica 或中斷連線。接手後無重複啟動，失敗不覆蓋已完成的 snapshot，部分 Pod 和 object 可清理。 |
| Archive 驗證 | 測試 checksum 不符、截斷、解壓超額、過多檔案、越界路徑及不安全連結。Workload 保持未啟動，workspace 以外的檔案未被寫入，原快照可供判定或重試。 |
| 權限與網路 | 用另一個 sandbox、上一代憑證和公開 gateway 請求內部傳輸，全部失敗。撤掉所有選到該 runtime 的 storage allow rules 後，由 sandbox Pod 直接連 object store 應失敗，同時 pause/resume 仍成功。驗證實際 CNI 行為及 transport encryption。 |
| 負載 | 對照舊傳輸。用公司快照的 P50、P95 和最大允許大小，分別跑單次與預期尖峰並行。紀錄 restore 到 daemon 可接任務的 P50/P95/P99、lifecycle API P95、失敗率及 CPU、記憶體、磁碟、網路。 |

先跑 sandbox-service 的 `go vet ./...`、`go test -race ./...`、`test/sdk/fake.sh` 和 kind 的 `test/e2e/run.sh`。新增能涵蓋矩陣缺口的整合測試，再分別接 sandbox-manager `v0.2.0` 和 `v0.3.0` 驗證 keyed task 的 pause、resume 和派工。使用 `v0.3.0` 測 restore 效能時將 `SANDBOX_HOLD_LINGER` 設為 `0`，讓被測任務確實走 pause/resume。

效能門檻先用現行基線與公司 SLO 定稿。暫定 canary 門檻為尖峰 restore P95 至多較基線增加 20%，lifecycle API P95 至多增加 10%，並有足夠餘裕落在既有 start timeout 內。這些是待確認的驗收目標，實測結果寫入 rollout 紀錄。

## 部署與回退

1. 先在 kind 跑完功能、故障注入、網路限制和負載。使用舊快照跨版本還原。
2. 在沒有 Pod storage egress 的專用 namespace 建立公司測試 runtime。更新全部控制面 replica 後再啟用 execd 傳輸。若沿用既有 runtime，先讓進行中的 lifecycle 操作完成，在同一次切換調整 runtime 與 NetworkPolicy。啟用網路檢查時，execd runtime 若仍匹配舊的 storage allow rule，服務會暫停新的 create/resume。
3. 按 runtime 擴大，追蹤失敗率、排隊和 daemon 註冊耗時。回退前先停止新流量並讓進行中的快照操作完成或安全取消。要切回舊傳輸，先確認舊流程所需的 storage egress 已由 namespace 管理方恢復。原 archive 格式保持相容，回退可沿用已產生的快照。

## 第一輪 kind 驗證

- 基礎版本為 sandbox-service `v0.4.0`（`3122681`），測試叢集為獨立的 `snapshot-execd`，Kubernetes `v1.34.0`。
- 原有 presigned 和新 execd 路徑的 pause/resume、獨立 snapshot restore 均通過。Execd runtime 的 Pod 直連 MinIO Service IP 和 Pod IP 都失敗。成功恢復的新 Pod spec 沒有 presigned URL，workload 初次啟動即讀得到還原的 workspace。
- 刪除所有 control replica 後，兩種傳輸都能完成 pause 並 resume。故意改錯 checksum 時 restore 被拒絕並回到 Paused，原快照仍可用，修正 checksum 後成功重試。以 v0.4.0 execd image 的 GNU tar 產生 archive，也用新 helper 驗證了內容、檔案 mode、mtime 和 symlink。
- 兩個並行的 36 MiB 不可有效壓縮的 payload 均通過 SHA-256 驗證。一輪 sample 中，從 resume 到 Running 約 4–5 秒。公司尖峰負載、daemon 註冊時間和 P95 仍待量測。
- `go vet ./...`、`go test -race ./...`、假服務的 Go 和 Python SDK 契約測試，以及對 kind PostgreSQL 執行的 store、runtimes、API 測試均通過。兩個 manager tag 的 sandbox client 和 core 測試通過。完整的 Multica 派工相容性與公司 transport encryption 仍待驗證。
- Kind 回歸測試分批通過。`TestSnapshotPauseResume` 修正測試 client 的 runtime 指定後重跑通過。`TestResolve` 需要先將 `multica-sandbox-pod:kube-fake` 載入新的 kind 叢集，補齊後重跑通過。

## multica-locked 的 kind 派工驗證

- 在獨立 kind 叢集 `locked-snapshot` 使用實際的 `multica-locked` Pod template、Multica v0.11.0 backend 和 daemon。啟用 `snapshot.transport: execd`，workspace 快照範圍沿用 `workspaces`、`.claude` 和 `.cache`。測試代理將驗證用 Git repo 固定寫入 `/home/pod/workspaces`，讓它落在這個快照範圍內。
- 分別從 manager `v0.2.0` 與 `v0.3.0` tag 的原始碼執行同一個 keyed issue 測試。每版各完成三個 task，且每個 task 只派送一次。第一個 task 建立未 push 的 commit，pause 後原 Pod 刪除。第二個 task 在同一 sandbox ID 的第二代 Pod 找到同一 commit。第二次 pause 後重啟 manager，第三個 task 由第三代 Pod 完成並看到同一 commit。測試關閉 linger。
- Locked Pod 到 MinIO Service IP 和 Pod IP 都連線逾時，到 sandbox gateway 的健康端點和 package mirror 則成功。本輪驗證 lifecycle、派工及網路邊界，gateway 上的模型、MCP、GitLab 操作由各自的測試覆蓋。
- 首輪在真實 workspace 才遇到打包返回 1 的失敗。Execd 模式現在會重新列檔並最多重試兩次。重試後仍有檔案變動時回報失敗，保留源 Pod 供既有失敗流程處理。重試和持續變動都有回歸測試。`go vet ./...` 與 `go test -race ./...` 通過。
