# 兩台設備離線更正、封存與遺忘實測

驗證同一位使用者的兩台設備共用一個私人 Git 庫時，離線修改、儲存與同步中斷、更正、封存、遺忘及重匯的結果（A07、A09、A14）。全部為合成資料。單項規則見 [memory-lifecycle.md](memory-lifecycle.md)、[git-sync.md](git-sync.md) 與 [memory-import.md](memory-import.md)。

2026-12-29，WSL，Go 1.27.5。

## 執行

```bash
go test -count=1 ./tests/offline-lifecycle
```

需要 Linux 或 macOS、Go 與 Git，約 15 秒。原生 Windows 不編譯這個套件。以 root 執行時略過儲存中斷的測試。

- 每台設備是一組獨立的暫存目錄：家目錄、本機狀態目錄、記憶庫與專案的位置都不同，執行編譯後的 `munin`。
- 遠端是暫存目錄下的本機 bare repo。離線以移走它模擬。
- 兩台各有自己下載的同一份 Claude 匯出檔，位置不同，對話識別相同。
- 30 天的期限以指定的時間呼叫 `memory.RemoveExpired` 與 `memory.Recoverables` 核對，不更改系統時間。每日摘要以指定的日期寫入，包含跨年的兩天。

## 結果

| 情境 | 觀察結果 | 測試 |
|---|---|---|
| 辨認專案 | 兩台路徑不同，遠端網址分別為 https 與 ssh 寫法，得到相同的專案識別 | `TestOfflineEditsMeetWithoutLeaks` |
| 離線修改 | 獨立條目在兩台都生效。同一偏好以先到遠端的一方為現值，另一方待確認。使用者在一台決定後，另一台取得相同結果 | 同上 |
| 路徑與憑證 | 命令拒絕保存憑證。手寫在記憶庫的憑證與路徑留在原設備並說明原因。追蹤清單、遠端全部歷史與另一台的副本都沒有路徑、憑證與 `private/` 內容 | 同上 |
| 記憶檔案不能寫入 | 更正與遺忘都回報失敗，記憶庫不變，沒有留下復原紀錄 | `TestInterruptedStorageIsReportedAndResumed` |
| 只有 Git 不能寫入 | 回報檔案已保存、本機 Git 未完成、遠端尚未同步。另一台維持原有內容，恢復後續做 | 同上 |
| 遠端連不上或拒絕 | 本機已提交，遠端回報尚未同步，恢復後送達另一台 | `TestInterruptedRemoteIsReportedAndResumed` |
| 推送途中強制結束 | 遠端沒有收到內容，重新執行即送達，不需清理 | 同上 |
| 更正 | 兩台都只提供新值，深入查找也沒有舊值 | `TestLifecycleSurvivesSyncAndReimport` |
| 封存 | 兩台的日常讀取都不供應，深入查找都查得到 | 同上 |
| 遺忘，另一台先前已同步並匯入過，對話沒有新內容 | 兩台重複同步與重匯，正文與歷史索引都不再出現。同一份匯出檔的其他對話與之後新增的對話照常匯入 | 同上 |
| 30 天內復原 | 復原後條目版本與遺忘前相同，索引一併放回，另一台由同步取得 | 同上 |
| 期滿 | 期限前一分鐘仍可復原。期滿後移除 `forgotten.json` 與 `forgotten.key`，之後同步與重匯也不再出現 | 同上 |
| 一台遺忘，另一台離線修改 | 修改的一筆成為待確認，兩台的日常讀取都不供應，由使用者採用或捨棄。改適用範圍也算修改 | `TestForgetMeetsAnOfflineCorrection`、`TestForgetMeetsAnOfflineArchive` |
| 一台遺忘，另一台離線封存或搬檔，內容沒變 | 以遺忘為準，兩台的封存都不留原文，執行遺忘的電腦仍可復原。與誰先同步無關 | `TestForgetMeetsAnOfflineArchive` |
| 封存、遺忘、復原、徹底刪除與匯入成功 | 接著同步，另一台取得後即採用。離線或 Git 不能寫入時分別回報，不說成已同步。只列出、預覽與失敗時不同步 | `TestLifecycleCommandsSyncAfterSuccess` |
| 同一天各自更新進度 | 進度並列在同一筆摘要，合併後不再帶 `progress_sum`。遺忘概覽時這一筆保留，輸出列出識別與版本，照做後兩台都清除 | `TestForgettingAnOverviewListsTheMergedDaily` |

## 已知限制：另一台仍可重匯同一來源

防止重匯的排除紀錄只在執行遺忘的那個環境，其他環境可能再保存同一份內容。**保存的可以是對話中的 AI，預設不經使用者確認。** 以下是目前的行為，由測試固定。乙機的 `history_import` 除了另外註明都是 `full`，同步的內容除了另外註明都是預設。

