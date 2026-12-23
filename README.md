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

可以請能操作本機的 AI 依本頁完成。公開庫網址尚未公布，以下以 `<公開庫網址>` 代表。兩種來源擇一，完成後都會在目前資料夾得到執行檔 `munin`（Windows 為 `munin.exe`）。

**發行包，不需要開發工具。** 從 `<公開庫網址>` 的 Releases 下載符合系統的 ZIP，解壓後進入該資料夾。檔名為 `munin_<版本>_<系統>_<架構>.zip`。

**原始碼，需要 Go 1.27 以上。** 用 Git 複製，或下載原始碼 ZIP 解壓。原始碼不含執行檔，須先在根目錄建置：

```bash
git clone <公開庫網址> munin-source    # 下載原始碼 ZIP 時改為解壓
cd munin-source
go build -buildvcs=false -o munin ./cmd/munin    # Windows 改為 -o munin.exe
```

沒有 Go 時請改用發行包。自行建置的版本不會自動更新。

接著依使用的 AI 安裝。安裝命令在上述資料夾執行，Windows 以 `.\munin.exe` 代替 `./munin`。它會把程式複製到家目錄的 `.munin/app/`，完成後可以刪除下載的資料夾。

- **可重複執行。** 只更新 Munin 自己的部分，原有指令、Skills 與工具設定不變。
- **安裝入口不等於使用共同記憶。** 需要時才另外接入，從新對話開始生效。執行初始化入口時，它會在完成後詢問是否接入目前的帳號，也可以自己執行各平台的接入命令。
- **多個帳號分別安裝。** 每個帳號有自己的設定目錄，需要共用記憶的才接入，並各取不同的名稱。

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

接入共同記憶，會在該帳號的 `CLAUDE.md` 加入一段 Munin 指引，並在 `settings.json` 加入新對話啟動時的 Hook：

```bash
~/.munin/app/munin claude-install --connect work   # work 是你為這個帳號取的名稱
CLAUDE_CONFIG_DIR=<另一個設定目錄> ~/.munin/app/munin claude-install --connect home   # 另一個帳號
```

命令許可、限制、移除方式與實測範圍見 [ai-platforms/claude/README.md](ai-platforms/claude/README.md)。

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
