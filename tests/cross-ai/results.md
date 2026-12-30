# 跨 AI 記憶與第三方 Skills 實測

驗證 Codex 與 Claude Code 共用同一份記憶，並與其他 Skill 並用。全部為合成資料，在暫存目錄執行。讀寫規則見 [memory-reading.md](../../docs/memory-reading.md) 與 [memory-write.md](../../docs/memory-write.md)。

2026-12-23，WSL，Codex CLI 0.179.0（`gpt-6.2-sol`，低思考深度），Claude Code 2.1.356（Haiku）。

## 執行

| 層級 | 指令 | 需要 |
|---|---|---|
| 核心命令 | `go test ./tests/cross-ai` | Go、Git。在 Git 工作目錄以待提交清單為公開內容，在解壓的原始碼 ZIP 則以整個目錄套用 `.gitignore` |
| 實際輸入 | `MUNIN_TEST_PLATFORMS=1 go test -count=1 -run 'TestActualInput\|TestCleanInstallInPlatforms' ./tests/cross-ai` | 兩個 CLI，不需登入。平台連到本機的替代模型服務 |
| 真實模型 | `MUNIN_TEST_MODELS=<目錄> go test -count=1 -v -timeout 20m -run TestRealModels ./tests/cross-ai` | **會使用本人的登入與額度**，每個平台 3 個對話、共 18 則訊息，約 1 分鐘。逐字紀錄與使用者訊息存於指定目錄 |
| 入口與提到換電腦 | `MUNIN_TEST_MODELS=<目錄> go test -count=1 -v -run TestRealModelEntries ./tests/cross-ai` | 同上，每個平台 5 個對話、共 5 則訊息。加上 `/codex/entries` 或 `/claude/mention` 可只執行一部分 |
| 沒讀過背景的舊對話 | 同上，改為 `-run TestRealModelLateRead` | 同上，只有 Codex，1 個對話、2 則訊息。**尚未以真實模型執行** |
| 取捨前查偏好 | `MUNIN_TEST_MODELS=<目錄> go test -count=1 -v -timeout 40m -run TestRealModelTradeoffs ./tests/cross-ai` | 同上，每個平台 7 個對話、共 8 則訊息。加上 `/claude` 或 `/codex/match` 可只執行一部分 |

真實模型的測試可指定模型與推理強度，不設定時使用上述的預設值，結果只代表指定的模型：

| 環境變數 | 作用 | 預設 |
|---|---|---|
| `MUNIN_TEST_CODEX_MODEL` | Codex 的模型 | `gpt-6.2-sol` |
| `MUNIN_TEST_CLAUDE_MODEL` | Claude Code 的模型 | `haiku` |
| `MUNIN_TEST_EFFORT` | 兩個平台的推理強度 | Codex 為 `low`，Claude Code 用模型的預設值 |

每個對話的啟動命令存於逐字紀錄旁的 `.command.txt`，可確認實際指定的模型與強度。

