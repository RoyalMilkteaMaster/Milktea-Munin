---
name: munin-settings
description: 查看或調整 Munin 的有效設定、Keeper 維護、通知、版本與健康狀態。在使用者明確呼叫 munin-settings，或以自然語言要求查看或修改 Munin 設定時使用。
---

# 設定中心

只改使用者要求的設定，不順帶啟用 Memory、Keeper 或環境備份，不安裝工具。

1. 執行 `munin settings`，加上平台可提供的 `--ai`、`--account`、`--project`、`--environment`、`--conversation`。專案識別由 `munin project-show` 取得，不屬於任何專案時為 `none`。
2. 使用者只想查看時，依類別摘要有效值與來源，再分別說明本機保存、遠端同步、維護工作與版本更新，最後列出待處理事項。標示「功能尚未提供」的項目，說明目前只保存選擇、不會生效。
3. 使用者要調整時，把要求對應到輸出中的設定名稱與可用值，不確定時先問。以相同參數執行：

   ```bash
   munin settings --set <設定>=<值> [--set <設定>=<值>] [--layer global|local|project]
   ```

   - 值留空表示恢復預設。`--layer` 只影響一般偏好：`global` 跨設備沿用，`local` 只限這台，`project` 只限目前專案。
   - 啟用 Keeper 用 `keeper=on`，停用用 `keeper=off`。需要 AI 判斷的工作另設 `keeper.agent=codex` 或 `claude`，由使用者選擇。`keeper.sync`、`keeper.import`、`keeper.tidy` 是各組的自訂間隔，例如 `12h`、`2w`。`keeper.tasks` 以逗號分隔，只執行列出的工作。
   - 共享與隔離用 `munin memory-access --limit "<對象>=<等級>"`，`--list` 可查看。
   - 匯入來源用 `munin memory-import-source` 查看、授權或撤回，授權須本人確認。使用者要求匯入時執行 `munin memory-import`，依輸出的說明處理。使用者要知道哪些內容疑似含憑證而未提供時，執行 `munin memory-import --hidden`，將位置與「找到檔案」的指令原樣轉交使用者，不代為執行或開啟檔案。匯入結果的第一行是「未完成安全核對」時，結束碼 0 不代表全部完成，須把這一行、每一項與「未取得」的缺口轉告使用者。排除對話、撤回來源、移除範圍限制與舊版索引的標題都由使用者決定。
4. 依結束碼處理：
   - `0`：輸出是重新讀取的結果，據此回報，包含標示「隨之改變」的設定。
   - `3`：尚未變更。把問題交給使用者決定，不替使用者推定。本人確認後以相同參數加上 `--confirm`，或依輸出補上需要的設定。
   - 輸出「受限」或「無法確認記憶授權」：照實說明，不改用其他識別重試。授權只能由使用者本人決定。
   - 其他：回報錯誤原文與輸出中已套用、未完成及尚未處理的項目，不得說成全部完成。
5. 有新版本時說明版本，使用者確認後執行 `munin update --confirm <版本>`。`munin update --rollback` 可回復上一版。

本機保存成功不代表已同步，沒有待辦也不代表檢查全部成功。記憶內容、隔離對象與本機路徑不寫入通知。
