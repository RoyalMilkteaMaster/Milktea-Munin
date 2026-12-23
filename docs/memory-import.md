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
2. **讀取。** 先對原文去敏，再分項與套用日期，接著檢查授權、設定、是否為 Munin 的輸出與重複。前一關排除的內容不進入後續步驟。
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
- 只讀取授權位置以內的檔案。來源內的連結不跟隨，列為未取得。
- 新增格式時在 `memory/import_sources.go` 的 `importFormats` 加一列與一個讀取函式。

## 授權

項目以原本的 AI、帳號、專案、環境與對話核對[存取範圍](access-scope.md)，目前的對話也須可寫入。任一項為唯讀、隔離或隨拋時排除，只回報數量。

- 涉及多個專案的對話，須每個專案都可讀寫。
- 無法辨識的專案、帳號或環境採用該類最嚴的限制。設有任何專案限制或隨拋工作目錄時，歸屬不明的原生記憶不匯入。
- 帳號由已接入的設定目錄取得，其他位置由使用者以 `--source-account` 指明。
- 列出、保存與讀取原文時各自重新核對。處理期間若來源授權、存取限制或偏好改變，就停止，不寫入也不提供內容。
- 授權的日期逐則套用於對話。命令的 `--since`、`--until` 也逐則選擇要分類的訊息，索引則一律描述授權範圍內的整個對話。
- 來源位置與帳號含明確憑證時不能授權。

## 設定

以 `munin settings --set <鍵>=<值>` 調整，可依專案設定。對話涉及多個專案時採用最嚴的設定，專案不明時視為可能屬於任何一個。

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

是不是憑證，依共用的[憑證規則](memory-write.md#憑證規則)判斷，它不涵蓋的寫法這裡同樣無法辨識。來源沒有經過使用者確認，因此「待確認」等級也不提供，並擴大到值可能出現的位置：

| 標示詞的位置 | 不提供的範圍 |
|---|---|
| 一般文字、清單項目、表格 | 從該行到這一段結束，以及下一段。清單以一個項目為一段 |
| 清單之前的說明 | 另含整份清單 |
| 標題 | 該標題之下的全部內容，含子標題 |
| 檔名，或 frontmatter 的 `name`、`title`、`description` | 整份檔案 |
| 對話訊息的最後一段 | 另含下一則訊息的第一段，不論它是否在日期範圍內 |

- 出現私鑰等 PEM 的起始標記後，同一份檔案或同一個對話之後的內容都不提供。標記在工具輸出中也算。
- 去敏在分項、套用日期、去重、建立索引與計算版本之前完成，因此識別、版本、標題與查詢都不會用到被遮蔽的文字。
- 一般內容可能因此一併遮蔽，例如緊接在「Token 用量」之後的一項。需要時由使用者自行以 `memory-write` 保存。

## 歷史索引

每個對話在 `history/<年月>.md` 有一筆 `history` 條目，只含標題、來源、期間、訊息數與讀取原文的命令，與 `daily/` 的每日交接分開。日常讀取不供應，查找時以 `memory-search --deep` 取得。

原文留在原本的位置，不複製到記憶庫。來源移走、撤回授權或換到另一台設備時，索引仍在，但無法讀取原文。

## 增量紀錄

項目識別為 `類型:16 位雜湊`，條目來源為 `項目識別@版本`，由此追溯。對話的識別取自平台的對話識別，在各設備相同。版本是提供過的位置範圍，例如 `1-607`，因此續談只提供新增部分，因日期而沒有提供的部分在放寬後仍會列出。原生記憶與文件的識別含檔案位置，版本是去敏後內容的雜湊。

`.munin/import-record.json` 是唯一的增量紀錄，以項目識別為鍵：

| 欄位 | 內容 |
|---|---|
| `seen` | 已分類的版本，略過的項目也算。對話是位置範圍，例如 `1-607,900-1200` |
| `indexed` | 對話已建索引的版本 |
| `stamp` | 對話檔案大小、相關設定與授權範圍的摘要，相同時不重讀 |
| `excluded` | 不再匯入，之後的內容不讀取，`memory-history` 也不提供 |

- 不含原文、標題與路徑，也不同步。
- 紀錄遺失時由條目的來源推回已匯入的版本，略過與排除的項目會再次列出。紀錄損壞或不是物件時停止匯入。
- 遺忘功能在記憶庫鎖內以 `updateImportRecord` 設定 `excluded`，不需保存原文。
- 使用者移除的索引，在對話沒有新內容時不會重建。
- 超過 2,000 字的訊息分段提供，每一段各有位置，處理或續讀都不會略過後段。
- 內容相同，且所在標題與既有條目的標題也相同時，才視為重複。情境不同或不明時列為待分類，由 AI 決定合併或分開。

以下是 Munin 自己的輸出，不匯入：條目註解與識別、啟動訊息、讀取記憶的輸出、指引檔中的 Munin 區段、Keeper 的對話，以及連到記憶庫或 `.munin/` 的檔案。目前的對話也不匯入。

## Keeper

`native-memory-import` 與 `history-index` 只處理程式能判斷的部分：建立索引、排除重複。待分類項目回報為待決數量，由使用者在對話中執行 `munin memory-import` 處理。排程中的 AI 沒有寫入記憶的權限。

## 限制

- 原生記憶與文件以檔案修改時間為日期，複製或同步後可能改變，判斷新舊的依據較弱。
- 原生記憶若混入隨拋聊天的內容，沒有標明來源對話時無法辨識。
- 相近的既有內容以共有文字尋找，用字完全不同的同義句須由 AI 自行查找。
- 匯出檔每次都重新解析。第一次匯入大量歷史時，去敏約每秒處理 1 MB 文字。
