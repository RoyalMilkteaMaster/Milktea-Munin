# 私人記憶庫格式

本文定義各模組共用的檔案與條目格式。範例皆為合成資料。

## 位置

| 項目 | 規則 |
|---|---|
| Runtime Root | 預設為家目錄下的 `.munin/`，可用環境變數 `MUNIN_RUNTIME_ROOT` 指定 |
| Data Root | 記在 `.munin/config.json` 的 `data_root`。首次使用預設為家目錄下的 `agents-memory/`，程式以 `memory.ConnectedDataRoot` 取得 |
| `config.json` | 各模組共用的 JSON 物件，各用自己的鍵，改寫時保留不認得的鍵。`memory_enabled` 表示已啟用 Memory |

初始化只建立 `MEMORY.md`、`USER.md`、`PREFERENCES.md`、`RULES.md` 與排除 `/private/` 的 `.gitignore`。其他分類在有內容時才建立。檔案為 UTF-8，須容許使用者手動編輯及 CRLF 換行。

`settings.json` 位於 Data Root，保存可跨設備沿用的一般偏好，不含記憶內容，首次設定時才建立。授權設定與偏好順序見 [access-scope.md](access-scope.md)。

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
| `sources` | 來源陣列，格式為 `類型:識別`，例如 `user:日期` |
| `status` | `active`、`pending`（待確認）、`archived` |
| `level`、`reason`、`time`、`exceptions` | 教訓專用。`level` 為 `red`、`orange` 或 `yellow` |

- **版本不寫進檔案。** 讀取時對整筆條目（標題、註解與正文，換行統一為 LF，去除結尾空白）計算 SHA-256。寫入前重算並與所見版本比對，手動修改也會被發現。
- JSON 由 Go `encoding/json` 產生，會跳脫 `>`，內容不會提早結束註解。讀取時忽略不認得的欄位，改寫時保留。
- 沒有註解的二級標題與其他文字是使用者手寫內容。讀取時可用，沒有穩定識別，任何模組都不得覆寫或刪除。
- 本機限定由位置決定，放在 `private/` 下。

## 平台指引區段

平台接入以 `<!-- munin:begin -->` 與 `<!-- munin:end -->` 包住自己在全域指引中的區段，只更新區段內的內容。初始化在 Codex 的 `AGENTS.md` 與 Claude Code 的 `CLAUDE.md` 尋找起始標記，據此列出已接入的帳號。