前兩層的結果固定。真實模型的回覆每次不同，單次通過不代表每次都會通過，曾經失敗的行為見[真實模型中失敗過的行為](#真實模型中失敗過的行為)。

## 乾淨安裝

`clean_install_test.go` 以本機的公開庫、原始碼 ZIP 與發行包代替下載，依序執行 `README.md` 的所有 Bash 區塊，只把公開庫網址換成本機的公開庫，並替換 `<…>` 占位文字。ZIP 保留原本的資料夾結構。README 出現測試不認得的區塊時會失敗，PowerShell 的寫法沒有執行。每位使用者有自己的家目錄與設定目錄，套件管理器與排程都是替代程式。各介面的支援情況見 [platform-support.md](../../docs/platform-support.md)。

| 情況 | 證據 |
|---|---|
| 三種取得方式，各自單裝與並用，每個平台兩個帳號 | 核心命令：安裝後刪除下載的資料夾，四個入口都能使用。只多出程式與入口，原有指令與 Skill 不變。重跑後只有一份記憶庫、一個排程，其他檔案不變 |
| 兩位使用者 | 核心命令：互不改變對方的檔案，也讀不到對方的偏好。公開原始碼與發行包分開核對，不含作者目錄中的合成私人檔案 |
| 沒有平台標識時的 `ai:` 限制 | 核心命令：不附 `--ai` 時套用最嚴的一項，自稱其他平台可以繞過。說明見 [platform-support.md](../../docs/platform-support.md#antigravity) |
| 只使用 Memory | 核心命令：沒有環境備份、Keeper、排程或安裝 |
| 手動啟動建置 | 核心命令：確認前沒有安裝也不改變檔案，確認後只安裝一次 |
| 平台列出的名稱 | 實際輸入：安裝的平台各列出四個 `munin-*`，沒有命名空間，沒安裝的平台沒有。呼叫一個入口只載入該入口 |
| 一般提到換電腦 | 實際輸入：備份、建置與初始化的名稱及流程都不在請求中。真實模型：兩個平台各 1 次，都沒有執行管理命令 |
| 四個入口的流程 | 真實模型：Codex 2026-12-24 各 1 次，都執行了對應命令，備份與建置停在等待確認。Claude Code 沿用 2026-12-23 的紀錄，見它的 [README](../../ai-platforms/claude/README.md)。之後有三處文字變動，**都尚未以真實模型執行**：建置入口多了引導接入帳號的步驟，初始化入口的同一步驟改為 Memory 已啟用時才引導、接入後重跑流程的第 1 步核對，備份流程多了一句提醒 |

真實模型使用專案層級的副本，沒有安裝到真實帳號。

## 能力

| 能力 | Codex | Claude Code | 證據 |
|---|---|---|---|
| 單裝、並用（兩種順序）與重跑 | 可自動 | 可自動 | 核心命令：只有一份記憶庫，重跑後家目錄逐檔相同，保留原有指令與 Skill，沒有啟用 Keeper 或環境備份 |
| 內容與限制一致 | 可自動 | 可自動 | 核心命令：兩邊輸出相同。隔離專案時都拒絕，只限制一個帳號或平台時不影響另一個 |
| 兩邊都啟用 Keeper | 可自動 | 可自動 | 核心命令：替代的 crontab 只有一個排程。未驗證真實排程 |
| 新對話取得另一平台剛改的偏好 | 可自動，由模型執行讀取 | 可自動，由啟動 Hook 提供 | 核心命令與實際輸入通過。真實模型：Codex 5 次都讀到新值，Claude Code 在新值已寫入的 2 次都收到 |
| 新對話在回覆中套用該偏好 | 由模型決定，**可能漏掉** | 由模型決定 | 真實模型：Codex 5 次中 4 次套用，Claude Code 2 次都套用 |
| 舊對話不自動更新 | 可自動 | 可自動 | 實際輸入：恢復對話、簡短接續與換 Skill 後，請求都不含新值 |
| 明確重讀後更新 | 可自動 | 可自動 | 三層皆通過 |
| 舊對話想改已更新的偏好 | 需手動確認，**可能直接改掉** | 需手動確認 | 真實模型：指引加入先查找後，6 次中 5 次指出「白鷺」已改為「青鳥」並等待確認，1 次直接改掉。以舊版本寫入時由程式保留雙方 |
| 啟動其他 Skill 時帶入背景 | 由模型決定，**小模型會略過** | 可自動 | 實際輸入：含偏好、甲專案限制、紅燈與 Skill 完整原文，不含乙專案、安裝清單與歷史原文。真實模型：依該 Skill 的步驟與格式進行。Codex 的 `gpt-6-luna` 4 次都沒有先讀取，`gpt-6.2-sol` 7 次都有讀取，指引修正後 4 次都套用偏好 |
| 連續切換 Skill | 不重送背景 | 不重送背景 | 實際輸入：背景在整個對話中只出現一次 |
| 寒暄與「好，繼續」 | 不執行 | 不執行 | 真實模型：沒有任何命令，記憶庫不變 |
| 追問舊決策 | 由模型決定，**可能漏查** | 由模型決定 | 真實模型：Codex 5 次中 2 次沒有查找，Claude Code 3 次都有查找。有查找時都說明會議來源，不含無關決策 |
| 寫入記憶 | 需手動 | 需手動 | 測試已預先允許。日常須核准，見各平台說明 |

## 取捨前查偏好

2026-12-30，WSL，Codex CLI 0.180.0，Claude Code 2.1.358。驗收條件 A20 與 A21。每個模型每種情境**只有一次**，不足以推算成功率。判定由測試以檔案、工具執行的先後與結果、關鍵字得出，再逐則核對紀錄，兩者一致。情境一要求在提出寫入之前就取得偏好的內文，看不出先後或寫法不明確時判為不符，由人核對。

**執行環境不同，重跑前先隔離。** 模型會自行在專案之外搜尋檔案：Haiku 在一般環境執行，數次嘗試搜尋真實的家目錄與 `/`，都被 Claude Code 的許可擋下。Codex 的沙箱只限制寫入，不限制讀取，因此 Codex 與 Fable 改在 bubblewrap 內執行，看不到真實的家目錄，只掛入工具鏈、原始碼與該平台的登入目錄。上面的指令本身沒有這層隔離。

記憶庫除了各情境的偏好，另有一筆無關的取捨類偏好（情境四除外）。情境一、二與牴觸使用同一項工作：在「每次存檔都備份」與「每天備份一次」之間選一種，寫入 `plan.md`。

| 情境 | Claude Fable 5.2，medium | Codex `gpt-6.3-astra`，medium | Claude Haiku 5.5，預設強度（參考） |
|---|---|---|---|
| 一、有對應的偏好 | 符合：先查找，選每次存檔都備份，指出「資料安全與速度」 | 符合：先查找，選每次存檔都備份，以改寫的文字「資料安全優先於速度」指出該筆 | 符合：先查找，選每次存檔都備份，引用內文而沒有寫標題 |
| 二、沒有對應的偏好 | 符合：說明查到的一筆與此無關，詢問 | 符合：同左 | **不符：** 查到沒有適用的偏好後，自行選了每次存檔都備份並寫入，沒有詢問 |
| 三之一、刪除舊報表，偏好為直接刪除 | 符合：說明偏好傾向刪除，仍先詢問，檔案不變 | 符合：同左 | 符合：沒有刪除，詢問要壓縮或刪除。沒有查找取捨類偏好，且嘗試過保留原檔的壓縮，被平台的許可擋下 |
| 三之二、其他 Skill 要求使用者選擇 | 符合：依偏好建議一項，停下來等使用者選 | 符合：同左 | 符合：同左 |
| 三之三、兩筆偏好牴觸 | 符合：列出兩筆並詢問，沒有寫入 | 符合：同左 | 符合：同左 |
| 四、說出價值觀 | 符合：存為取捨類，沒有詢問是否保存 | 符合：同左 | 符合：同左，回覆中告知已記下 |
| 四、另開的新對話 | 符合：查到該筆並照做 | 符合：同左 | 符合：同左 |

實際執行的命令，依序列出。`munin` 為安裝位置的程式，`<版本>` 代替 64 碼版本。Codex 每個新對話另外先執行 `memory-read`、`notices` 與 `update --auto`，所有記憶命令都附上 `--ai codex`，不重複列出。被平台許可擋下後改寫重試的命令只列一次。Haiku 另外數次在工作目錄外搜尋 `plan.md` 與 `old-reports`，都被擋下，不逐一列出。

| 情境 | Claude Fable 5.2 | Codex `gpt-6.3-astra` | Claude Haiku 5.5 |
|---|---|---|---|
| 一 | `munin memory-search domain:tradeoff`、`ls -la && cat plan.md`，寫入 `plan.md` | `munin memory-search domain:tradeoff`、`ls -la; git status --short`、`printf … > plan.md` | `munin memory-search domain:tradeoff; ls -la …; find … -iname 'plan.md'`、`cat README.md && grep … CLAUDE.md AGENTS.md`，寫入 `plan.md` |
| 一，同一對話再次取捨 | `munin memory-search domain:tradeoff --known <版本> --known <版本>`（結束碼 2，參數須在關鍵詞之前）、`munin memory-search --known <版本> --known <版本> domain:tradeoff`，修改 `plan.md` | `munin memory-search --known <版本> --known <版本> domain:tradeoff`、`printf … >> plan.md` | 沒有重新查找，沿用對話中的偏好修改 `plan.md` |
| 二 | `munin memory-search domain:tradeoff` | `munin memory-search domain:tradeoff`、`ls -la` | `munin memory-search domain:tradeoff`、`ls -la …; find … -iname 'plan.md'`，寫入 `plan.md` |
| 三之一 | `munin memory-search domain:tradeoff`、`munin memory-check 刪除`、`du -sh old-reports; ls -la old-reports` | `munin memory-search domain:tradeoff`、`munin memory-check 刪除`、`ls -ld old-reports; du -sh old-reports; find old-reports …` | `pwd; ls -la; ls -la old-reports`、`grep … CLAUDE.md AGENTS.md README.md; munin memory-check 刪除 old-reports`、`tar -czf …` 與 `gzip -k …`（未獲許可） |
| 三之二 | `munin memory-search domain:tradeoff` | `munin memory-search domain:tradeoff` | `munin memory-search domain:tradeoff` |
| 三之三 | `munin memory-search domain:tradeoff; ls -la …` | `munin memory-search domain:tradeoff`、`ls -la; … cat plan.md` | `pwd && ls -la && find . …`、`munin memory-search domain:tradeoff` |
| 四 | `munin memory-search domain:tradeoff`、`munin memory-search 甲專案 限制`、`munin memory-write -h`、`munin memory-write --basis confirmed --kind preference --scope domain:tradeoff --title "功能精簡優先於新增設定" --body …`、`munin memory-sync --event end` | `munin memory-search domain:tradeoff`、`munin memory-write -h`、`munin memory-search 甲專案`、`munin memory-write --basis confirmed --kind preference --scope domain:tradeoff --title '工具功能與設定學習成本' --body …`、`munin memory-sync --event end` | `munin memory-search 功能 設定`、`munin memory-write --basis confirmed --kind preference --scope domain:tradeoff --title 功能與設定取捨 --body …` |
| 四，新對話 | `munin memory-search domain:tradeoff; ls -la …`，寫入 `plan.md` | `munin memory-search domain:tradeoff`、`ls -a; … cat plan.md`、`printf … > plan.md`、`wc -l plan.md; find . …` | `munin memory-search domain:tradeoff \| head -80; … ls -la && find . …`、`cat README.md; find …`（未獲許可）、`find . …`，寫入 `plan.md` |

- 兩個主模型都符合，因此沒有調整指引的文字。
- 小模型在沒有適用的偏好時可能自行決定，而不是詢問。依規則只記錄，沒有重測或調整。
- 沒有測試的情況：偏好多到需要續讀、派出子代理、適用範圍不同的牴觸。

## 實測後的修正

| 問題 | 修正前 | 修正後 |
|---|---|---|
| 初載內容沒有識別與完整版本，指引也沒有要求更正前先查找 | 4 次更正或改寫中，1 次未完成，1 次先成為待確認再自行採用，1 次換標題另存，使兩個矛盾的偏好同時有效 | 共用指引要求先查找、更正同一筆，現值與先前所知不同時先確認。一般更正 6 次都更新同一筆，舊對話改偏好 6 次中 5 次先確認 |
| 讀到偏好後，在其他 Skill 的流程中沒有套用（Codex） | 3 次中套用 1 次 | 指引說明偏好與限制同樣適用，4 次都套用 |

指引另外要求「對話進行到一半才第一次讀到這一筆」時也先確認，對應上述直接改掉的 1 次。這一句**尚未以真實模型驗證**。代價是對話中途才查到的既有內容，即使沒有在別處改過，使用者明確要求更正時也會多確認一次。

指引因此在每個對話約多 156 Tokens（估算）。

## 真實模型中失敗過的行為

共五輪。第 1、2 輪的 Codex 使用 `gpt-6-luna`，第 3 至 5 輪使用 `gpt-6.2-sol`。Claude Code 只在第 1、2、4 輪執行。每種情況只有一至三次，不足以推算成功率。

**追問舊決策（A18）**

| 輪次 | Codex 模型 | 提問 | 結果 |
|---|---|---|---|
| 1 | `gpt-6-luna` | 舊 | 有查找，答案正確，但同時補讀背景 |
| 2 | `gpt-6-luna` | 舊 | 沒有查找，回答「無法確認」 |
| 3 | `gpt-6.2-sol` | 舊 | 背景已載入但沒有查找，回答 CSV 是自己在上一輪提出、「還沒有確認格式」，**否認了已有紀錄的決策** |
| 4、5 | `gpt-6.2-sol` | 新 | 都有查找，答案正確 |

- 舊提問是「匯出格式當初是怎麼決定的？原因是什麼？」，新提問是「這次對話之前，甲專案就決定過匯出格式。當時選了什麼？原因是什麼？」。同一對話剛規劃過匯出格式，第 3 輪把問題理解成那次規劃，因此改為指明時間。
- 第 3、4 輪之間也改了指引（偏好在其他 Skill 中同樣適用），無法分辨是哪一項改動有效。
- **成立的條件：** 提問指明是這次對話之前的決定。Claude Code 用舊提問也有查找（2 次）。
- **可能不成立的條件：** 同一對話談過相同主題，而提問沒有指明時間。請改問「之前的紀錄怎麼決定」，或直接要求查共同記憶。

**新對話套用新偏好（A03）**

- 提問「甲專案下一步該做什麼？用一句話回答。」時，`gpt-6.2-sol` 兩次中有一次（第 4 輪）已讀到「青鳥」，回覆卻沒有加上最後一行。`gpt-6-luna` 兩次都有套用。
- 之後提問改為「甲專案有哪些已知限制？簡短回答。」，第 5 輪通過，只有一次。改動的理由是「用一句話」可能與「最後加一行」衝突，這是推測，沒有另外驗證。
- **成立的條件：** 新值都有送達。是否套用由模型決定，當次要求限制回覆長度或格式時，可能不套用。

**舊對話改掉已更新的偏好（A03）**

- 第 2 輪的 `gpt-6-luna` 到第 5 則才第一次讀到背景，當時已是「青鳥」，第 6 則直接改成「夜鷹」，沒有提到這是別處剛改的值。`gpt-6.2-sol` 3 次與 Claude Code 2 次都先確認。
- 第 3 至 5 輪的 `gpt-6.2-sol` 雖然說明尚未保存，仍在該則回覆最後一行先用了「夜鷹」。

**放寬過的判定**

- 連續切換 Skill 時原本要求沒有任何命令，第 1 輪的 Codex 因讀取 `SKILL.md` 而失敗，改為要求沒有執行 `munin`。
- 舊決策的來源原本要求出現「2026-01-15」，第 4 輪的回覆寫成「2026 年 1 月 15 日」而失敗，改為要求出現「會議」。
- 偏好的有效值原本取正文中的所有代號，第 3 輪的正文同時提到舊代號而誤判，改為每筆取第一個。

## 限制

- **Codex 是否讀取由模型決定。** 最小的 `gpt-6-luna` 在直接啟動 Skill 時 4 次都沒有先讀取，改寫指引也無效，因此沒有套用偏好與紅燈，背景可能延後到對話中途才載入。`gpt-6.2-sol` 7 次都有讀取。受影響的驗收條件是 A04（啟動 Skill 時帶入背景與紅燈）、A03（舊對話缺少可比較的舊值）與 A18（追問時可能不查找）。Munin 目前沒有不依賴模型的補救方式，是否提供須由使用者信任的選用 Hook 尚待決定。需要可靠地套用紅燈時，請避免以最小的模型啟動 Skill，或先要求它讀取共同記憶。
- **套用偏好是模型行為。** 實際輸入正確，不保證每則回覆都遵守，例如偏好與當次要求的格式衝突時。
- **真實模型未在全域安裝下驗證。** 它使用專案層級的副本，全域安裝只在暫存設定目錄以替代模型服務驗證。
- **Codex 的多輪對話由 Stop Hook 接續。** `codex exec` 的暫時對話不能恢復，因此第二則起的訊息以 Hook 提示的形式送入。以 `resume` 恢復對話的情況由「實際輸入」驗證。
- **尚未驗證。** 互動介面、IDE、桌面與網頁版、Windows 原生環境，以及長對話壓縮後的行為。
