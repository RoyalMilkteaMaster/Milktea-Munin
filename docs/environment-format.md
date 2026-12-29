# 可攜需求格式

本文定義工作環境盤點與可攜需求的資料。範例皆為合成資料。

## 位置

| 內容 | 位置 | 同步 |
|---|---|---|
| 共用需求 | `<Data Root>/environment/common/requirements.yaml` | 可同步 |
| 個別清單 | `<Data Root>/environment/profiles/<名稱>.yaml`，有差異時才建立 | 可同步 |
| 本機基準 | `<Runtime Root>/environment/baseline.json`，含日期、已安裝版本、位置與各來源盤點結果 | 只留本機 |
| 清單選擇 | `<Runtime Root>/config.json` 的 `environment` 鍵，例如 `{"mode":"layered","profile":"laptop"}`。有此鍵表示已使用過環境備份或建置 | 只留本機 |
| 建置紀錄 | `<Runtime Root>/environment/setup.json`，依項目與環境記錄上次未勾選、本人回報已完成、失敗與不相容的結果。是否已安裝一律以重新盤點為準 | 只留本機 |

## 寫入失敗與其他程式同時修改

`requirement-backup` 與 `settings` 會先後改寫 `config.json`、共用需求與個別清單。後面的步驟失敗時，前面已改寫的部分會還原。

**Munin 的命令之間由鎖保證。** 改寫這三個檔案的命令都持有同一把鎖（`config.json.lock`），從寫入到還原完成才放開，因此不會互相覆寫。沒有持有鎖的寫入會被拒絕。

**編輯器、同步程式等不使用這把鎖的程式，Munin 盡力保留它們的修改，但不能保證。** 做法如下：

- 寫入以前再核對一次，內容已被修改就停止，不覆寫。
- 還原時只處理仍是這次寫入的內容，其他的保留並回報。
- 還原清單時，先把目前的檔案移開再核對，放回時不取代已出現的檔案。無法放回時保留移開的檔案，並回報位置。
- 只移除這次建立、而且仍是空的目錄。

其他程式恰好在下列瞬間修改同一個檔案時，修改仍會遺失，而且不會有任何訊息：

| 時機 | 大約長度 |
|---|---|
| 寫入或還原 `config.json` 時，最後一次核對之後、更名之前 | 數微秒 |
| 寫入清單時，最後一次核對之後、更名之前 | 數微秒 |
| 還原清單時，其他程式在移開以前已開啟檔案，核對之後才直接寫入同一個檔案。另存再更名的保存方式不受影響 | 1 微秒以下 |

長度是在 Linux 本機磁碟上以一般大小的檔案實測換算。檔案很大、磁碟較慢或系統忙碌時會更長，例如 1 MiB 的 `config.json` 約 2 毫秒。`config.json` 不採用先移開的做法，因為移開期間的其他命令會讀不到授權限制，中斷時也會失去整份設定。

| 看到的情形 | 處理 |
|---|---|
| 「檔案已被其他修改或刪除，保留現況，請使用者檢查」或「本機設定已被其他修改，保留現況」 | 其他程式的修改仍在原處。檢查內容後重新執行命令 |
| 「移開的檔案在 …，這次寫入以前的內容在 …」 | 比較訊息中的檔案與原位置的檔案，把需要的內容放回原位置，再移除其餘檔案 |
| 「無法準備原本的內容，檔案保留現況」 | 磁碟空間不足，或檔案系統不支援硬連結，例如 exFAT。清單沒有還原，通常是這次寫入的內容，檢查後重新執行 |
| 「這次建立的目錄已被其他修改」 | 該位置已是其他程式的檔案，Munin 沒有變更它。移到別處後重新執行 |
| 沒有訊息，但剛才在編輯器或其他程式保存的修改不見了 | 屬於上表的瞬間，重新保存即可。執行這些命令時不要同時編輯這三個檔案，就不會發生 |

## 需求檔案

```yaml
version: 1
items:
  - id: apt:ripgrep
    name: ripgrep
    kind: cli
    purpose: 搜尋文字
    source: apt:ripgrep
    category: required
    environments: [wsl]
    version: '>=14'
```

| 欄位 | 內容 |
|---|---|
| `id` | 穩定識別，格式為 `來源:名稱`。之後改用其他安裝來源也不變 |
| `name`、`purpose` | 名稱與用途 |
| `kind` | `app`、`ai`、`cli`、`mcp`、`skill`、`language`、`package`、`git`、`wsl`、`terminal`、`browser`、`orca` |
| `source` | 取得方式。套件管理器寫成 `winget:`、`apt:`、`snap:`、`flatpak:`、`brew:`、`cask:`、`npm:`、`pip:`、`pipx:`、`uv:`、`cargo:` 加套件名，也可用官方網址。設定類項目與 `id` 相同 |
| `category` | `required` 必要、`optional` 選用、`project` 專案限定、`ignored` 永久忽略 |
| `recommended` | `true` 表示推薦的選用項目 |
| `environments` | `windows`、`wsl`、`linux`、`macos`。省略表示全部 |
| `version` | 必要的版本條件，例如 `>=1.2` 或 `>=1.2,<2`。省略表示不限，不會自動填入已安裝版本 |
| `value` | 設定類項目的值，例如 Git 或 ORCA 偏好。自動化為排程與 AI，Bot 為 AI |
| `values` | 各環境的值不同時使用，例如 `{windows: "true", wsl: input}`。有列出的環境以此為準，其餘沿用 `value`。程式以 `Requirement.ValueIn` 取值 |
| `aliases` | 視為同一項的其他識別，用於改名、合併或替代 |

