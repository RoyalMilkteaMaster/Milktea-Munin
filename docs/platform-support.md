# 平台與介面支援

列出各帳號與介面能做到什麼，以及哪些經過實際驗證。平台更新後可能改變，沒有驗證的項目不代表支援。

2026-12-31 整理。下表的實測環境為 WSL、Codex CLI 0.179.0 與 Claude Code CLI 2.1.356，使用合成資料。之後以真實帳號確認的項目見 [WSL 的真實帳號](#wsl-的真實帳號)。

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
- **Windows 原生。** 在 GitHub 代管環境與 Windows Sandbox 執行測試，並在 Windows Sandbox 完成安裝、Claude Code 的真實對話、與 WSL 同步及排程。**沒有在日常使用的 Windows 帳號驗證**。結果與沒有執行的項目見 [Windows](#windows)。
- **macOS。** 同樣在 GitHub 代管的環境以合成資料執行，**真實的 AI 對話沒有驗證**，見[下節](#macos)。
- **驗證範圍。** 上表的全域安裝在暫存設定目錄驗證，搭配不需登入的替代模型服務，真實模型使用專案層級的副本。真實帳號的全域安裝見下節。**互動介面的選單、核准與許可流程尚未以真實帳號驗證**。

細節與失敗過的行為見 [Codex](../ai-platforms/codex/README.md)、[Claude Code](../ai-platforms/claude/README.md) 與[實測結果](../tests/cross-ai/results.md)。

## WSL 的真實帳號

2026-12-31 在一台 WSL 接入兩個 Codex 與兩個 Claude Code 設定目錄，其中各有一個由 ORCA 1.4.310 管理。使用 Codex CLI 0.180.0 與 Claude Code CLI 2.1.358，對話以 `codex exec` 與 `claude -p` 執行。

| 項目 | 結果 |
|---|---|
| 接入 | 原有的指示內容、設定與 Hook 都保留 |
| 四個入口 | 每個目錄都列出四個。Codex 以本機替代模型確認輸入 `$名稱` 會送出對應流程。Claude Code 的兩個目錄都以真實模型逐一啟動並讀取流程。`munin-memory-init` 在已接入的目錄完成初始化與回報，同步步驟因測試沒有開放而沒有執行。**四個流程都沒有執行到底** |
| 跨平台 | Codex 記住的偏好，Claude Code 的新對話讀得到，反向亦然。隔離同一個工作目錄後，兩個平台都拒絕讀取 |
| 指示檔引用 | 引用 `~/.claude/CLAUDE.md` 的設定目錄，對話只載入一份完整指引，原有的指示也照常載入 |
| 私人遠端 | 寫入後同步成功，遠端的完整歷史沒有以 `--private` 保存的內容 |
| 排程 | `crontab` 到期時實際喚醒一次。沒有待辦時沒有啟動 AI，也沒有通知。另在相同的精簡環境，以合成的矛盾項目確認會啟動 Codex 並回報待決 |

### ORCA 與沙箱的限制

- **ORCA 會移除 Claude Code 設定檔的接入標記。** ORCA 每次以它管理的設定檔開啟 Claude Code 時，會把該設定檔的 `CLAUDE.md` 換回只有一行 `@~/.claude/CLAUDE.md`。指引仍經由引用載入，但這個設定檔變成未接入，啟動訊息不出現，記憶命令被拒絕。`settings.json` 的 Hook 不受影響。已在真實設定檔發生一次，並以 ORCA 1.4.310 的原始碼與合成設定檔重現。
  - 查看：`munin settings` 列出「曾接入，但全域指引已沒有 Munin 區段」。
  - 處理：ORCA 不改寫是符號連結的 `CLAUDE.md`。把該檔移到設定檔目錄的上一層（不要放進 `~/.claude`，ORCA 會把那裡的檔案複製到所有設定檔），在原處建立指向它的連結，再執行 `CLAUDE_CONFIG_DIR="<設定檔目錄>" ~/.munin/app/munin claude-install --connect <原名稱>`。省略 `CLAUDE_CONFIG_DIR` 時會改為處理 `~/.claude`。真實設定檔照做一次後恢復接入，新對話可以讀寫記憶。以合成設定檔確認 ORCA 再次開啟後仍為已接入，真實設定檔的這一步尚未觀察到。內容含相對路徑的引用時，須先改為完整路徑。
  - 只重新執行 `claude-install` 而不建立連結，下次開啟又會失效。
- **ORCA 管理的 Codex 帳號。** ORCA 可能把 `~/.codex/AGENTS.md` 複製到它管理的其他帳號目錄，包含沒有接入的帳號。那些對話會看到 Munin 指引，但沒有登記，不能讀寫記憶。
- **Codex 沙箱。** `workspace-write` 沙箱內不能建立或修改記憶庫的 `.git`，第一次同步須在沙箱外執行。沙箱也可能讀不到 `crontab`，這時通知會說「未確認排程存在」，請在自己的終端機以 `munin settings` 確認。
- ORCA 切換帳號與更新後的狀態只依原始碼判斷，沒有實際操作。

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
| Windows 原生的 Codex 對話 | 未確認 | 安裝與接入命令已測試，沒有在真實對話中使用過。Claude Code 已實測，見 [Windows](#windows) |

### 桌面應用程式

Claude 桌面應用程式與 Codex 應用程式能否取得 Munin 的指引、入口與記憶，**都沒有驗證**。接入前請留意：

- **可能與命令列共用設定目錄。** 2026-12-31 在一台 Windows 只查看檔案，Codex 應用程式執行時會更新 `~/.codex`，`~/.claude/projects` 也有 Claude 桌面應用程式工作目錄的對話紀錄。這時命令列接入的指引與 Hook 可能也對桌面應用程式生效。
- **Munin 依設定目錄判斷帳號，不看登入的是誰。** 同一個設定目錄改登入另一個帳號，或桌面應用程式以另一個帳號使用它時，仍算同一個已接入的帳號，可以讀寫相同的記憶。不想共用時，請讓那個帳號使用不同的設定目錄，或不要接入這個目錄。

## 已知限制

所有平台：

- **Git 設定檔引用了其他設定檔。** 記憶庫自己的 Git 設定含 `[include]` 或 `[includeIf]`、實際沒有設定遠端，而且這個環境不能執行 Git 時，匯入與 `memory-history` 會停止並說明。移除這些引用（把需要的設定直接寫進 `.git/config`），或讓這個環境可以執行 Git 即可解除，見[什麼時候讀取排除標記](memory-lifecycle.md#排除標記)。

WSL 搭配 ORCA，以及 Codex 沙箱：見 [ORCA 與沙箱的限制](#orca-與沙箱的限制)。

Windows：

- **權限位元沒有作用。** Munin 在其他系統把本機狀態與備份設為只有本人能讀寫。Windows 不採用這種設定，沿用所在資料夾的權限。
- **使用中的資料夾不能搬移或移除。** 有終端機、編輯器或 AI 停在專案或記憶庫的資料夾時，請先離開再搬移。
- **開啟中的檔案不能以更名取代。** 編輯器、同步工具或另一個 Munin 命令正開著同一個檔案時，保存可能失敗並回報錯誤，該檔案原本的內容不變。請關閉該檔案後重新執行。
- **命令較慢。** 每個命令要多次啟動 Git，代管環境中多為 Linux 的 3 到 17 倍時間，中位數約 10 倍。很多個命令同時寫入時，等鎖超過 10 秒的會回報「另一個 Munin 程序正在使用」而沒有保存，請重新執行。
- **使用電池時不執行排程。** 工作排程器的預設設定只在接上電源時啟動 Keeper。
- **許可規則不比對以 `&` 開頭的命令。** Claude Code 在 PowerShell 執行 `& "C:/…/munin.exe" …` 時，含 `*` 的許可規則都不生效，每次仍會詢問。Munin 的指引已要求直接以路徑開頭，家目錄的路徑含空格時則無法避免。
- **PowerShell 變數中的中文可能是亂碼。** 在字碼頁 950 的 Windows PowerShell 5.1，直接執行 `munin` 顯示正常，把輸出存入變數或接到其他命令時中文會損壞。先執行 `[Console]::OutputEncoding = [Text.Encoding]::UTF8` 即可。Claude Code 的對話不受影響。
- **Git 會拒絕其他使用者擁有的本機儲存庫。** 遠端是共用資料夾上的儲存庫時，推送可能因擁有者不同而失敗，內容仍留在這台電腦。確認該資料夾可信後，依輸出中 Git 的說明以 `git config --global --add safe.directory <位址>` 加入例外。
- **更新後暫時多一個檔案。** 執行中的程式不能刪除，因此安裝位置會留下 `munin.exe.<代號>.munin-old`，由下一次更新清除。

## Windows

| 環境 | 驗證內容 |
|---|---|
| GitHub 代管的 Windows | 自動測試與端到端檢查 |
| Windows Sandbox（乾淨的 Windows 11） | 自動測試與端到端檢查，以及[安裝、真實對話、同步與排程](#安裝對話同步與排程) |
| 日常使用的 Windows 帳號 | **沒有驗證。** 包含接入既有的真實設定、經由網路上的私人遠端同步，以及桌面應用程式 |

### 自動測試

全部以合成資料執行：

- **代管。** 2026-12-30，GitHub 代管的 Windows Server 2025，一台執行全套，三台分別執行耗時的 34 項。
- **Windows Sandbox。** 2026-12-31，Windows 11 企業版（組建 26100）、Go 1.27.5、Git 2.56.1，執行代管那次沒有取得通過結果、修正測試後的 11 項，並完整執行一次全套（不含耗時的 34 項）：918 項通過、77 項略過，沒有失敗。

**端到端檢查七步在兩個環境都全部通過**：初始化、寫入、讀取、查找、兩個家目錄經由本機遠端同步、Codex 與 Claude Code 的安裝與接入，以及排程。排程使用真實的工作排程器，確認啟用後有登記、停用後已移除。這項檢查沒有等到排程的時間，自動觸發的結果見[下節](#安裝對話同步與排程)。

下表以最上層的測試計算，共 1,175 項，不含之後新增的測試。生成測試只用 3 個種子。

| 結果 | 數量 | 內容 |
|---|---|---|
| 通過 | 952 | 2026-12-30 代管 941 項，另外 11 項採用 2026-12-31 Windows Sandbox 的結果。其中 31 項有部分情況略過 |
| 略過 | 77 | 替身是 shell 腳本或只模擬 Linux 與 WSL、以權限位元製造失敗、搬移使用中的資料夾、具名管道、Windows 不接受的檔名。含子案例全部略過的 7 項 |
| 套件沒有執行 | 78 | `tests/privacy-boundaries` 36 項、`tests/cross-ai` 22 項、`tests/keeper-maintenance` 11 項、`tests/newpc-reconnect` 9 項，都以 sh 替代程式模擬 AI、排程或主機 |
| 不編譯 | 68 | 只供 Linux 或類 Unix 系統的測試檔，其中 56 項屬於 `tests/offline-lifecycle` |

採用 Windows Sandbox 結果的 11 項，失敗或略過的原因都是測試本身的寫法不適用 Windows，修正後通過，產品沒有因此修改：

| 測試 | 在 2026-12-30 代管執行的結果 |
|---|---|
| `TestExternalEditsAreNeverLost`、`TestPossibleProjectsKeepTheirLimits`、`TestMutatedRecoveryRecordsAreRefusedOrMeanTheSame`、`TestOperationsLeaveOtherQuarantinedContentAlone` | 失敗 |
| `TestCopiesOfAnIsolatedProjectStayIsolated`、`TestRenamedCopyWithoutGitIsNoWiderThanUnregistered`、`TestProjectCommandsHideHandEditedCredentials`、`TestProjectUpdateWritesNothingWhenAnyCheckFails`、`TestLinkedChatsFollowTheStrictestImportSetting`、`TestAnotherRegistrationOfTheSameProjectDoesNotCarryTheIndex`、`TestEnteredPathsDoNotNameIsolatedProjects` | 略過 |

略過與沒有執行的不算通過。因此以下行為沒有在 Windows 驗證：

- Keeper 呼叫 AI 處理工作，以及 ORCA 排程。
- 更新或回復中途失敗時的還原。
- 沒有讀寫權限時的停止、還原與說明。
- 換機建置與接回、跨 AI 共用記憶、跨功能的隱私與隔離，以及離線時的完整流程。

### 安裝、對話、同步與排程

2026-12-31 在 Windows Sandbox，依 README 的 PowerShell 寫法從發行包安裝，接入已登入的 Claude Code 2.1.358，以 `claude -p` 與 Claude Haiku 5.5 對話。記憶、對話來源與既有設定都是合成內容。

| 項目 | 結果 |
|---|---|
| 沒有安裝 Git，使用 PowerShell 工具 | 記住的內容已保存，另一個目錄的新對話由啟動 Hook 取得並答對。同步回報找不到 Git，內容只留在這台電腦 |
| 安裝 Git for Windows 後，使用 Bash 工具 | 同上，記憶庫另外建立了本機 Git 並提交 |
| 原有內容 | 接入前的 `CLAUDE.md`、設定與 Hook 都保留 |
| 中文 | Hook、命令參數與輸出都正確 |
| 管理入口 | 列出四個。啟動 `/munin-settings` 後讀取了流程，查看設定的命令因測試沒有開放而沒有執行 |
| 與 WSL 同步 | 各有一份記憶庫，經由共用資料夾上的 Git 儲存庫同步，雙向都查得到對方寫入的內容，換行維持一致。推送前須先在 Windows 加入 Git 的擁有者例外，見[已知限制](#已知限制) |
| 遺忘 | WSL 遺忘一筆來自對話的記憶並同步後，Windows 重新匯入同一個來源，該對話沒有回來，同來源的新對話仍可匯入 |
| 離線修改 | 兩邊各自修改同一筆後同步，一方為現值，另一方待確認，兩邊都看得到雙方的內容 |
| 排程 | 工作排程器到時間自動喚醒 Keeper 一次。停用後登記已移除 |

互動介面的核准流程與 Codex 的真實對話沒有驗證。

## macOS

2026-12-30，GitHub 代管的 macOS 26.7.3（Apple 晶片）、Go 1.27.5、Git 2.56.1，全部為合成資料。

端到端檢查以實際的執行檔完成，每一步都通過：初始化、寫入、讀取、查找、兩個家目錄之間同步、Codex 與 Claude Code 安裝到乾淨的設定目錄，以及排程的登記與移除。

- **排程支援 `crontab`。** 已確認登記與移除，沒有等待它實際喚醒。Munin 沒有 macOS 專屬的排程方式。你的電腦不能使用 `crontab` 時，改用 ORCA，或自行執行維護。
- **真實的 AI 對話沒有驗證。** Codex 與 Claude Code 在 macOS 上是否依指引讀寫記憶、Hook 是否啟動，都沒有執行過。
- **下載的發行包沒有驗證。** 測試使用當場建置的執行檔，沒有確認 macOS 是否會阻擋從瀏覽器下載的執行檔。
- **檔名不分大小寫。** macOS 預設把只差大小寫的名稱視為同一個檔案或目錄。專案概覽的檔名或目錄大小寫與規定不同時，Munin 會停下並列出位置，不會另建一份。改正時要直接更名，只把檔案移到正確寫法的目錄沒有效果。

| 結果 | 項目 |
|---|---|
| 通過 | 8,284 項。另有 2 項（連同所屬的測試）因測試假設檔名區分大小寫而失敗，修正測試後單獨重跑通過 |
| 略過 | 14 項，見下表 |
| 沒有執行 | 5 項測試、`tests/newpc-reconnect` 套件（9 項），以及沒有測試檔的 `ai-platforms/claude`、`templates`、`tests/syncforms` |

| 沒有在 macOS 執行的測試 | 原因 |
|---|---|
| 換機建置（`tests/newpc-reconnect`）、`TestScanMachine` | 模擬 WSL 與它的 Windows 端，macOS 不查詢這些來源 |
| `TestImportRechecksSourcesAfterWaiting`、`TestDirectoryStateChangesStopAfterWaiting`、`TestImportOpensConfigOnce` | 依賴 Linux 的檔案開啟通知（inotify），macOS 沒有對應的功能 |
| `TestRestoreWriteFailureKeepsOtherSave`、`TestRestoreKeepsFileAtLinkName` | 須在檔案一出現時得知它的名稱，macOS 只通知目錄有變動 |
| `TestSystemdTimer`、`TestOrcaCLI`、`TestOrcaInstalledInHome` | systemd 與 ORCA 的這些安裝位置只用於 Linux |
| 目前目錄已刪除、檔名含無效的 UTF-8（各 1 項） | macOS 仍可取得已刪除的目錄，也不接受這種檔名 |
| 需要 Codex 或 Claude Code CLI、登入或模型額度（7 項） | 預設不執行，各平台相同 |
| 匯入來源組合中不適用的 1 項 | 各平台相同 |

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
