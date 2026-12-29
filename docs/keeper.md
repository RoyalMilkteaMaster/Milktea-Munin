# Keeper 排程與狀態

本文定義 Keeper 的設定、本機狀態與模組介面，供設定入口與各執行模組共用。Keeper 預設停用，沒有獨立的初始化入口。

## 運作方式

作業系統排程或 ORCA 每小時的第 17 分執行一次 `munin keeper-run`。它只用本機程式檢查，沒有常駐服務：

1. 找出已選用、條件符合且到期的工作。錯過的週期只補做一次。
2. 呼叫該工作的 `Check`。沒有增量就更新到期時間並結束，不呼叫模型、不通知、不留執行紀錄。`Check` 可以 `*keeper.Unchanged` 回報目前的數量，數量改變時才留下紀錄並通知。
3. 有增量才呼叫 `Run`。程式無法判斷的工作合併成一次 AI 呼叫，待決事項合併成一次通知。
4. AI 以 `munin keeper-status` 取得待判斷的工作，完成後執行 `munin keeper-done`。未回報前不算完成，最快 24 小時後才再次請求。工作間隔較短時以間隔為準。

待決事項在使用者決定前一直保留。沒有增量或執行失敗時沿用上次的數量，也不重複通知。沒有完成的安全核對與待決事項分開計算與顯示，任一種大於 0 時結果為 `pending`，處理方法見[沒有完整讀取](memory-import.md#沒有完整讀取)。

每次喚醒也會移除這台電腦期滿的[復原內容](memory-lifecycle.md#復原內容)，不受工作選擇與管理電腦影響，沒有期滿內容時不寫入。

執行失敗的工作在下次喚醒時重試。同一台設備同時只有一個喚醒程序在執行。

## 工作與頻率

| 組別 | 工作 | `low` | `balanced`（預設） | `active` |
|---|---|---|---|---|
| `sync` | `git-sync` | `1d` | `12h` | `6h` |
| `import` | `native-memory-import`、`history-index`、`progress-summary` | `1mo` | `1w` | `1d` |
| `tidy` | `tool-inventory`、`orca-config-check`、`skills-update-check`、`memory-dedupe`†、`memory-conflicts`†、`lesson-review`†、`memory-expiry`† | `3mo` | `1mo` | `1w` |

† 共用整理，只由管理電腦執行。其他工作由各設備自行處理。匯入工作的範圍見[匯入](memory-import.md#keeper)。

各組可自訂間隔：正整數加 `h`、`d`、`w` 或 `mo`，最短 `1h`。月份依日曆計算，目標月份沒有該日時取最後一天。

不排入的條件：

- 未選用，或執行模組尚未提供。
- `import` 組與共用整理需要已啟用的 Memory。
- `git-sync` 只需要已設定的 Git 遠端。只使用 Requirement 的人沒有啟用 Memory，仍要同步可攜需求。Memory 未啟用時哪些內容可以同步，見 [Git 同步](git-sync.md#同步的內容)。
- 共用整理只在管理電腦執行。

## 排程方式

| 名稱 | 適用環境 | 限制 |
|---|---|---|
| `orca` | 可使用 ORCA CLI，且已指定 AI 與工作區 | ORCA 必須在執行中。`keeper-run` 作為預檢，沒有待判斷工作時 ORCA 不啟動 AI。手動「Run now」會略過預檢 |
| `crontab` | Linux、WSL、macOS | 需要 cron 服務在執行。電腦或 WSL 關閉期間不會喚醒 |
| `systemd` | 有使用者層級 systemd 的 Linux、WSL | 未啟用 linger 時，登出後不執行 |
| `schtasks` | Windows | 只在使用者登入時執行，可能短暫出現主控台視窗 |

未指定時依表列順序選擇第一個可用的。ORCA 以外的排程由 `keeper-run` 直接啟動 `codex exec` 或 `claude -p`，只給回報狀態所需的權限：Codex 使用 `workspace-write` 沙箱，只能寫入 Runtime Root 與沙箱預設的暫存目錄；Claude Code 只允許 `keeper-status` 與 `keeper-done`。寫入記憶庫的權限由執行模組另行決定。AI 沒有回報時，工作停在「待 AI 判斷」並列為缺口。

## 檔案

| 位置 | 內容 |
|---|---|
| `.munin/config.json` 的 `keeper` | `enabled`、`scheduler`、`workspace`、`agent`、`agent_path`、`frequency`、`custom`、`tasks` |
| `.munin/device.json` | 這個執行環境的 `id`（`d-` 加 16 位隨機十六進位字元）與 `name`。Windows 與 WSL 各算一台 |
| `.munin/keeper/state.json` | 最近喚醒時間與各工作的結果 |
| `.munin/logs/keeper.jsonl` | 執行紀錄，欄位為 `time`、`source`、`event`、`result`、`error`。`error` 只有類別。保留 180 天，上限 256 KB |
| `agents-memory/keeper.json` | `manager`，管理電腦的 `id`。放在記憶庫才能讓所有設備認定同一台，不含電腦名稱或路徑 |
| `agents-memory/keeper-devices/<設備識別>.json` | 該設備啟用 Keeper 時的頻率、自訂間隔、工作與 AI，供換機時接回。不含排程方式、工作區與路徑。啟用時建立，停用時移除。當時無法更新時，由下次喚醒、`keeper-status` 或環境備份補做 |

結果為 `idle`（無待辦）、`done`、`pending`（待決）、`needs-ai`、`failed`。

## 模組介面

- 設定入口使用 `cmd/munin` 的 `newKeeper` 取得 `*keeper.Keeper`，以 `Settings`、`Apply`、`Status`、`SetManager` 查詢及調整。`Apply` 可重複執行，`Enabled` 決定啟用或停用。更換 AI 也是修改 `Agent` 後再 `Apply`。
- `SetManager` 會取代原管理電腦，呼叫前先取得使用者確認。`keeper.json` 有同步衝突時會拒絕，需先處理該檔案。
- `SyncRecord` 在 `Apply` 的鎖內重讀設定，再補寫或移除啟用紀錄。其他模組不可直接寫入 `keeper-devices/`，以免把舊狀態寫回。
- `EnabledElsewhere` 讀取記憶庫中的啟用紀錄，沒有時為 nil。多台時優先採用管理電腦的設定。
- `Outcome.Decisions` 是該工作目前未決的總數，包含先前的事項。`Outcome.Unfinished` 是目前沒有完成的安全核對。使用者決定後以 `Finish` 或 `munin keeper-done --decisions <剩餘數量>` 更新，不影響下次到期時間。
- `Run` 的錯誤只含工作名稱與類別，因為排程平台可能保存輸出。
- 執行模組在 `cmd/munin` 的 `init()` 將 `keeper.Job` 登記到 `keeperJobs`。錯誤以 `keeper.Failure` 標明類別：`offline`、`auth`、`storage`、`timeout`。
- 排程沒有對話可以回覆，結果留在狀態檔，由 `munin notices` 依通知模式合併告知，見[設定中心與通知](settings.md)。`Keeper.Notify` 供日後有主動通知管道時接手，每次喚醒最多一次。
- 其他模組以 `keeper.LocalDevice` 取得設備識別，以 `memory.HasRemote` 查詢有無遠端。