項目以 `id` 與 `aliases` 辨識。套件類項目另以 `source` 辨識，因此改填 `source` 就能換成另一個套件。MCP、Skill 與外掛的 `source` 只說明取得方式，與同名套件是不同項目。

忽略以外的分類必須有名稱、類型、用途、來源與適用環境。寫入時拒絕本機路徑與疑似憑證。手動編輯的內容若疑似含憑證，備份與建置報告都會隱藏該內容並提醒移除。可以手動編輯，程式只改動有變更的條目，保留註解與不認得的欄位。

## 清單模式

| 模式 | 生效內容 |
|---|---|
| `layered`（預設） | 共用需求加個別清單。個別清單中相同 `id` 的條目整筆取代共用條目 |
| `single` | 只用共用需求 |
| `independent` | 只用個別清單 |

個別清單以 `base` 記錄模式，`common` 為共用加差異，`none` 為完全獨立。其他電腦使用同名清單時依此判斷。

`layered` 模式的新需求預設寫入共用清單。修改既有共用需求預設只寫入個別清單，要影響其他電腦必須指明 `scope: common`。某台電腦移除工具不會改動任何需求，需由使用者決定。

## 本人清單與決定檔

兩者都是一次性輸入，放在暫存位置，用後刪除。

```yaml
# 本人清單（--list）。欄位同需求檔案，每項至少有 name 或 id
items:
  - {name: ripgrep, purpose: 搜尋文字, category: required}
```

```yaml
# 決定檔（--apply）
items:                                  # 分類或修改，沒寫到的欄位沿用盤點建議或現有內容
  - {id: apt:ripgrep, purpose: 搜尋文字, category: required}
  - {id: "winget:Synthetic.Old", source: "winget:Synthetic.New", scope: common}   # 改名
ignore: [apt:synthetic-noise]           # 永久忽略，不再詢問
keep: [npm:synthetic-tool]              # 本機已移除或改變，但需求維持不變
```

- 本人清單明列的欄位會覆蓋盤點建議。與已確認的需求不同時列為待決，不直接改寫需求。只寫名稱的項目若先前已忽略，會重新詢問。
- 各環境的設定值不同時，待決清單逐一列出，直接確認就會存成 `values`。指定 `value` 表示所有環境使用同一個值，縮小 `environments` 表示只確認部分環境。
- 同一項在多個環境各有變動時，確認一次會套用全部變動。只列出部分 `environments` 時，其餘新環境維持待決。
- 各環境的來源不同，或只有部分適用環境的來源改變時，必須指明 `source`。要分別保存，第二筆使用自己的 `id`，並把原識別放入 `aliases`。
- 同一項可以同時列在 `items` 與 `keep`：依 `items` 修改需求，不採用本機的變動。
- 沒有寫到的待決項目維持待決，下次會再列出。任何一項不合格時全部不套用。

## 建置與確認檔

`munin requirement-setup` 比對需求與這台電腦，不變更資料。使用者確認後以 `--apply` 套用確認檔，用後刪除。

```yaml
install:                                 # 各環境這次要安裝或設定的項目
  wsl: [npm:synthetic-tool]
  windows: [winget:Synthetic.Editor]
done:                                    # 本人已處理，但盤點無法確認。之後列入 install 即取消
  windows: ["user:Synthetic Portal"]
restore: [memory, keeper]                # 要接回的功能
keeper: {frequency: balanced, agent: codex, scheduler: orca, workspace: synthetic}   # 可省略
```

同一項需求在各環境分開勾選，只執行 `install` 在該環境明列的項目。有清單沒有的識別、專案限定或忽略的項目、不認得的欄位或沒有啟用紀錄的功能時，全部不執行。

| 需求 | 處理 |
|---|---|
| `required`、`recommended` 的選用 | 預設勾選，上次未勾選者除外 |
| 其他選用 | 不預選 |
| `project`、`ignored` | 延後、不安裝 |
| 版本過舊，且由同一來源安裝 | 列為更新。版本過新、版本不明或由其他方式安裝時由本人處理 |
| 只有名稱相同的工具，且需求是 `package` 或範圍套件（例如 `npm:@types/node`） | 不能確認是同一項，列為缺項但不預選 |
| 安裝工具回報不相容 | 列為不相容並保留結果，主動列入 `install` 才會重試 |
| Git 偏好 | 未設定時寫入。已有不同的值時不預選，勾選才改寫 |
| `apt`、`snap` | 需要管理員授權，只列出指令，由本人執行 |
| MCP、Skill、外掛、WSL 發行版、ORCA 設定、官方網址 | 沒有可靠的自動方式，列為人工處理 |

