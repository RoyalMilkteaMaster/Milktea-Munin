# 平台與介面支援

列出各帳號與介面能做到什麼，以及哪些經過實際驗證。平台更新後可能改變，沒有驗證的項目不代表支援。

2026-12-24 整理。實測環境為 WSL、Codex CLI 0.179.0 與 Claude Code CLI 2.1.356，全部使用合成資料。

| 用語 | 意思 |
|---|---|
| 可自動 | 新對話或背景會自行完成 |
| 需手動 | 由你呼叫入口、核准命令或自己執行 |
| 僅讀 | 只能取得內容，不能存回記憶庫 |
| 不可用 | 沒有安裝方式、會被拒絕，或碰不到你的電腦 |

## 已實測

| 帳號與介面 | 四個入口 | 新對話取得記憶 | 寫入記憶 |
|---|---|---|---|
| Codex CLI，已接入 | 需手動，`$名稱` 或 `/skills` | 可自動，由模型依指引執行，可能略過 | 需手動，沙箱外執行須核准 |
| Codex CLI，只安裝未接入 | 需手動 | 不可用 | 不可用 |
| Claude Code CLI，已接入 | 需手動，`/名稱` | 可自動，由啟動 Hook 提供 | 需手動，預設逐次請求許可 |
| Claude Code CLI，只安裝未接入 | 需手動 | 不可用 | 不可用 |
| 同一平台的另一個帳號 | 各自安裝 | 各自接入，互不影響 | 同左 |

- **唯讀與隔離。** 設為唯讀的帳號或隨拋聊天只能讀取，隔離的不可用，見[存取範圍](access-scope.md)。
- **提到換電腦。** 不會啟動任何入口。手動啟動建置後，仍要確認清單才安裝。
- **一般 Linux。** GitHub 代管的 Ubuntu 以合成資料執行全套測試與端到端檢查，包含安裝與 crontab 排程的登記與移除，見[發行前的測試](release-update.md#發行前的測試)。沒有執行真實的 AI 對話。
- **驗證範圍。** 全域安裝只在暫存設定目錄驗證，搭配不需登入的替代模型服務。真實模型只在專案層級的副本驗證。**以真實帳號進行的全域安裝與互動操作尚未驗證**，包含上表的核准與許可流程。

細節與失敗過的行為見 [Codex](../ai-platforms/codex/README.md)、[Claude Code](../ai-platforms/claude/README.md) 與[實測結果](../tests/cross-ai/results.md)。

## 未實測

下表依官方文件與 Munin 的運作方式整理，**都沒有在該介面執行過**。

| 介面 | 預期 | 依據 |
|---|---|---|
| Codex IDE 擴充功能、ChatGPT 桌面應用程式中的 Codex | 未確認 | [OpenAI 文件](https://learn.chatgpt.com/docs/build-skills)列為支援獨立 Skills，但列出的個人位置是 `~/.agents/skills`，沒有提到 Munin 使用的 `~/.codex/skills`。後者目前只在 CLI 確認會載入 |
| Claude Code IDE 擴充功能、Claude 桌面應用程式的本機工作階段 | 未確認 | [Claude Code 文件](https://code.claude.com/docs/en/skills)說明 `~/.claude/skills` 適用這台電腦的所有專案，[桌面版文件](https://code.claude.com/docs/en/desktop)說明本機工作階段也會載入。Hook 與 `munin` 的帳號判斷未確認 |
| Claude Code 網頁版與雲端工作階段 | 不可用 | [Claude Code 文件](https://code.claude.com/docs/en/skills)說明雲端工作階段不讀取電腦上的 `~/.claude/skills/`，`~/.munin/` 與記憶庫也不在該環境 |
| Codex 雲端工作 | 不可用 | 不在你的電腦上執行，碰不到 `~/.munin/` 與記憶庫。官方文件沒有說明能否使用本機 Skills |
| Google Antigravity | 入口與自動取得記憶不可用，記憶命令需手動 | 見下節 |
| ChatGPT、Claude、Gemini 的一般聊天（網頁、手機、桌面） | 僅讀，須自己貼上內容 | 不能執行本機的 `munin`。能讀取 GitHub 不代表能操作你的電腦，連接器未測試 |
| Windows 原生、macOS | 未確認 | 發行工具可以建置，但沒有在這些系統上安裝過。README 的 PowerShell 寫法同樣沒有執行過 |

## 已知限制

所有平台：

- **Git 設定檔引用了其他設定檔。** 記憶庫自己的 Git 設定含 `[include]` 或 `[includeIf]`、實際沒有設定遠端，而且這個環境不能執行 Git 時，匯入與 `memory-history` 會停止並說明。移除這些引用（把需要的設定直接寫進 `.git/config`），或讓這個環境可以執行 Git 即可解除，見[什麼時候讀取排除標記](memory-lifecycle.md#排除標記)。

## Antigravity

只查閱官方文件，並在本機模擬「沒有平台標識」時的 `munin`，沒有執行 Antigravity。

- **沒有安裝命令。** 它的 [Skills 文件](https://antigravity.google/docs/skills/)說明 AI 會依提示自行啟動 Skill，也可以用 `/名稱`，但沒有提到限定手動的方法。Munin 的入口必須只能手動啟動，因此目前不提供。請不要自行把四個入口複製過去，否則提到換電腦就可能啟動建置流程。
- **指引與啟動 Hook。** 官方文件列有全域指引（例如 `~/.gemini/GEMINI.md`）與 `SessionStart` Hook，Munin 都沒有接入，也不會修改這些檔案。
- **手動使用記憶。** 若它能執行本機命令，可以要求它執行 `~/.munin/app/munin memory-read --ai antigravity`。
- **不會被當成未接入的帳號。** Munin 只辨識 Codex 與 Claude Code。從其他平台執行時和你自己的終端機一樣，沒有設定限制就能讀寫記憶。
- **`ai:antigravity` 限制會影響你自己的終端機，也能被繞過，不是安全邊界。** 沒有附上 `--ai` 又無法辨識平台時，Munin 會套用所有 `ai:` 限制中最嚴的一項。命令也可以自稱其他平台，因此擋不住不遵守的 AI。
- **不想讓它讀寫時，請在 Antigravity 不核准 `munin` 命令。**

本機模擬執行 `munin memory-access --limit ai:antigravity=isolated` 後的結果：

| 執行的位置與參數 | 讀寫記憶 |
|---|---|
| 沒有平台標識，包含你自己的終端機，不附 `--ai` | 拒絕，查看設定的 `munin settings` 也一樣 |
| 同上，附上 `--ai antigravity` | 拒絕 |
| 同上，附上 `--ai none` 或 `--ai codex` | 可以 |
| 已接入的 Claude Code 對話 | 可以，不受影響 |

要從自己的終端機查看或讀寫時，加上 `--ai none`。解除限制用 `munin memory-access --limit ai:antigravity=read-write --confirm`。
