# 在背景寫入停止後才 pause Multica sandbox

Status: ready-for-agent

## 問題

Claude Code 結束只表示本次任務結束。子程序、dev server 或 watcher 可能繼續執行並寫入 snapshot volume。Manager 目前會在 keyed task 完成後請 service pause。Execd 用 tar 擷取檔案，沒有跨檔案的一致性保證。Tar 返回 0 時，仍可能把有依賴關係的兩份檔案擷取在不同時間點。

`multica-locked` 的第一輪 kind 測試曾在派工成功後遇到打包返回 1，當時的日誌沒有識別哪個程序或檔案造成失敗。現有修正對 GNU tar 返回 1 最多重試兩次。Manager `v0.2.0` 在該次 pause 失敗後放棄保留 sandbox。後續 kind 測試用 `v0.2.0`、`v0.3.0` 都通過正常的三次 keyed 派工，包含中途重啟 manager。持續背景寫入的情境仍待驗證。 [實作與 kind 驗證紀錄](../spec.md#multica-locked-的-kind-派工驗證)

## 接手範圍

- 從包含 `feat(snapshot): move object store transfers behind execd` 的 `execd-snapshot-transfer` 分支開始。先用真實 Multica daemon 和測試代理，重現任務完成後，仍有背景程序在 runtime 宣告的 workspace 下持續寫入。
- 追蹤任務完成到 pause 的現有訊號，並驗證 daemon／execd 能取得的程序所有權和 Pod 的程序隔離。把 `task completed` 與可以擷取 workspace 的狀態分開。對確實可追蹤的寫入者，等它完成或透過受管理的關閉流程停止，再開始打包。記錄可保證的範圍。
- 定義 bounded timeout 和重試行為。若無法確認受管理的寫入者已停止，對採用新契約的 runtime 回報可重試的 pause 失敗，保留現有 Pod 與 workspace。Manager 遇到此原因時應保留該 keyed sandbox，避免把暫時無法 pause 視為已遺失。沿用現有 lease、generation 與取消語意。
- 以公司可操作的 Pod 設定和現有服務 API 為範圍。依據實測判斷 process group 是否足夠。背景工作脫離 process group、同一 volume 的其他 writer，或 daemon 本身仍寫入時，需要明確的處置與限制。具備相應平台權限前，文件只能承諾已驗證的 writer 範圍。
- 入口為 `sandbox-service/internal/engine/ops.go` 的 `pause`、`internal/engine/snapshot.go` 的 `takeSnapshot`，以及 sandbox-manager 的 task 完成與 remote pause 狀態處理。若 daemon 端需要改動，先量出經由既有 runtime 設定或服務介面能保證的行為。

## 驗收

1. 在 kind 用 `multica-locked` 和真實 Multica daemon。任務完成後持續更新兩個有關聯的 workspace 檔案，測試以寫入者狀態和檔案內容作為證據，捕捉 `tar` 返回 0 但內容不一致的情形。
2. 在可正常結束的場景，記錄 writer 停止後才生成 `READY`。Resume 後檔案版本一致，同一個 sandbox ID 進入下一 generation，manager 只完成下一個任務一次。
3. 在無法確認 writer 停止的場景，pause 逾時後保留同一個 Pod 與工作區，且不發布此次快照。確認重試與 manager 重啟的行為，並驗證這個錯誤不會造成 manager 靜默改用空白 sandbox。
4. 重跑既有的正常 pause/resume 和 manager 重啟交接，涵蓋 `v0.2.0` 的已知行為與下一版 manager 的修正契約。驗證過程維持 sandbox 對 object store 的直連封鎖。
