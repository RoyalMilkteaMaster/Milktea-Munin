# 私人記憶庫格式

本文定義各模組共用的檔案與條目格式。範例皆為合成資料。

## 位置

| 項目 | 規則 |
|---|---|
| Runtime Root | 預設為家目錄下的 `.munin/`，可用環境變數 `MUNIN_RUNTIME_ROOT` 指定完整路徑 |
| Data Root | 記在 `.munin/config.json` 的 `data_root`，必須是完整路徑。首次使用預設為家目錄下的 `agents-memory/`，程式以 `memory.ConnectedDataRoot` 取得 |
| `config.json` | 各模組共用的 JSON 物件，各用自己的鍵，改寫時保留不認得的鍵。`memory_enabled` 表示已啟用 Memory，`keeper` 見 [Keeper](keeper.md)，`environment` 見[可攜需求格式](environment-format.md)，`connected_accounts` 是已接入的平台設定目錄與帳號識別的對照，`import_sources` 是使用者授權的匯入來源，見[匯入](memory-import.md)。只有 `data_root` 時，表示其他功能使用同一位置，Memory 尚未啟用。改寫一律經過 `memory.UpdateConfig`，它會取得跨程序鎖 |
| 可攜工作環境需求 | Data Root 的 `environment/`，格式見[可攜需求格式](environment-format.md) |

初始化只建立 `MEMORY.md`、`USER.md`、`PREFERENCES.md`、`RULES.md` 與排除 `/private/` 的 `.gitignore`。其他分類在有內容時才建立。檔案為 UTF-8，須容許使用者手動編輯及 CRLF 換行。

`settings.json` 位於 Data Root，保存可跨設備沿用的一般偏好，不含記憶內容，首次設定時才建立。可用的設定見 [settings.md](settings.md)，授權設定與偏好順序見 [access-scope.md](access-scope.md)。

## 條目

一個檔案可放多筆條目。條目從二級標題開始，標題下一行是單行 JSON 註解，正文到下一個二級標題或檔案結尾為止。正文需要小標題時從三級開始。

```markdown
## 回覆語言
<!-- munin {"id":"m-5f0c2a9e71b34d68","kind":"preference","scope":["global"],"sources":["user:2026-01-05"],"status":"active"} -->
使用繁體中文回覆。

## 不直接改正式資料庫
<!-- munin {"id":"m-91d7e3b05ac2486f","kind":"lesson","scope":["project:p-synthetic"],"sources":["user:2026-01-06"],"status":"active","level":"red","reason":"曾造成資料遺失","time":"2026-01-06","exceptions":["使用者當次明確同意"]} -->
先在副本驗證，再由使用者確認。
```