| 情形 | 結果 | 測試 |
|---|---|---|
| 甲機遺忘或徹底刪除後，乙機第一次匯入同一對話，或對話有新訊息 | 乙機列為待分類，並建立索引。還沒有保存決定時，兩台的記憶庫都沒有原文與主題，只有索引 | `TestTheOtherDeviceDecidesForItself` |
| 乙機從未匯入過，直接以對話識別排除 | 結束碼 2，沒有這個對話的匯入紀錄。匯入一次後就能排除 | 同上 |
| 乙機在取得遺忘以前，已離線建了自己的索引，待分類還沒有處理 | 索引留著，仍提供原文。對話沒有新訊息，也會再列為待分類 | 同上 |
| 同上，但待分類已略過 | 不再列出，索引留著，仍提供原文，仍可排除或遺忘索引 | `TestSkippingIsNotExcluding` |
| **乙機離線時已從同一來源保存相同的內容** | **那是另一筆條目，兩台的日常讀取都再供應它，沒有待確認。** 只排除來源時仍供應，遺忘那一筆才停止，並一併排除 | `TestTheOtherDevicesOwnEntryStays` |
| 乙機的索引同步回甲機 | 甲機查得到來源、期間與訊息數，不匯入，不提供原文，也沒有乙機查找時附上的對話主題 | `TestTheOtherDeviceDecidesForItself` |
| 乙機照匯入的輸出保存，生效的寫入策略為預設（匯出檔、指定文件與原生記憶，各有遺忘與徹底刪除） | **直接生效，同步後兩台的日常讀取都再供應。** 待分類清單沒有提到曾被遺忘 | `TestSavingAgainBringsItBack` |
| 同上，乙機生效的寫入策略為 `manual` | 兩台都只有待確認，日常讀取不供應 | 同上 |
| 甲機設了全域的 `manual`，但還沒同步、`sync_content` 為 `memory-only`，或乙機另有本機或專案設定使 `mixed` 生效 | **乙機仍直接生效。** 乙機的 `munin memory-policy` 顯示實際生效的策略與層級 | `TestManualMustBeInEffectWhereItIsSaved` |
| 乙機的 `history_import` 為預設的 `index` | 匯入與 Keeper 使用的 `memory.Import` 只建立索引，待分類 0 項，仍提供原文 | `TestIndexOnlyImportListsNothing` |
| 乙機先同步並匯入過，甲機遺忘後再同步，對話沒有新訊息（`full` 與 `index` 都是） | 沒有待分類，也沒有索引，但 `memory-history` 仍提供原文。以對話識別排除有效。識別可由遺忘以前的來源、甲機的徹底刪除預覽或 Git 歷史查得 | `TestNothingToExcludeStillReadsTheOriginal` |
| 同一台電腦的兩個環境共用一份記憶庫，其中一個遺忘 | 另一個仍列出、仍提供原文，須另外排除。以兩個家目錄模擬 | `TestEachEnvironmentExcludesForItself` |
| 乙機以 `memory-import-apply --item <代號或對話識別> --exclude` 排除，或以 `memory-forget --action forget` 遺忘索引 | 之後的新訊息也不再列出，不提供原文。排除時索引保留，遺忘時移除 | `TestTheOtherDeviceDecidesForItself` |
| 乙機復原遺忘的索引 | 原文恢復可讀。`full` 且還有未處理的內容時再列為待分類，`index` 時仍是 0 項 | 同上、`TestIndexOnlyImportListsNothing` |
| 兩台遺忘同一筆，其中一台復原 | 內容回到兩台，不衝突。另一台仍不匯入，直到它也復原 | `TestBothForgetAndOneRestores` |
| 遺忘的條目是本機限定、所屬專案曾隔離而沒有同步，或所在檔案不能同步 | 條目的正文與原文不進 Git，乙機列為待分類。`sync_content` 為 `memory-only` 時，對話識別也不進 Git。預設的同步內容下，匯入時建立的索引已帶著對話識別進入 Git 歷史 | `TestForgettingLeavesNothingNewInGit` |
| 來源是指定文件或原生記憶（以 Claude Code 的格式測試） | 乙機視為另一個項目，列為待分類，沒有索引。以代號排除後，同一份檔案的其他項目照常列出 | `TestForgottenNoteIsOnlyOfferedOnTheOtherDevice` |
| 遺忘後、同步前中斷 | Keeper 的核對仍判定需要同步 | `TestInterruptedForgetIsSyncedByKeeper` |

使用者要做的事，命令見[其他設備的同一來源](memory-lifecycle.md#其他設備的同一來源)：

1. 遺忘以前先記下對話識別。
2. 在每個有同一來源、使用各自本機狀態目錄的執行環境排除或遺忘。那裡已自行保存的條目要另外遺忘。
3. 要先確認才保存時，把寫入策略設為 `manual`，完成同步，並在每個環境與適用的專案以 `munin memory-policy` 確認已生效。

## 跨設備時要知道的事

- **復原內容只在執行遺忘的那個環境。** 其他設備，或共用記憶庫的另一個環境，`munin memory-restore` 都列出 0 筆。那個環境遺失或移除本機狀態目錄後，曾經提交的內容可由 Git 歷史自行找回。
- **另一台要同步過才會停止使用。** 執行遺忘的電腦離線、設為手動同步或 `sync_storage=local`，或另一台還沒有取得時，另一台仍提供原本的內容。
- 遺忘與徹底刪除都不改寫 Git 歷史，舊提交仍含原本的內容。
- 另一台離線修改時只改了標題，待確認內容就仍含遺忘的正文，查找時也會列出。確定不要時，請捨棄。
- 另一台的 `import-record.json` 可能仍留有它自己匯入時的對話主題。這份紀錄只在那個環境。

## 尚未驗證

- 真實的兩台電腦、網路遠端與登入方式、Windows 與 macOS 原生環境，以及 Windows 與 WSL 共用一份記憶庫。
- 真實的對話與匯出檔。來源格式依公開說明合成。
- 真正的斷電與磁碟已滿。儲存中斷以移除寫入權限模擬，推送中斷以強制結束整組程序模擬。
- 兩台設備的時鐘不一致。
- Codex 原生記憶的跨設備重匯，以及由真實 Keeper 或排程觸發的索引重建。
