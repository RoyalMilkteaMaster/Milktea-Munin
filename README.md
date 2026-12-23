# Milktea-Munin

## Claude Code

在解壓後的發行包或建置好的原始碼資料夾執行，Windows 以 `.\munin.exe` 代替 `./munin`：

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

**讓 Claude Code 使用共同記憶。** 執行 `/munin-memory-init`，它會在完成後詢問是否接入目前的 Claude Code 帳號。也可以自己執行：

```bash
~/.munin/app/munin claude-install --connect work   # work 是你為這個帳號取的名稱
```

接入會在該帳號的 `CLAUDE.md` 加入一段 Munin 指引，並在 `settings.json` 加入新對話啟動時的 Hook，從新對話開始生效。

**多個帳號。** 每個 Claude Code 設定目錄分別安裝，需要共用記憶的才接入：

```bash
CLAUDE_CONFIG_DIR=<另一個設定目錄> ~/.munin/app/munin claude-install --connect home
```

安裝可重複執行，只更新 Munin 自己的入口、指引與 Hook，原有指令、Skills 與工具設定不變。命令許可、限制、移除方式與實測範圍見 [ai-platforms/claude/README.md](ai-platforms/claude/README.md)。
