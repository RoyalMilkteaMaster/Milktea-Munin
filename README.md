# Milktea-Munin

換 AI 時延續工作，換電腦時帶走記憶與工作環境。Munin 在你的電腦上執行，資料由你自己保存，不回傳給作者。

| 功能 | 用途 |
|---|---|
| Memory | 讓你授權的 AI 共用偏好、決策、教訓與專案進度 |
| Requirement | 記住這台電腦的工具與設定，在其他電腦補齊 |
| Keeper | 選用的定期盤點與整理 |

三者可分開使用，安裝時都不會自動啟用。

## 四個管理入口

| 入口 | 何時使用 |
|---|---|
| `munin-memory-init` | 第一次建立或接回共同記憶 |
| `munin-make-a-requirement-backup` | 保存目前的工作環境需求 |
| `munin-newpc-requirement-setup` | 設定新電腦或補齊舊電腦 |
| `munin-settings` | 查看狀態、調整設定、啟用或停用 Keeper |

管理入口只在你明確呼叫時啟動。平常直接用自然語言工作即可，提到換電腦不會開始安裝任何東西。

## 取得 Munin

可以請能操作本機的 AI 依本頁完成。公開庫網址為 `https://github.com/RoyalMilkteaMaster/Milktea-Munin`。`<…>` 都要換成你的實際內容。兩種來源擇一，完成後都會在目前資料夾得到執行檔 `munin`（Windows 為 `munin.exe`）。

### 發行包，不需要開發工具

從 `https://github.com/RoyalMilkteaMaster/Milktea-Munin` 的 Releases 下載符合系統的 ZIP，檔名為 `munin_<版本>_<系統>_<架構>.zip`。它沒有外層資料夾，請解壓到一個新的資料夾，再進入該資料夾：

```bash
cd "<解壓發行包的資料夾>"
```

### 原始碼，需要 Go 1.27 以上

用 Git 複製：

```bash
git clone https://github.com/RoyalMilkteaMaster/Milktea-Munin munin-source
cd munin-source
```

或下載原始碼 ZIP。解壓後會多一層資料夾，名稱依公開庫與分支而定，請進入含有 `go.mod` 的那一層：

```bash
cd "<含有 go.mod 的資料夾>"
```

原始碼不含執行檔，兩種方式都要接著在這個資料夾建置：

```bash
go build -buildvcs=false -o munin ./cmd/munin    # Windows 改為 -o munin.exe
```

沒有 Go 時請改用發行包。自行建置的版本不會自動更新。

### 安裝

接著依使用的 AI 安裝，只用一種就裝一種。該 AI 須先啟動過一次，否則會因為找不到設定目錄而停止。安裝命令在 `munin` 所在的資料夾執行，它會把程式複製到家目錄的 `.munin/app/`，完成後可以刪除下載的資料夾。

本頁的指令以 Bash 為準。Windows PowerShell 改用 `.\munin.exe` 代替 `./munin`，`& "$HOME\.munin\app\munin.exe"` 代替 `~/.munin/app/munin`。這些寫法已在乾淨的 Windows 11 以 Windows PowerShell 5.1 執行過。Windows 與 WSL 是兩個環境，在哪裡使用 AI 就在哪裡安裝。

- **可重複執行。** 只更新 Munin 自己的部分，原有指令、Skills 與工具設定不變。
- **安裝入口不等於使用共同記憶。** 需要時才另外接入，從新對話開始生效。先執行初始化入口建立記憶庫，它會在完成後詢問是否接入目前的帳號。在新電腦以 `munin-newpc-requirement-setup` 接回 Memory 時也會詢問，不必再執行初始化。也可以之後自己執行各平台的接入命令。
- **多個帳號分別安裝。** 每個帳號有自己的設定目錄，需要共用記憶的才接入，並各取不同的名稱。
- **其他 AI 與介面。** 目前只提供 Codex 與 Claude Code 的安裝命令。IDE、桌面版、網頁聊天與 Antigravity 的支援情況與驗證範圍，見原始碼庫的 `docs/platform-support.md`。
- **macOS。** 安裝、記憶、同步與 `crontab` 排程的登記已在代管環境以合成資料測試，真實的 AI 對話沒有驗證。

## Codex

```bash
./munin codex-install
```

開啟新的 Codex 對話，輸入下列名稱，或用 `/skills` 選取：

```text
$munin-memory-init
$munin-make-a-requirement-backup
$munin-newpc-requirement-setup
$munin-settings
```

