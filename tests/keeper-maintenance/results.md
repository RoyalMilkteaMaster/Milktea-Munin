# Keeper 實際維護與集中通知實測

驗證各組維護工作只處理增量、多台電腦不重複整理，以及沒有待辦時不啟動 AI 也不通知（A10、A13）。全部為合成資料。規則見 [keeper.md](../../docs/keeper.md)。

2026-12-29，WSL，Go 1.27.5。

## 執行

```bash
go test -count=1 ./tests/keeper-maintenance
```

需要 Linux、WSL 或 macOS，以及 Go 與 Git，在 Linux 約 6 秒，代管的 macOS 約 30 秒。原生 Windows 會略過。

- 每台電腦是一組獨立的暫存目錄，執行編譯後的 `munin`。PATH 只有 Git 與替代的 npm、ORCA、crontab、systemctl、PowerShell 與 `claude`。
- 到期以改寫狀態檔的上次執行時間模擬。替代的 `claude` 依指示執行 `keeper-status` 與 `keeper-done`，呼叫次數由它記錄。
- 版本來源是迴路位址的替代伺服器，Git 遠端是本機 bare repo。

## 結果

| 情境 | 觀察結果 | 測試 |
|---|---|---|
| 逐組觸發 | 11 項工作各自提出自己的增量。需要判斷的兩項合併成一次 AI 呼叫，待決合併成一次說明 | `TestEveryGroupHandlesItsOwnIncrement` |
| 沒有新變動 | 再喚醒三次，AI 0 次、沒有通知，記憶庫逐檔相同 | 同上 |
| 忽略後新增一項 | AI 取得的完整輸出只有新的一項，忽略與已提出的不再出現 | 同上 |
| 管理電腦離線 | 其他設備只盤點自己，不代做共用整理 | `TestManyComputersMaintainTogether` |
| 恢復後三台同時到期 | 共用整理只由管理電腦做一次，AI 共 1 次 | 同上 |
| 只啟用工具盤點 | 不建立記憶庫、不啟動 AI、不需要管理電腦，也不列出 AI 的授權缺口。忽略的項目不再通知 | `TestInventoryWorksAlone` |
| 人工新增或移除工具 | 只列為待決。沒有安裝或移除，可攜需求逐檔不變 | 同上 |
| 只選用一項盤點 | 只執行該項的查詢，替代程式沒有收到另一項的呼叫 | `TestInventoryQueriesOnlyWhatIsSelected` |
| ORCA 查詢失敗後恢復 | 失敗時標明失敗並保留待決，恢復後不重複通知 | `TestUndecidedItemsSurviveAFailedSource` |
| 移除 ORCA 後完成環境備份 | 備份前沿用待決，備份後清除。備份時仍查詢失敗則保留 | `TestRemovedOrcaIsSettledByABackup` |
| 查詢者與排程使用不同帳號 | 顯示排程喚醒時核對的結果 | `TestStatusShowsWhatTheWakeFound` |
| 指定的 AI 沒有權限 | 到期三次，AI 0 次，通知一次。放寬後的下一次喚醒啟動 1 次 | `TestIsolatedAgentIsNeverStarted` |
| 以正式命令完成與封存專案 | 只有每日摘要時沒有事項。封存後仍有效的規則列為一項 | `TestFinishedProjectsAreTidied` |
| 未啟用、未授權或沒有來源 | 不執行，或以「無待辦」結束，不建立內容 | `TestUnavailableWorkDoesNotRun` |
| 日誌、狀態與通知 | 只有時間、工作、結果與類別。不含正文、憑證、家目錄、工具名稱與隔離專案 | `TestRecordsHoldOnlyResults` |

## 限制

- 沒有使用真實的排程、AI、ORCA 與套件來源，也沒有在原生 Windows 執行。真實模型是否依指示判斷未驗證。
- 三台電腦在同一台主機模擬，以本機 bare repo 同步。
- 筆記匯入還有待決時，每次到期都會留下一筆「待決」紀錄，不啟動 AI，也不重複通知。