| 欄位 | 內容 |
|---|---|
| `id` | 穩定識別，`m-` 加 16 位隨機十六進位字元。改標題、正文或搬移檔案都不變 |
| `kind` | `profile`、`preference`、`rule`、`decision`、`lesson`、`overview`、`daily`、`history` |
| `scope` | 適用範圍陣列，須全部符合才適用。`global` 或 `project:`、`domain:`、`environment:`、`ai:` 加識別值。不寫入本機路徑 |
| `sources` | 來源陣列，格式為 `類型:識別`，例如 `user:日期`。匯入的來源為 `類型:雜湊@版本`，見[增量紀錄](memory-import.md#增量紀錄) |
| `status` | `active`、`pending`（待確認）、`archived`，封存與遺忘見 [memory-lifecycle.md](memory-lifecycle.md) |
| `level`、`reason`、`time`、`exceptions` | 教訓專用。`level` 為 `red`、`orange` 或 `yellow` |
| `replaces` | 只用於 `pending`。採用後要更新的條目識別，沒有時表示採用後成為新條目。見 [記憶寫入](memory-write.md) |
| `progress_sum` | 只用於 `daily`，沒有時省略。`project-update` 寫入進度時整筆的摘要，由識別、專案、標題與正文算出，不含原文。與現在的內容相符時，這一筆才屬於 Munin，不相符時忽略，下次改寫時移除。請勿手動填寫，見[每日摘要屬於誰](memory-lifecycle.md#每日摘要屬於誰) |

- **版本不寫進檔案。** 讀取時對整筆條目（標題、註解與正文，換行統一為 LF，去除結尾的空白行）計算 SHA-256。寫入前重算並與所見版本比對，手動修改也會被發現。
- JSON 由 Go `encoding/json` 產生，會跳脫 `>`，內容不會提早結束註解。讀取時忽略不認得的欄位，改寫時保留。
- 已知欄位（上表所列）的名稱不分大小寫，例如 `Status` 就是 `status`，改寫時一律寫成上表的名稱。不認得的欄位維持原本的大小寫，大小寫不同就是不同的欄位。
- 任何文字都可以是自訂欄位的名稱，包含空字串與空白。同一欄位出現不只一次時，讀取以最後一個為準。改寫只能留下一個值，因此更正、封存、採用候選與寫入進度都不執行，也不變更任何檔案，由使用者開啟檔案只保留要使用的一個。整筆遺忘也須先修正，徹底刪除不受影響。
- 正文前後的空白行不算內容，第一行的縮排與行尾的空白都保留。一行以 LF 或 CRLF 結束，其他字元都屬於那一行。
- 行尾另有單獨的 CR，因此改寫會改變內容時，不寫入並說明原因。檔案最後一行以單獨的 CR 結尾時，也不在後面加入條目。
- 沒有註解的二級標題與其他文字是使用者手寫內容。讀取時可用，沒有穩定識別，任何模組都不得覆寫或刪除。
- 本機限定由位置決定，放在 `private/` 下。

供應給對話時一律經過 `memory.ReadMemory`，見 [memory-reading.md](memory-reading.md)。

程式以 `memory.ParseDocument` 讀取、`memory.SaveEntry` 寫入條目。後者比對所見版本，不符時回傳 `ErrVersionChanged` 且不變更檔案。條目含[一律拒絕](memory-write.md#憑證規則)等級的憑證時回傳 `*memory.SecretError`，同樣不變更檔案。這項檢查在條目轉成文字時執行，任何寫入功能都會經過，不需另外呼叫。待確認等級不在此處理，由各命令詢問使用者。保存後讀不到或判定會改變的位置、無法判定的種類、等級或狀態，以及編碼錯誤的檔案同樣拒絕，見[判定](memory-reading.md#判定)。寫入在 Runtime Root 的 `library.lock` 跨程序鎖內進行。`private/` 本身及其下的路徑不可是連結，否則拒絕寫入。

## 專案識別與概覽

專案識別為 `p-` 加 16 位隨機十六進位字元，與資料夾名稱、路徑無關。各模組以 `memory.IdentifyProject` 由目錄取得，它只辨識歸屬，不判斷授權。

| 位置 | 內容 |
|---|---|
| `project-overviews/<專案識別>.md` | 一筆 `overview` 條目，正文只有簡介、狀態與進度各一行。使用者可移到 `private/project-overviews/` 改為本機限定，後續更新與每日摘要都留在 `private/`。讀取看得到的概覽若不是這兩處的條目（例如副檔名為 `.MD`、移到其他目錄或刪除註解），`project-update` 會停止並請使用者修正，不另建一份 |
| `daily/<日期>.md` | 進度有變化時才寫入，同日同專案的進度合為一筆 `daily` 條目，以 `progress_sum` 標示。使用者自己的摘要是另外的條目，不寫入進度。同一天任一筆有效摘要已有完全相同的一行時不重複。使用者改動進度那一筆後，之後的進度另成一筆 |
| `config.json` 的 `project_locations` | 本機路徑、Git 目錄與專案識別的對照，不進記憶庫 |

| 來源 | 意義 |
|---|---|
| `project:<專案識別>/<相對路徑>` | 該專案內的文件。相對路徑以專案根目錄為準，一律用 `/` |
| `git-root:<提交>` | 根提交，供跨路徑與設備辨識 |
| `git-remote:<雜湊>` | 去除憑證後的遠端位址雜湊，不含可讀網址 |

- 依序比對本機對照與 Git 紀錄。同一儲存庫的工作樹屬於同一專案。
- 遠端不同、只有名稱相同，或原路徑已換成其他 Git 專案時，歸屬不明，由使用者決定。
- 只有根提交相同且雙方都沒有遠端時，無法與同範本的另一個專案區分。本機登記的原位置已不存在才視為搬移並自動接回，其他情況由使用者在每台電腦確認一次。
- 專案閒置不改變狀態，也不刪除任何資料。

## 平台指引區段

平台接入以 `<!-- munin:begin -->` 與 `<!-- munin:end -->` 包住自己在全域指引中的區段，只更新區段內的內容。初始化在 Codex 的 `AGENTS.md` 與 Claude Code 的 `CLAUDE.md` 尋找起始標記，據此列出已接入的帳號。設定目錄另須由平台安裝命令以 `memory.ConnectAccount` 登記，只有標記不算接入，因此共用或複製指引檔不會傳遞授權。同一識別不能由兩個接入中的目錄使用。