- 可自動安裝的來源為 `winget`、`npm`、`pip`、`uv`、`cargo`、`flatpak`、`brew`、`cask`、`pipx`。程式不代為同意授權條款。
- `winget`、`brew`、`cask`、`flatpak` 只能安裝最新版，版本條件含上限或指定版本時由本人處理。
- 確認前以唯讀查詢驗證來源：`npm install --dry-run`、`apt-get install -s`、`flatpak remote-info`、`snap info`、`brew info`、`winget show`。前三者會依處理器架構判斷，其他來源與查詢失敗的項目列為「硬體相容性未能事先確認」。處理器架構以外的硬體需求（例如顯示卡、記憶體）不在檢查範圍。
- `done` 只用於盤點看不到、版本不明或只有同名工具的項目。盤點能看到的項目一律以當次結果為準。
- `=1.2` 涵蓋 `1.2.x`。其他條件省略的部分視為 0，因此 `<=1.2` 不含 `1.2.9`。比對只看開頭的數字，不分辨預覽版。
- 安裝後會重新盤點，仍不符合需求就列為失敗。
- ORCA 偏好與自動化目前由本人在 ORCA 設定，Munin 不會自動恢復。原因是 ORCA 沒有設定偏好的指令，自動化又需要未備份的指示內容。這個做法是否足夠，**待使用者確認**。
- 清單列出 ORCA 項目已核准的值，重跑時以盤點核對，相符即列為已符合。
- 盤點失敗時，沒有自動安裝方式的項目仍列出核准的值。本人先核對，確認缺少或不同時才處理，完成後以 `done` 回報。
- Claude Code、Codex 與 GitHub CLI 以官方指令查詢及執行登入（`--login <識別>`），憑證由官方工具保存。其他 AI 工具的登入狀態由本人確認。

原先啟用的功能依下列紀錄判斷。這台電腦已停用的功能不接回：

| 功能 | 紀錄 |
|---|---|
| Memory | 本機的 `memory_enabled`，或 Data Root 有 `MEMORY.md` |
| Keeper | 本機的 `keeper` 設定，或 Data Root 的 `keeper-devices/` 有任一設備的啟用紀錄，見 [Keeper](keeper.md)。`keeper.json` 只表示管理電腦，不作為依據 |

- 接回 Memory 不等於接入 AI 帳號。建置報告會列出已接入與尚未接入的帳號，兩個平台的建置入口在使用者同意後接入目前的帳號，不必另外執行初始化。
- 帳號、專案與隨拋聊天的限制只存在各台電腦，不會帶來，需要時以 `munin memory-access` 重新設定。
- 排程依新電腦可用的方式建立。要改由 ORCA 喚醒時，在確認檔的 `keeper` 指明 `scheduler: orca` 與 `workspace`。

## 盤點來源

| 環境 | 來源 |
|---|---|
| WSL、Linux | apt（手動安裝的套件）、snap、flatpak、brew |
| macOS | brew、cask |
| 上述各環境 | npm、pip、pipx、uv、cargo、常用指令、全域 Git 偏好 |
| Windows（可由 WSL 查詢） | winget、已安裝應用程式、Microsoft Store 套件、npm、pip、uv、cargo、常用指令、全域 Git 偏好、WSL 發行版 |
| AI 設定 | Claude Code 與 Codex 的 MCP、Skills、外掛，Claude Desktop、Gemini、Antigravity 的 MCP |
| ORCA | 可攜偏好、自動化的名稱與排程、Bot 名稱 |

- MCP 只取名稱、套件名、指定的版本與網址主機，不讀環境變數與其他參數。ORCA 自動化與 Bot 的指示內容不複製，備份結果會列出這些項目，由本人在清除舊電腦前另行保存。Keeper 自己的喚醒項目由接回 Keeper 重建，不列入盤點。只有名稱完全符合 `Munin Keeper <設備識別>` 才視為喚醒項目。
- Munin 的四個入口由 `munin claude-install` 與 `munin codex-install` 帶入，不進入盤點，也不需要寫入本人清單。只略過名稱是四個入口之一、而且帶有安裝標記的 Skill，自己寫的同名 Skill 與改名的副本照常列出。因此 `claude-skill:munin-settings` 這類識別一律指自己寫的那一個，只有它存在才算具備，Munin 的入口不能代替。先前若曾把入口確認為需求，會如實列為缺少，在決定檔將它改為 `category: ignored` 並指明 `scope: common`，或手動移除該筆。改為忽略後，自己寫的同名 Skill 也不再詢問。
- Linux 與 WSL 的 ORCA 指令是 `orca-ide`，與 Keeper 使用相同的尋找順序，不執行 PATH 中的 `orca`。
- 盤點失敗或找不到來源時，不會把該來源的項目判斷為已移除。
- 未涵蓋：平台帳號端的連接器、瀏覽器擴充功能、專案內的 MCP、其他套件管理器，以及存在 ORCA 資料庫中的偏好。由本人清單補充。
