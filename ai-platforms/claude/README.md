# Claude Code 版

安裝與呼叫的基本步驟見專案根目錄的 `README.md`。本文說明 Claude Code 專屬的行為與限制。

## 安裝內容

`munin claude-install` 只寫入下列位置，`<設定目錄>` 為 `CLAUDE_CONFIG_DIR` 或家目錄下的 `.claude`。

| 位置 | 內容 |
|---|---|
| `~/.munin/app/` | 程式與四個流程，各帳號共用。已有較新的發行版時保留該版，並由它完成安裝 |
| `<設定目錄>/skills/munin-*/` | 四個入口，指向上述流程，並設為只能手動呼叫 |
| `<設定目錄>/CLAUDE.md` | 只在指定 `--connect` 後，加入 `munin:begin` 與 `munin:end` 標記之間的區段。已引用另一份 Claude Code 版指引時只寫入簡短標記，見下節 |
| `<設定目錄>/settings.json` | 只在指定 `--connect` 後，加入兩個 `SessionStart` Hook。保留其他設定與順序，縮排統一為兩格 |
| `~/.munin/config.json` 的 `connected_accounts` | 已接入的設定目錄與帳號識別 |

- 同名 Skill 不是由 Munin 安裝、`settings.json` 無法解析或標記不完整時，停止並說明，設定目錄不變。
- 接入須先啟用 Memory。帳號識別為 `claude/<名稱>`，接入後固定，授權限制以它為準，見 `munin memory-access`。不同設定目錄須使用不同名稱。原目錄移走或移除指引後，名稱可由新位置使用。
- `munin update` 會更新程式與流程。入口、指引與 Hook 在重新執行 `~/.munin/app/munin claude-install` 時更新。`~/.munin/app/` 內的檔案遺失時，從相同或較新版本的發行包重新執行 `claude-install` 即可補齊。
- 移除：刪除 `<設定目錄>/skills/` 的四個 `munin-*` 資料夾、`CLAUDE.md` 中兩個標記與其間的內容，以及 `settings.json` 中含 `claude-session-start` 的 Hook。移除指引區段後，該帳號即視為未接入。記憶庫不受影響。

## 指示檔引用另一個帳號的指示檔

`<設定目錄>/CLAUDE.md` 可用一行 `@路徑` 引用另一個檔案，例如 `@~/.claude/CLAUDE.md`，Claude Code 會一併載入。引用的檔案已有完整的 Munin 指引時，接入只寫入簡短的標記區段，不重複寫入指引，對話只取得一份。帳號名稱、授權與 Hook 仍各自獨立，移除標記區段後同樣視為未接入。

- 安裝時才判斷。被引用的設定目錄移除 Munin，或引用行增減後，須在引用方重新執行 `munin claude-install`，指引才會補上或改為簡短標記。移除之後、重新安裝之前，引用方仍是已接入，但對話沒有指引，只有 Hook 提供的背景。
- 其他工具把 `CLAUDE.md` 換回原樣時，標記一併消失，這個目錄就變成未接入，`munin settings` 會列出。ORCA 管理的設定檔每次開啟都會這樣，處理方式見原始碼庫的 `docs/platform-support.md`。
- 只認 Claude Code 版的完整指引。引用 Codex 的 `AGENTS.md` 時照常寫入完整指引，因為 Codex 版要求命令附上 `--ai codex`，會讓這個帳號以 Codex 的身分判定授權。這時對話會同時載入兩個平台各一份指引，建議不要引用 Codex 的指示檔。區段缺少結束標記時也不算完整。
- 相對路徑以引用它的檔案為準，最多經過四層引用，不計程式碼與註解內的路徑。
- 安裝程式不完整解析 Markdown。無法確定引用是否在程式碼內時不計，照常寫入完整指引，對話最多重複一份，不會沒有指引。因此引用請寫在自己的一行、前後留空白行，並放在檔案前段。下列寫法可能不計：
  - 寫在引言、HTML 區塊或表格附近，中間沒有空白行。
  - 空白行之後縮排四格以上。
  - 同一段有未成對的反引號。
  - 前面有程式碼區塊的結尾與開頭沒有對齊、區塊內容縮排比開頭少，或 HTML 區塊內有程式碼區塊符號。這時該處之後的引用都不計。

## 新對話如何取得背景

1. `SessionStart` Hook 在新對話與 `/clear` 後執行 `munin claude-session-start`，把背景與待告知事項送入對話。恢復、壓縮與分支的對話不重送。
2. Hook 沒有執行時（例如設定了 `disableAllHooks`），`CLAUDE.md` 的指引要求 AI 自行執行一次 `munin memory-read`。是否執行由模型決定，不保證每次執行。
3. 必要規則過長、超過 Hook 的輸出上限時，啟動訊息會要求 AI 改以命令完整讀取，不提供截斷的內容。

