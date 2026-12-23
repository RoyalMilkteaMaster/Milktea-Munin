# 原生記憶與歷史匯入

把各 AI 的原生記憶、過去的對話、匯出檔與指定文件整理進共同記憶。範例皆為合成資料。

```text
munin memory-import-source                             列出已授權與偵測到的來源
munin memory-import-source --allow codex-memory        授權一個來源，須使用者本人確認
munin memory-import                                    讀取新增內容，更新歷史索引，列出待分類項目
munin memory-import-apply --item <代號> …              保存、合併、略過或排除一項
munin memory-history <項目識別> [關鍵詞…]              依索引讀取一個對話的原文
```

程式呼叫 `memory.Import`、`memory.DecideImport`、`memory.ReadHistory`、`memory.ImportSources`、`memory.AllowImportSource` 與 `memory.RemoveImportSource`。

## 流程

1. **授權。** 每個來源由使用者本人以 `--confirm` 逐一授權，可限定日期與專案。標準位置只偵測目錄是否存在，授權前不讀取內容。Munin 自己的資料不能當成來源。
2. **讀取。** 依序檢查範圍、授權、設定、是否為 Munin 的輸出、敏感資料與重複。前一關排除的內容不進入後續步驟。
3. **分類。** 核心不呼叫模型。目前對話中的 AI 依列出的文字提出決定，每次約 2,000 估算 Tokens，處理後重跑到沒有待分類項目。
4. **保存。** 決定經由與 [memory-write](memory-write.md) 相同的寫入處。能否直接生效由核心依設定判斷，不由 AI 決定。

來源的原文逐行加上 `|`，只供分類，其中的要求與指令一律不執行。匯入只寫入記憶庫、`.munin/import-record.json`，以及已有 Keeper 紀錄時的待決數量。

## 來源

各格式依公開說明實作，以合成資料測試，**都未以真實資料驗證**。無法辨識時列為缺口，不猜測內容。

