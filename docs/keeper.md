# Keeper 排程與狀態

本文定義 Keeper 的設定、本機狀態與模組介面，供設定入口與各執行模組共用。Keeper 預設停用，沒有獨立的初始化入口。

## 運作方式

作業系統排程或 ORCA 每小時的第 17 分（Windows 工作排程器 `schtasks` 為啟用時的分鐘）執行一次 `munin keeper-run`。它只用本機程式檢查，沒有常駐服務：

1. 找出已選用、條件符合且到期的工作。錯過的週期只補做一次。
2. 呼叫該工作的 `Check`。沒有增量就更新到期時間並結束，不呼叫模型、不通知、不留執行紀錄。`Check` 可以 `*keeper.Unchanged` 回報目前的數量，數量改變時才留下紀錄並通知。
3. 有增量才呼叫 `Run`。程式無法判斷的工作合併成一次 AI 呼叫，待決事項合併成一次通知。實際啟動 AI 以前才核對它的授權，不允許時不啟動，見[AI 的授權](#ai-的授權)。
4. AI 以 `munin keeper-status` 取得待判斷的工作，完成後執行 `munin keeper-done`。未回報前不算完成，最快 24 小時後才再次請求。工作間隔較短時以間隔為準。

待決事項在使用者決定前一直保留。沒有增量或執行失敗時沿用上次的數量，也不重複通知。能識別事項的工作逐項記錄，只有新的事項才通知或交給 AI，見[待決與忽略](#待決與忽略)。沒有完成的安全核對與待決事項分開計算與顯示，任一種大於 0 時結果為 `pending`，處理方法見[沒有完整讀取](memory-import.md#沒有完整讀取)。

每次喚醒也會移除這台電腦期滿的[復原內容](memory-lifecycle.md#復原內容)，不受工作選擇與管理電腦影響，沒有期滿內容時不寫入。

執行失敗的工作在下次喚醒時重試。同一台設備同時只有一個喚醒程序在執行。

## 工作與頻率

| 組別 | 工作 | `low` | `balanced`（預設） | `active` |
|---|---|---|---|---|
| `sync` | `git-sync` | `1d` | `12h` | `6h` |
| `import` | `native-memory-import`、`history-index`、`progress-summary` | `1mo` | `1w` | `1d` |
| `tidy` | `tool-inventory`、`orca-config-check`、`skills-update-check`、`memory-dedupe`†、`memory-conflicts`†、`lesson-review`†、`memory-expiry`† | `3mo` | `1mo` | `1w` |

† 共用整理，只由管理電腦執行。其他工作由各設備自行處理。

| 工作 | 提出的事項 | AI |
|---|---|---|
| `git-sync` | 見[同步](git-sync.md) | |
| `native-memory-import`、`history-index` | 見[匯入](memory-import.md#keeper) | |
| `progress-summary` | 這台電腦的對話比每日摘要新的專案。只看記錄過進度而且沒有結束的專案 | |
| `tool-inventory`、`orca-config-check` | 盤點與可攜需求、上次基準的差異，與[環境備份](environment-format.md)相同。ORCA 的設定、自動化與 Bot 歸 `orca-config-check`，其他歸 `tool-inventory`。各自只查詢自己的來源，沒有選用的不執行 | |
| `skills-update-check` | 新版本。入口與 Skills 隨 Munin 發行，因此與 [`munin update --auto`](release-update.md) 是同一項檢查，使用相同的更新方式與節流。更新方式允許自動套用時會更新 | |
| `memory-dedupe` | 正文相同而範圍重疊，或範圍相同而文字相近的長期內容 | 文字相近時 |
| `memory-conflicts` | 標題與範圍相同，內容不同 | ✓ |
| `lesson-review` | 缺少原因或等級無法辨識的教訓，以及教訓之間的重複與矛盾 | 重複與矛盾未確定時 |
| `memory-expiry` | 概覽標明已完成或已封存的專案，仍在日常讀取的內容，每個專案一項 | |

- 這些工作只提出事項，不改寫、封存或刪除記憶，不安裝或移除工具，也不改寫可攜需求。沒有待決而只有版本改變時，盤點會更新本機基準 `.munin/environment/baseline.json`。
- 整理只比較長期內容（`profile`、`preference`、`rule`、`decision`、`lesson`）。待確認、隔離、含憑證與範圍無法辨識的內容不列入。`private/` 與可同步的內容不互相比較。範圍不同而內容也不同視為各自適用，不是矛盾。
- 過期整理以概覽標明的專案狀態為唯一依據，閒置或日期久遠不算。`history/` 與每日摘要不列入，只剩這些內容的專案沒有事項。專案封存後，仍有效的規則、決策等內容照樣列出。
- 每日摘要等短期內容目前不定期整理：不提出、不依日期判斷，也不自動封存。需求 M1 的「短期內容定期整理」要以什麼期限與方式處理，待使用者決定。

各組可自訂間隔：正整數加 `h`、`d`、`w` 或 `mo`，最短 `1h`。月份依日曆計算，目標月份沒有該日時取最後一天。

不排入的條件：

- 未選用，或執行模組尚未提供。
- `tool-inventory` 與 `orca-config-check`：沒有使用環境備份，也沒有以 `keeper.tasks` 指定工作。只要盤點時指定這兩項即可，不需要 Memory、AI 或管理電腦。
- `skills-update-check`：更新方式為手動，或 Munin 是自行建置的版本。
- `import` 組與共用整理需要已啟用的 Memory。
- `git-sync` 只需要已設定的 Git 遠端。只使用 Requirement 的人沒有啟用 Memory，仍要同步可攜需求。Memory 未啟用時哪些內容可以同步，見 [Git 同步](git-sync.md#同步的內容)。
- 共用整理只在管理電腦執行，而且這個環境的授權允許讀取記憶。

## 待決與忽略

- 整理、盤點與版本檢查的每個事項都有代號，由識別與判斷所用的欄位算出，不含內容。整理使用標題、正文、適用範圍、教訓的等級、原因與例外，這些改變後視為新的事項，只補上來源時不變。盤點的代號不含工具版本，尚未決定的工具更新時不再次通知。
- AI 一次最多判斷 20 項，其餘維持待判斷，至少隔 24 小時再請求。每次喚醒先決定這一批，`keeper-done` 只結算這一批，AI 沒有標明的一律列為待決。之後才出現或改變的內容不算已判斷，由下次喚醒處理。工作失敗時不列出這一批，處理舊的待決也不影響它，恢復後再交給 AI。
- `munin keeper-status` 只列出這一批待判斷的內容與代號，其餘只有數量，AI 因此不會重複收到。使用者以 `munin keeper-status --pending` 查看整理工作待決的內容、代號與處理方式，處理後執行 `munin keeper-done <工作>`，程式重新計算剩餘的事項。不需處理的加上 `--ignore <代號>`，內容不變就不再詢問。這些工作不採用 `--decisions`。
- 盤點的來源這次無法確認時（查詢失敗，或程式不見了），沿用它先前的待決，不清除也不重複通知。該工作的來源全部無法確認而且有查詢失敗時，結果為失敗。程式確實已移除時，下次完成環境備份就會清除，仍查詢失敗的繼續保留。ORCA 以設定目錄是否存在判斷；從 WSL 找不到 Windows 時，屬於 Windows 的來源都算不存在。來源長期無法查詢而不需要再保留時，以 `munin keeper-done --decisions 0 <工作>` 清除。
- 盤點的事項以環境備份入口決定，忽略記在 `requirements.yaml`，所有設備共用。`munin requirement-backup --apply` 會立即更新待決數量。
- `--ignore` 只記在這台電腦的 `state.json`。更換管理電腦後，共用整理會再詢問一次。
- `keeper-status` 與 `keeper-done` 依[存取範圍](access-scope.md)核對這次對話。不可讀的對話看不到狀態，不可寫的對話不能回報，隔離對象的內容不列出。

## AI 的授權

- `keeper-run` 不屬於任何對話，只受環境的限制。它啟動的 AI 以設定中的 `agent` 與該 AI 接入的帳號核對，偵測不到平台時也一樣，見[存取範圍](access-scope.md)。
- 啟動以前核對這個 AI 能否讀取記憶並回報狀態，由 ORCA 啟動時則在預檢回報以前。這次喚醒途中改變的授權也算在內。不允許時不啟動，工作停在「待 AI 判斷」，`keeper-status` 列出缺口，`munin notices` 告知一次。沒有工作因此停住時不列出。
- 因授權不足而沒有交付的一批，調整授權後由下次喚醒立即補做。啟動 AI 以前最後一次核對授權時等不到設定的鎖，這一批同樣算沒有交付，由下次喚醒重試。尚未交付時，`keeper-status` 的下次時間顯示「喚醒時」並列出原因，不顯示正常間隔算出的時間。已經請求過 AI 的一批不受授權變動影響，仍等上述的重試間隔。隔離與唯讀屬於不允許。由 ORCA 以外的排程直接啟動時，`agent` 的帳號尚未接入也不啟動。
- 顯示的是最近一次喚醒時核對的結果。查詢者的環境變數可能指向另一個帳號，因此不重新判斷。調整授權後，到下次喚醒才會更新。
- 由 ORCA 啟動時，預檢看不到 AI 會使用哪個帳號，視為無法辨識，任何帳號的限制都會套用。只想限制其他帳號時請改用另一種排程。沒有任何帳號限制時預檢會通過，即使該帳號尚未接入也會啟動，之後 AI 自己的命令會被拒絕，工作維持待判斷。

## 排程方式

| 名稱 | 適用環境 | 限制 |
|---|---|---|
| `orca` | 可使用 ORCA CLI，且已指定 AI 與工作區 | ORCA 必須在執行中。`keeper-run` 作為預檢，沒有待判斷工作時 ORCA 不啟動 AI。手動「Run now」會略過預檢 |
| `crontab` | Linux、WSL、macOS | 需要 cron 服務在執行。電腦或 WSL 關閉期間不會喚醒 |
| `systemd` | 有使用者層級 systemd 的 Linux、WSL | 未啟用 linger 時，登出後不執行 |
| `schtasks` | Windows | 只在使用者登入時執行，可能短暫出現主控台視窗 |

未指定時依表列順序選擇第一個可用的。ORCA 以外的排程由 `keeper-run` 直接啟動 `codex exec` 或 `claude -p`，只給回報狀態所需的權限：Codex 使用 `workspace-write` 沙箱，只能寫入 Runtime Root 與沙箱預設的暫存目錄；Claude Code 只允許 `keeper-status` 與 `keeper-done`。AI 沒有寫入記憶庫的權限。更新 Munin 後，已登記的 ORCA 自動化仍使用舊的指示，重新套用 Keeper 設定才會換新。AI 沒有回報時，工作停在「待 AI 判斷」並列為缺口。

## 檔案

| 位置 | 內容 |
|---|---|
| `.munin/config.json` 的 `keeper` | `enabled`、`scheduler`、`workspace`、`agent`、`agent_path`、`frequency`、`custom`、`tasks` |
| `.munin/device.json` | 這個執行環境的 `id`（`d-` 加 16 位隨機十六進位字元）與 `name`。Windows 與 WSL 各算一台 |
| `.munin/keeper/state.json` | 最近喚醒時間與各工作的結果。`items`、`judging` 與 `ignored` 是待決、交給 AI 的這一批與不再詢問的代號，盤點的代號另含環境與來源的種類。`refused` 是最近一次喚醒時 AI 不獲准啟動的原因，`undelivered` 表示這一批因此，或因未能完成啟動以前的核對而沒有交付 |
| `.munin/logs/keeper.jsonl` | 執行紀錄，欄位為 `time`、`source`、`event`、`result`、`error`。`error` 只有類別。保留 180 天，上限 256 KB |
| `agents-memory/keeper.json` | `manager`，管理電腦的 `id`。放在記憶庫才能讓所有設備認定同一台，不含電腦名稱或路徑 |
| `agents-memory/keeper-devices/<設備識別>.json` | 該設備啟用 Keeper 時的頻率、自訂間隔、工作與 AI，供換機時接回。不含排程方式、工作區與路徑。啟用時建立，停用時移除。當時無法更新時，由下次喚醒、`keeper-status` 或環境備份補做，只能讀取的對話不補做 |

結果為 `idle`（無待辦）、`done`、`pending`（待決）、`needs-ai`、`failed`。

## 模組介面

- 設定入口使用 `cmd/munin` 的 `newKeeper` 取得 `*keeper.Keeper`，以 `Settings`、`Apply`、`Status`、`SetManager` 查詢及調整。`Apply` 可重複執行，`Enabled` 決定啟用或停用。更換 AI 也是修改 `Agent` 後再 `Apply`。
- `SetManager` 會取代原管理電腦，呼叫前先取得使用者確認。`keeper.json` 有同步衝突時會拒絕，需先處理該檔案。
- `SyncRecord` 在 `Apply` 的鎖內重讀設定，再補寫或移除啟用紀錄。其他模組不可直接寫入 `keeper-devices/`，以免把舊狀態寫回。
- `EnabledElsewhere` 讀取記憶庫中的啟用紀錄，沒有時為 nil。多台時優先採用管理電腦的設定。
- `Outcome.Decisions` 是該工作目前未決的總數，包含先前的事項。`Outcome.Unfinished` 是目前沒有完成的安全核對。使用者決定後以 `Finish` 或 `munin keeper-done --decisions <剩餘數量>` 更新，不影響下次到期時間。
- 能識別事項的工作以 `Outcome.Items`、`Unchanged.Items` 回報待決事項，數量須與 `Decisions` 相同，沒有待決時給空的 slice，不含內容。交給 AI 的一批放在 `Outcome.Judging`。`Keeper.Task` 取得上次的 `Items` 與 `Ignored` 以分辨新舊，完成後以 `FinishItems` 或 `Settle` 更新。
- `Job.Blocked` 回報這台設備沒有啟用對應功能或沒有授權的原因，只讀取本機設定。
- `Keeper.Permitted` 核對設定中的 AI，回傳錯誤時不啟動。只由喚醒呼叫，開始時與啟動 AI 以前各一次，結果以 `Status.Refused` 提供，`Status.Stuck` 表示因此有工作停住。查詢者無權變更時設定 `Keeper.ReadOnly`，`Inspect` 不建立設備識別，`Tidy` 不移除啟用紀錄。
- `Run` 的錯誤只含工作名稱與類別，因為排程平台可能保存輸出。
- 整理的候選由 `memory.Tidy` 列出，盤點以 `environment.Backup` 的 `CompareOnly` 比對，沒有待決而基準過時時回報 `Report.Stale`。
- 執行模組在 `cmd/munin` 的 `init()` 將 `keeper.Job` 登記到 `keeperJobs`。錯誤以 `keeper.Failure` 標明類別：`offline`、`auth`、`storage`、`timeout`。
- 排程沒有對話可以回覆，結果留在狀態檔，由 `munin notices` 依通知模式合併告知，見[設定中心與通知](settings.md)。`Keeper.Notify` 供日後有主動通知管道時接手，每次喚醒最多一次。
- 其他模組以 `keeper.LocalDevice` 取得設備識別，以 `memory.HasRemote` 查詢有無遠端。