另一個 Hook 在背景檢查版本，24 小時內最多一次，不輸出，也不延後對話。結果在之後的新對話依通知模式告知。以 `claude -p` 等方式無人值守執行時，只提供背景，通知留給下一個有人使用的對話。

## 帳號與授權

在 Claude Code 內執行時，`munin` 依環境變數判斷平台、設定目錄、執行環境與對話，依工作目錄判斷專案。`--ai`、`--account`、`--project`、`--environment` 與 `--conversation` 都不能讓可讀寫的範圍比偵測到的更寬。因此下列情況都不能取得已接入帳號的記憶：

- 另一個設定目錄以 `@~/.claude/CLAUDE.md` 引用，或直接複製已接入帳號的指引與設定。
- 只安裝入口、尚未接入的帳號，包含它自稱其他平台，或由它啟動的 Codex 等其他 AI。這類帳號仍可使用環境備份、建置與設定中心。
- 被隔離的帳號、專案、執行環境或隨拋對話，改用其他識別重試。

工作目錄不屬於任何已登記的專案時，`--project` 才生效。指引不要求填寫。

這項判斷防止誤用，不是安全隔離。能執行任意命令的對話仍可改寫環境變數，或直接讀取記憶庫檔案。

子代理與主對話的環境變數相同，程式無法分辨。指引要求子代理不執行 Munin 命令，由主對話把適用的紅燈與限制寫進交辦內容，這項限制依賴模型遵守。內建的 Explore 與 Plan 子代理依官方文件不載入 `CLAUDE.md`，也就沒有這些指引。

## 實測結果

2026-12-23，Claude Code CLI 2.1.356，WSL，全部使用合成資料。「全域」指暫存設定目錄的實際安裝，未登入。「專案副本」指真實登入，但把安裝結果放在暫存專案內，只載入專案層級設定。

| 能力 | 結果 | 說明 |
|---|---|---|
| 列出入口 | 可自動 | 全域：刪除下載目錄後，兩個帳號在其他專案都列出四個 `munin-*`，沒有命名空間前綴 |
| 啟動入口 | 需手動 | 專案副本：四個 `/名稱` 各自讀取對應流程並執行。入口設為 `disable-model-invocation`，AI 不能自行啟動 |
| 一般提到換電腦 | 不啟動 | 專案副本：沒有讀取流程，也沒有執行任何管理命令 |
| 新對話取得背景 | 可自動 | 全域：Hook 有執行並輸出背景。專案副本：回答引用了合成紅燈 |
| 沒有 Hook 時取得背景 | 可自動，不保證 | 專案副本：AI 依指引執行了一次 `memory-read` |
| 執行 `munin` 命令 | 需手動 | 預設逐次請求許可，見下節。Hook 不受此限 |
| 未接入的帳號 | 不可用 | 記憶命令一律拒絕，Hook 不輸出 |
| general-purpose 子代理 | 不可用 | 專案副本：載入同一份指引，沒有收到啟動訊息，也沒有執行 `munin` |

與 Codex 並用及搭配其他 Skill 的結果，見原始碼庫的 `tests/cross-ai/results.md`。

以真實帳號進行的全域安裝在 WSL 與 Windows Sandbox 驗證，見原始碼庫的 `docs/platform-support.md`。尚未驗證：互動式選單、IDE 擴充功能、桌面應用程式與網頁版。

## 選用：命令許可

安裝程式不會新增許可。想減少詢問，可由本人在 `<設定目錄>/settings.json` 的 `permissions.allow` 加入只讀取的命令，路徑換成 `~/.munin/app/munin` 的完整路徑：

```json
"Bash(/home/<使用者>/.munin/app/munin memory-read *)",
"Bash(/home/<使用者>/.munin/app/munin memory-check *)",
"Bash(/home/<使用者>/.munin/app/munin memory-search *)"
```

Windows 沒有 Git Bash 時使用 PowerShell 工具，有 Git Bash 時兩種工具都可能使用，因此兩種都要加入。路徑用正斜線：

```json
"PowerShell(C:/Users/<使用者>/.munin/app/munin.exe memory-read *)",
"Bash(C:/Users/<使用者>/.munin/app/munin.exe memory-read *)"
```

其他命令照此類推。以 `&` 開頭的 PowerShell 命令不符合這些規則，路徑含空格時因此仍會詢問。

不要加入改變授權、設定或安裝軟體的命令。