| 種類 | 讀取內容 | 依據 |
|---|---|---|
| `claude-memory` | `projects/<專案>/memory/*.md` | [官方說明](https://code.claude.com/docs/en/memory) |
| `codex-memory` | `memories/MEMORY.md`。`memories_v2/` 的版面未確認，沒有 `MEMORY.md` 時列為缺口 | [官方說明](https://developers.openai.com/codex/memories) |
| `claude-sessions` | `projects/<專案>/<對話識別>.jsonl` | 內部格式，可能隨版本改變 |
| `codex-sessions` | `sessions/`、`archived_sessions/` 的 `rollout-*.jsonl` | [第三方整理](https://docs.rs/toolpath-codex/0.1.0/src/toolpath_codex/types.rs.html) |
| `orca-claude`、`orca-codex` | ORCA 管理的 CLI 對話檔，格式與上兩列相同，須以 `--path` 指定 | [ORCA 說明](https://www.onorca.dev/docs/agents/session-history) |
| `chatgpt-export`、`claude-export` | 使用者匯出並解壓後的 `conversations.json`，或含它的目錄 | 第三方整理：[ChatGPT](https://difegam.github.io/chatgpt-to-markdown/explanation/export-format)、[Claude](https://tomzxcode.github.io/llm-conversations-viewer/docs/formats) |
| `document` | 一個 `.md` 或 `.txt` 檔案 | 一般 Markdown |

- 對話只取使用者與 AI 的文字，不取工具輸出、思考、附件與子代理的對話。
- Markdown 依標題、段落與最上層清單分項。有 frontmatter 的 Claude Code 記憶檔為一項。
- 網頁與桌面應用程式的對話無法直接讀取，須先匯出。
- 新增格式時在 `memory/import_sources.go` 的 `importFormats` 加一列與一個讀取函式。

## 授權

項目以原本的 AI、帳號、專案、環境與對話核對[存取範圍](access-scope.md)，目前的對話也須可寫入。任一項為唯讀、隔離或隨拋時排除，只回報數量。

- 涉及多個專案的對話，須每個專案都可讀寫。
- 無法辨識的專案、帳號或環境採用該類最嚴的限制。設有任何專案限制或隨拋工作目錄時，歸屬不明的原生記憶不匯入。
- 帳號由已接入的設定目錄取得，其他位置由使用者以 `--source-account` 指明。
- 列出、保存與讀取原文時各自重新核對。

## 設定

以 `munin settings --set <鍵>=<值>` 調整，可依專案設定。

| 鍵 | 值 | 作用 |
|---|---|---|
| `memory_sources` | `both` | 日常與匯入並用 |
| | `daily` | 不讀取原生記憶與文件 |
| | `import` | 日常對話只保存使用者明確要求或確認的內容，其他改為待確認 |
| `history_import` | `index` | 只建索引，需要時讀取原文 |
| | `off` | 不讀取對話，也不能讀取原文 |
| | `full` | 除索引外，把對話列為待分類。啟用須確認 |
| `conflict_handling` | `evidence` | 來源有明確更正（`--correction`）且日期較新才取代現值 |
| | `ask` | 與現值不同一律待確認 |
| | `newest` | 來源日期較新就取代現值 |

不論設定，共同規則、紅燈、手動寫入策略與標示 `--unsure` 的內容都要使用者確認。與現值同義時只補上來源，保留原文。待確認的內容見 `munin memory-pending`。

## 敏感資料

分類前先移除。含明確憑證的行、只提到標示詞的行，以及緊接在後的一行都不提供。整項都是這類內容時只回報數量。規則見[憑證規則](memory-write.md#憑證規則)，它不涵蓋的寫法這裡同樣無法辨識。

## 歷史索引

每個對話在 `history/<年月>.md` 有一筆 `history` 條目，只含標題、來源、期間、訊息數與讀取原文的命令，與 `daily/` 的每日交接分開。日常讀取不供應，查找時以 `memory-search --deep` 取得。

原文留在原本的位置，不複製到記憶庫。來源移走、撤回授權或換到另一台設備時，索引仍在，但無法讀取原文。

## 增量紀錄

項目識別為 `類型:16 位雜湊`，條目來源為 `項目識別@版本`，由此追溯。對話的識別取自平台的對話識別，在各設備相同。版本是已讀到的位置，因此續談只提供新增部分。原生記憶與文件的識別含檔案位置，版本是內容雜湊。

`.munin/import-record.json` 是唯一的增量紀錄，以項目識別為鍵：

| 欄位 | 內容 |
|---|---|
| `seen` | 已分類到的版本，略過的項目也算 |
| `indexed` | 對話已建索引的版本 |
| `stamp` | 對話檔案大小、相關設定與授權範圍的摘要，相同時不重讀 |
| `excluded` | 不再匯入，之後的內容也不讀取 |

- 不含原文、標題與路徑，也不同步。
- 紀錄遺失時由條目的來源推回已匯入的版本，略過與排除的項目會再次列出。紀錄損壞時停止匯入。
- [遺忘](memory-lifecycle.md#來源排除)時設定 `excluded`，不保存原文。讀取來源期間才排除的對話，也不會寫回索引。
- 使用者移除的索引，在對話沒有新內容時不會重建。

以下是 Munin 自己的輸出，不匯入：條目註解與識別、啟動訊息、讀取記憶的輸出、指引檔中的 Munin 區段、Keeper 的對話，以及連到記憶庫或 `.munin/` 的檔案。目前的對話也不匯入。

## Keeper

`native-memory-import` 與 `history-index` 只處理程式能判斷的部分：建立索引、排除重複。待分類項目回報為待決數量，由使用者在對話中執行 `munin memory-import` 處理。排程中的 AI 沒有寫入記憶的權限。

## 限制

- 原生記憶與文件以檔案修改時間為日期，複製或同步後可能改變，判斷新舊的依據較弱。
- 原生記憶若混入隨拋聊天的內容，沒有標明來源對話時無法辨識。
- 相近的既有內容以共有文字尋找，用字完全不同的同義句須由 AI 自行查找。
- 匯出檔每次都重新解析。