Codex 使用 `$`，輸入 `/munin-settings` 不會啟動入口。

接入共同記憶，會在該帳號的 `AGENTS.md` 加入一段 Munin 指引：

```bash
~/.munin/app/munin codex-install --connect work   # work 是你為這個帳號取的名稱
~/.munin/app/munin codex-install --codex-home <另一個設定目錄> --connect home   # 另一個帳號
```

沙箱限制、移除方式與實測範圍見 [ai-platforms/codex/README.md](ai-platforms/codex/README.md)。

## Claude Code

```bash
./munin claude-install
```

開啟新的 Claude Code 對話，在任何專案輸入：

```text
/munin-memory-init
/munin-make-a-requirement-backup
/munin-newpc-requirement-setup
/munin-settings
```

名稱沒有命名空間前綴。

接入共同記憶，會在該帳號的 `CLAUDE.md` 加入一段 Munin 指引（已引用另一個 Claude Code 帳號的指示檔，且其中有完整指引時，只加入簡短標記），並在 `settings.json` 加入新對話啟動時的 Hook：

```bash
~/.munin/app/munin claude-install --connect work   # work 是你為這個帳號取的名稱
CLAUDE_CONFIG_DIR=<另一個設定目錄> ~/.munin/app/munin claude-install --connect home   # 另一個帳號
```

PowerShell 先執行 `$env:CLAUDE_CONFIG_DIR = "<另一個設定目錄>"`，再執行接入命令。它在同一個視窗會持續生效，完成後請關閉視窗，否則之後的命令仍會指向另一個帳號。

命令許可、限制、移除方式與實測範圍見 [ai-platforms/claude/README.md](ai-platforms/claude/README.md)。

## 匯入既有記憶

可以請 AI「把原生記憶匯入 Munin」。每個來源都由你逐一授權，預設只為過去的對話建立索引，需要時才讀取原文。各種來源有沒有以真實資料驗證，見[匯入說明](docs/memory-import.md#來源)。

## 封存、忘記與復原

直接告訴 AI「封存」或「忘記」某件事即可。封存後不再主動帶入，仍可查到。忘記後立即停用，30 天內可復原，期滿移除，執行忘記的環境也不會再由同一來源匯入它。

設定了私人遠端時，忘記一筆來自對話的記憶並同步後，其他設備也不再匯入同一個對話，復原並同步後解除。下列情形沒有這項保護，要在其他設備另外處理，否則可能再匯入並同步回來：

- 來源是原生記憶或指定文件。
- 內容從未提交到 Git，或只留在這台電腦（`private/`、受授權限制）。
- Windows 與 WSL 共用同一份記憶庫，但沒有設定遠端。
- 忘記之後還沒同步，就改由另一個執行環境負責同步。
- 把記憶庫換成舊的副本，在其中忘記再復原。
- 兩台都忘記同一項而其中一台復原，到另一台再次同步為止。

徹底刪除或復原期滿之後，這個對話永久不再匯入，沒有命令可以解除。設定了遠端而 Git 無法執行或讀取時，匯入與歷史查閱會停止並說明原因，記住與更正照常。做法與細節見原始碼庫的 `docs/memory-lifecycle.md`。其他地方另外記載的相同資訊仍可能出現。

徹底刪除前會先列出範圍，由你確認。Munin 不改寫 Git 歷史，也無法清除其他設備、遠端、備份與各 AI 平台自己的紀錄，這些副本會逐項列出。

## 資料與隱私

| 位置 | 內容 |
|---|---|
| `~/agents-memory/` | 你的記憶與可攜需求，可自行選擇是否用私人 Git 同步 |
| `~/agents-memory/private/` | 只留在這台電腦的記憶，不進 Git |
| `~/.munin/` | 程式、本機設定與狀態 |

### 在其他電腦使用同一份記憶

自己建立一個空的私人 Git 儲存庫，在每台電腦初始化共同記憶後各執行一次：

```bash
~/.munin/app/munin memory-sync --remote <你的私人儲存庫位址> --confirm
```

之後在開始時取得其他設備的內容，在結束與保存記憶時自動同步。登入方式由你先以 Git 設定好，Munin 不保存密碼。沒有 Git 或遠端也能使用，內容只留在這台電腦。同步範圍、衝突與改為本機限定的做法見原始碼庫的 `docs/git-sync.md`。

Munin 的帳號與專案限制只管理經由 Munin 的存取，無法阻止有檔案權限的程式直接讀檔。詳細說明在原始碼庫的 `docs/`。
