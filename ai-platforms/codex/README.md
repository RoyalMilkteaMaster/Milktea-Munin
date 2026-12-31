# Codex 版

安裝與呼叫的基本步驟見專案根目錄的 `README.md`。本文說明 Codex 專屬的行為與限制。

## 安裝內容

`munin codex-install` 只寫入下列位置，`<設定目錄>` 為 `--codex-home`、`CODEX_HOME` 或家目錄下的 `.codex`。

| 位置 | 內容 |
|---|---|
| `~/.munin/app/` | 程式與四個流程，各帳號共用。已有較新的發行版時保留該版，並由它完成安裝 |
| `<設定目錄>/skills/munin-*/` | 四個入口，指向上述流程，並設為只能手動呼叫 |
| `<設定目錄>/AGENTS.md` | 只在指定 `--connect` 後，加入 `munin:begin` 與 `munin:end` 標記之間的區段 |

- 檢查範圍與 Codex 相同：`<設定目錄>/skills/`、`~/.agents/skills/` 與 `/etc/codex/skills/`，各往下六層，包含分組資料夾與目錄連結，以 Skill 填寫的名稱為準。`SKILL.md` 的開頭設定無法解析，且可能是同名時，也會停止並列出路徑。
- 上述位置已有同名 Skill、標記不完整，或 `AGENTS.md` 是失效的連結時，停止並說明，不覆寫也不建立第二份。
- 接入須先啟用 Memory。帳號識別為 `codex/<名稱>`，接入後固定，授權限制以它為準，見 `munin memory-access`。
- 接入以設定目錄為單位登記在 `~/.munin/config.json`。多個帳號共用同一份 `AGENTS.md` 時，指引會一起載入，但只有登記過的帳號能讀寫記憶。
- 在 Codex 內執行時，帳號依 `CODEX_HOME`、對話依 `CODEX_THREAD_ID` 判斷。專案依工作目錄判斷。`--ai`、`--account`、`--project`、`--environment` 與 `--conversation` 都不能讓可讀寫的範圍比偵測到的更寬，與 Claude Code 相同。工作目錄不屬於任何已登記的專案時，`--project` 才生效。
- 由 Claude Code 啟動 Codex，或反過來時，兩個帳號都須接入且未受限，才能讀寫記憶。
- `munin update` 會更新程式與流程。入口與指引區段在重新執行 `~/.munin/app/munin codex-install` 時更新。
- 移除：刪除 `<設定目錄>/skills/` 的四個 `munin-*` 資料夾，以及 `AGENTS.md` 中兩個標記與其間的內容。記憶庫不受影響。

## 實測結果

2026-12-23，Codex CLI 0.179.0，WSL。使用暫存設定目錄與合成資料，經由本機模擬的模型服務檢查 Codex 實際送出的內容。另以真實模型在專案層級副本中，對四個入口與一般對話各試一次。

| 能力 | 結果 | 說明 |
|---|---|---|
| 列出入口 | 可自動 | 任何專案都只列出四個 `munin-*` |
| 啟動入口 | 需手動 | 輸入 `$名稱`，或由 `$` 選單、`/skills` 選取。`/名稱` 在互動介面顯示為未知指令，在 `codex exec` 只當成一般文字。未呼叫時，名稱與說明都不送入模型 |
| 新對話載入指引 | 可自動 | `AGENTS.md` 在對話開始時載入。實際執行讀取由模型依指引決定，不保證每次執行。實測曾在措辭較寬鬆時略過，釐清後以討論類提問實測一次，有先讀取並套用偏好。以最小的 `gpt-6-luna` 直接啟動其他 Skill 時，4 次都略過，見下方說明 |
| 讀取記憶 | 僅讀 | 唯讀沙箱內可以執行 `memory-read`、`memory-check`、`memory-search` |
| 隨拋聊天讀取記憶 | 需手動 | 必須先記下這是隨拋對話，避免日後被匯入。沙箱阻擋寫入時停止讀取，須核准在沙箱外執行，或採用下方的允許規則 |
| 通知紀錄、版本檢查，以及讀取對話原文（`memory-history`） | 需手動 | 沙箱會阻擋，須由使用者核准，或採用下方的允許規則 |
| 寫入、同步 | 需手動 | 沙箱會阻擋，須由使用者核准。下方的允許規則不含這些命令 |
| 未接入的帳號 | 不可用 | 讀取會被拒絕，指定其他帳號的識別也一樣 |
| Keeper 啟動的對話 | 不適用 | 不取用通知，留給你的下一個對話 |
| 子代理 | 可自動 | 載入同一份指引，對話識別與主對話不同，帳號限制同樣適用 |
| `AGENTS.override.md` 有內容 | 不可用 | Codex 改讀該檔，Munin 指引不會載入。安裝時會提示 |
| Hook | 未採用 | 官方文件要求使用者先審閱並信任，未實測，因此不作為讀取的前提 |

**環境變數限制。** `config.toml` 的 `shell_environment_policy` 若不把 `CODEX_HOME` 傳給工具（例如 `inherit = "core"`），Munin 無法分辨帳號，會當成預設的 `~/.codex`。安裝非預設帳號時會提示，請在 `shell_environment_policy.set` 加入 `CODEX_HOME`。

**小模型可能不讀取記憶。** 略過讀取時，該對話沒有偏好、專案限制與紅燈，中途才讀到時，也不知道偏好曾在別處更新。以 `gpt-6-luna` 啟動其他 Skill 前，請先要求它讀取共同記憶，或改用較大的模型。操作前仍應由你確認紅燈。

**追問過去的決定時可能不查找。** 較大的 `gpt-6.2-sol` 也發生過一次。請指明「這次對話之前」，或直接要求查共同記憶。

與 Claude Code 並用及搭配其他 Skill 的結果，含失敗的情況與受影響的驗收條件，見原始碼庫的 `tests/cross-ai/results.md`。

以真實帳號進行的全域安裝只在 WSL 驗證，見原始碼庫的 `docs/platform-support.md`。尚未驗證：IDE 擴充功能、桌面應用程式，以及在 Windows 原生環境的對話。

`$CODEX_HOME/skills` 目前未列在官方文件，但 0.179.0 會載入，內建的 `skill-installer` 也安裝到這裡。採用它是為了讓不同帳號分開安裝。

## 選用：允許規則

預設沙箱會擋下通知紀錄與版本檢查，指引要求 Codex 直接略過，不打擾你。讀取對話原文（`memory-history`）也會被擋下，只能依索引與主題回答。想讓它們生效，可由本人把下列內容存成 `<設定目錄>/rules/munin.rules`，路徑換成 `~/.munin/app/munin` 的完整路徑：

```python
prefix_rule(
    pattern = ["/home/<使用者>/.munin/app/munin", ["memory-read", "memory-check", "memory-search", "memory-history", "notices"]],
    decision = "allow",
)
prefix_rule(
    pattern = ["/home/<使用者>/.munin/app/munin", "update", "--auto"],
    decision = "allow",
)
```

符合的命令會在沙箱外執行且不再詢問，因此不要加入改變授權、設定或安裝軟體的命令。`memory-history` 會提供已授權對話的原文，希望每次由你核准時，從清單中移除它。路徑含空格或非英文字元，或與其他命令串接時，規則不會生效。安裝程式不會代為建立此檔案。

不建議把整個 `~/.munin/` 設為沙箱可寫入，程式也放在裡面。
