# 設定中心與通知

`munin settings` 是各模組設定的單一入口，本身不另存一份。查看與調整都直接讀寫各模組原本的位置，也可由各模組自己的命令處理。

## 查看與調整

```bash
munin settings                                            # 有效設定與健康狀態
munin settings --set write_density=balanced --layer local # 可重複 --set，值留空表示恢復預設
```

- 所有名稱與可用值先檢查，任何一項不合格就全部不套用。需要本人確認時結束碼為 `3`，尚未變更任何設定。
- 依序套用環境、Keeper、管理電腦、版本與一般偏好，每項套用後重新讀取並顯示結果。某項失敗時停止，列出未完成與尚未處理的項目，先前已套用的項目保留。
- 第一行是目前對話的專案。`--layer project` 只作用於這個專案。以 `--project` 指定其他專案而沒有採用時，全部不套用，結束碼為 `2`，等待鎖的期間才發現時也相同（已套用部分設定時為 `1`），見[存取範圍](access-scope.md)。
- 不會因調整而啟用 Memory、Keeper 或環境備份。Keeper 只在 `keeper=on` 時啟用。
- 唯讀的對話只能查看，隔離的對話不能查看也不能調整。授權無法讀取時一律停止，訊息不含設定內容。要調整授權本身，由使用者本人使用 `munin memory-access`。
- 連帶改變的設定也會列出原值與新值，例如改用另一份個別清單時會沿用該清單的模式，啟用 Keeper 時會選定排程方式。
- 查看時會觸發有節流的版本檢查，見[發行與更新](release-update.md)。無法檢查不影響其他設定。

| 設定 | 位置 | 說明 |
|---|---|---|
| 下表的一般偏好 | `settings.json` 或 `.munin/config.json` 的 `preferences` | 採用順序見[存取範圍](access-scope.md)。省略 `--layer` 時為全域，沒有記憶庫時為本機 |
| 共享與隨拋聊天 | `.munin/config.json` | 以 `munin memory-access` 調整 |
| `environment.mode`、`environment.profile` | `environment` 鍵 | 須已使用環境備份，規則見[可攜需求格式](environment-format.md) |
| `keeper`、`keeper.agent`、`keeper.scheduler`、`keeper.workspace`、`keeper.frequency`、`keeper.sync`、`keeper.import`、`keeper.tidy`、`keeper.tasks` | `keeper` 鍵 | 見 [Keeper](keeper.md)。`keeper` 為 `on` 或 `off` |
| `keeper.manager` | 記憶庫的 `keeper.json` | 只能設為 `this`。取代其他設備前須確認 |
| `update.mode`、`update.auto_allow`、`update.source` | `update` 鍵 | 更換來源須確認 |

## 一般偏好

第一個值是產品預設。執行模組以 `Access.Preference(鍵, 預設值)` 取值。

| 鍵 | 值 | 採用者 |
|---|---|---|
| `memory_sources` | `both`、`daily`、`import` | [匯入](memory-import.md#設定)、`memory-write` 命令、`native-memory-import` 工作 |
| `write_strategy` | `mixed`、`manual`、`auto` | `memory-write` 命令 |
| `write_density` | `minimal`、`balanced`、`full` | `memory-write` 命令 |
| `history_import` | `index`、`off`、`full`† | [匯入](memory-import.md#設定)、`history-index` 工作 |
| `conflict_handling` | `evidence`、`ask`、`newest` | [匯入](memory-import.md#設定) |
| `forget_action` | `forget`、`archive` | [`memory-forget`](memory-lifecycle.md#遺忘) 命令 |
| `sync_storage`‡ | `git`†、`local` | [同步](git-sync.md) |
| `sync_content`‡ | `standard`†、`memory-only`、`with-history`† | [同步](git-sync.md) |
| `sync_timing`‡ | `auto`、`manual` | [同步](git-sync.md) |
| `notify_mode` | `important`、`quiet`、`instant` | `munin notices` 與保存命令 |

† 會擴大處理或同步範圍，從其他值改成它時須確認。‡ 作用於整個記憶庫，不能依專案設定。

採用者尚未登記命令或 Keeper 工作時，設定中心顯示「功能尚未提供」，登記後自動改變。[徹底刪除](memory-lifecycle.md#徹底刪除)每次另外確認，不能設為預設。

## 通知

`munin notices` 合併列出需要告知使用者的事項，沒有時不輸出。它不呼叫模型，也不連線，供平台接入在適當時機執行。每項告知一次，待決數量增加、失敗類別改變，或問題解決後再次發生才重新告知，紀錄在 `.munin/notices.json`。待確認的記憶逐項記錄，出現新的一項就告知目前總數，解決一項又新增一項也會告知。Keeper 的整理與盤點同樣逐項記錄。有新版本與無法檢查更新只列一次，不與 `skills-update-check` 重複。

| 事項 | `important` | `quiet` | `instant` |
|---|---|---|---|
| 重大風險：記憶庫或設定無法使用、維護工作無法儲存、`private/` 被 Git 追蹤、更新後無法恢復 | 告知 | 告知 | 告知 |
| 待決事項（包括待確認的記憶）、維護未完成、遠端未同步、無法檢查或更新版本 | 告知 | 不告知 | 告知 |
| 例行成功 | 不告知 | 不告知 | 告知 |
| 使用者明確要求記住或採用待確認內容，且已保存成功 | 回覆 | 回覆 | 回覆 |

- 通知確實寫出後才記為已告知。輸出中斷或寫不出去時不記錄，下次再列出。內容疑似含憑證的事項只顯示類別，不記為已告知，直到能完整顯示。
- 沒有常駐服務，因此最快在下一次對話或命令執行時告知。使用者主動執行 `munin settings` 時一律列出全部待處理事項。
- 內容只有固定文字、工作名稱、錯誤類別、版本與數量，不含記憶內容、路徑或受限對象。隔離的對話與 Keeper 啟動的對話（`MUNIN_UNATTENDED`）取不到任何通知，也不會把事項標成已告知。授權無法讀取時只回報這一項並以 `1` 結束，修復前每次都會回報。
- 待確認記憶的數量與同一個對話執行 `munin memory-pending` 的結果相同，只列數量與這個命令。AI 帳號未接入時無權查看，`munin settings` 會註明沒有包含這一類，`munin notices` 不列出這一類，也不改變它的紀錄。記憶檔案無法讀取時顯示無法確認，不顯示沒有待辦。
- 保存記憶的命令以 `printSavedNotice` 顯示是否要告知，傳入使用者有沒有明確要求（採用待確認內容也算），以及這次有沒有存入新內容。沒有存入時不輸出，由命令說明實際結果。

## 健康狀態

本機保存、遠端同步、維護工作與版本更新各自一行，不合併成「完成」。遠端只依本機 Git 設定與最近一次同步的結果顯示，不連線確認。沒有啟用 Keeper 時，待決與失敗取自 `munin memory-sync` 的結果。同步造成的記憶衝突只列在待確認的記憶，不重複計入同步的待決。
