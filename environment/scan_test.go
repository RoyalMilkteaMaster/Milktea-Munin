package environment

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// fakeTool 建立只會輸出合成資料的指令。cases 以參數片段對應輸出，輸出開頭的 !n 表示結束碼。
func fakeTool(t *testing.T, bin, name string, cases ...string) {
	t.Helper()
	script := "#!/bin/sh\ncase \"$*\" in\n"
	for i := 0; i < len(cases); i += 2 {
		output, exit := cases[i+1], "0"
		if strings.HasPrefix(output, "!") {
			exit, output = output[1:2], output[2:]
		}
		script += "*'" + cases[i] + "'*) /bin/cat <<'SYNTHETIC'\n" + output + "\nSYNTHETIC\nexit " + exit + ";;\n"
	}
	put(t, filepath.Join(bin, name), script+"*) exit 9;;\nesac\n")
	if err := os.Chmod(filepath.Join(bin, name), 0o700); err != nil {
		t.Fatal(err)
	}
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// 正式掃描器對合成的指令與設定檔執行，涵蓋 WSL 與 Windows 兩端。
func TestScanMachine(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("以 Linux 指令模擬 WSL 與 Windows 兩端")
	}
	home, windowsHome, account, bin := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	t.Setenv("WSL_DISTRO_NAME", "Synthetic")
	t.Setenv("CLAUDE_CONFIG_DIR", account)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("ORCA_CLI_COMMAND", "")

	fakeTool(t, bin, "apt-mark", "showmanual", "ripgrep\nbase-files")
	fakeTool(t, bin, "dpkg-query", "-W", "ripgrep\t14.1.0\toptional\tno\nbase-files\t13\trequired\tyes\nlibauto\t1\toptional\tno")
	fakeTool(t, bin, "npm", "ls -g", `!1{"dependencies":{"npm":{"version":"11.0.0"},"@synthetic/tool":{"version":"1.2.3"}}}`)
	fakeTool(t, bin, "uv", "tool list", "ruff v0.6.0\n- ruff", "--version", "uv 0.9.1")
	fakeTool(t, bin, "flatpak", "list", "org.synthetic.Viewer\t2.0\norg.synthetic.NoVersion\t")
	fakeTool(t, bin, "brew", "leaves", "tree", "--formula", "tree HEAD-abcdef\nlibrary 1.0", "--cask", "synthetic-font latest")
	fakeTool(t, bin, "pipx", "list", "nothing has been installed with pipx")
	fakeTool(t, bin, "cargo", "install", "!2")
	fakeTool(t, bin, "go", "version", "go version go1.27.5 linux/amd64")
	fakeTool(t, bin, "git", "config", "init.defaultbranch main\npull.rebase true", "--version", "git version 2.50.1")
	fakeTool(t, bin, "orca-ide",
		"automations list", `{"id":"1","ok":true,"result":{"automations":[{"name":"每週整理","agentId":"codex","rrule":"FREQ=WEEKLY","prompt":"SECRET 指示","once":null},{"name":"Munin Keeper d-0123456789abcdef","agentId":"codex","rrule":"FREQ=HOURLY","once":null},{"name":"Munin Keeper d-daily","agentId":"codex","rrule":"FREQ=DAILY","once":null},{"name":"Munin Keeper d-0123456789abcdef 備用","agentId":"codex","rrule":"FREQ=DAILY","once":null},{"name":"等待","agentId":"codex","once":{"by":1}}]}}`,
		"bot list", `{"id":"1","ok":true,"result":{"bots":[{"name":"Keeper","agent":"codex","slack":"SECRET"}]}}`)
	fakeTool(t, bin, "powershell.exe",
		"USERPROFILE", windowsHome,
		"Uninstall", `[{"name":"Synthetic Editor 3.1.0 (x64)","version":"3.1.0","location":"C:\\Synthetic"},{"name":"Google Chrome","version":"140.0","location":""}]`,
		"Get-AppxPackage", `[{"name":"Synthetic.Notes","version":"1.0.0.0","location":""}]`,
		"winget export", `{"Sources":[{"Packages":[{"PackageIdentifier":"Google.Chrome","Version":"140.0"}]}]}`,
		"wsl.exe", "  NAME      STATE    VERSION\n* Ubuntu    Running  2",
		"npm.cmd", "!7",
		"-CommandType Application", `[{"name":"git","version":"0.0.0.0","location":"C:\\Git\\git.exe"}]`,
		"git.exe", "core.autocrlf true")

	put(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{
		"docs":{"command":"npx","args":["-y","@synthetic/docs-mcp@1.4.0","--api-key","SECRET"],"env":{"KEY":"SECRET"}},
		"flagged":{"command":"npx","args":["--token","SECRET","pkg"]},
		"remote":{"url":"https://user:SECRET@mcp.example.invalid/SECRET?key=SECRET"}}}`)
	put(t, filepath.Join(account, "skills", "review", "SKILL.md"), "合成\n")
	put(t, filepath.Join(account, "skills", "not-a-skill", "note.txt"), "合成\n")
	put(t, filepath.Join(home, ".claude", "plugins", "installed_plugins.json"), `{"version":2,"plugins":{"helper@market":[{"version":"1.0.2","installPath":"/SECRET"}]}}`)
	put(t, filepath.Join(home, ".claude", "plugins", "known_marketplaces.json"), `{"market":{"source":{"source":"github","repo":"synthetic/market"}}}`)
	put(t, filepath.Join(home, ".codex", "config.toml"), "[mcp_servers.search]\ncommand = \"uvx\"\nargs = [\"search-mcp\"]\n[mcp_servers.search.env]\nTOKEN = \"SECRET\"\n[mcp_servers.\"with space\"]\nurl = \"https://b.example.invalid/x\"\n")
	put(t, filepath.Join(home, ".config", "orca", "orca-data.json"), `{"settings":{"theme":"dark","terminalFontSize":14,"workspaceDir":"/SECRET","httpProxyUrl":"SECRET"}}`)
	put(t, filepath.Join(windowsHome, "AppData", "Roaming", "Claude", "claude_desktop_config.json"), `{"mcpServers":{"files":{"command":"C:\\Program Files\\nodejs\\npx.cmd","args":["-y","files-mcp"]}}}`)
	put(t, filepath.Join(windowsHome, "AppData", "Roaming", "orca", "orca-profile-index.json"), `{"activeProfileId":"local"}`)
	put(t, filepath.Join(windowsHome, "AppData", "Roaming", "orca", "profiles", "local", "profile-state.db"), "合成")

	inventory := ScanMachine()
	got := map[string]Item{}
	for _, item := range inventory.Items {
		got[item.Environment+" "+item.ID] = item
	}
	for key, want := range map[string]Item{
		"wsl apt:ripgrep":                            {Kind: "package", Version: "14.1.0", Source: "apt:ripgrep"},
		"wsl npm:@synthetic/tool":                    {Kind: "package", Version: "1.2.3", Source: "npm:@synthetic/tool"},
		"wsl uv:ruff":                                {Kind: "package", Version: "0.6.0", Source: "uv:ruff"},
		"wsl flatpak:org.synthetic.Viewer":           {Kind: "app", Version: "2.0", Source: "flatpak:org.synthetic.Viewer"},
		"wsl flatpak:org.synthetic.NoVersion":        {Kind: "app", Source: "flatpak:org.synthetic.NoVersion"},
		"wsl brew:tree":                              {Kind: "package", Version: "HEAD-abcdef", Source: "brew:tree"},
		"wsl cask:synthetic-font":                    {Kind: "app", Version: "latest", Source: "cask:synthetic-font"},
		"wsl command:go":                             {Kind: "language", Version: "1.27.5"},
		"wsl command:git":                            {Kind: "git", Version: "2.50.1"},
		"wsl git-config:pull.rebase":                 {Kind: "git", Value: "true", Source: "git-config:pull.rebase"},
		"wsl claude-mcp:docs":                        {Kind: "mcp", Version: "1.4.0", Source: "npm:@synthetic/docs-mcp"},
		"wsl claude-mcp:flagged":                     {Kind: "mcp"},
		"wsl claude-mcp:remote":                      {Kind: "mcp", Source: "https://mcp.example.invalid"},
		"wsl codex-mcp:search":                       {Kind: "mcp", Source: "uv:search-mcp"},
		"wsl codex-mcp:with space":                   {Kind: "mcp", Source: "https://b.example.invalid"},
		"wsl claude-skill:review":                    {Kind: "skill"},
		"wsl claude-plugin:helper@market":            {Kind: "skill", Version: "1.0.2", Source: "https://github.com/synthetic/market"},
		"wsl orca-setting:theme":                     {Kind: "orca", Value: "dark", Source: "orca-setting:theme"},
		"wsl orca-setting:terminalFontSize":          {Kind: "orca", Value: "14", Source: "orca-setting:terminalFontSize"},
		"wsl orca-automation:每週整理":                   {Kind: "orca", Value: "FREQ=WEEKLY codex", Source: "orca-automation:每週整理"},
		"wsl orca-bot:Keeper":                        {Kind: "orca", Value: "codex", Source: "orca-bot:Keeper"},
		"windows windows-app:Synthetic Editor (x64)": {Kind: "app", Version: "3.1.0"},
		"windows windows-app:Google Chrome":          {Kind: "browser", Version: "140.0"},
		"windows appx:Synthetic.Notes":               {Kind: "app", Version: "1.0.0.0"},
		"windows winget:Google.Chrome":               {Kind: "browser", Version: "140.0", Source: "winget:Google.Chrome"},
		"windows wsl:Ubuntu":                         {Kind: "wsl", Version: "2", Source: "wsl:Ubuntu"},
		"windows command:git":                        {Kind: "git"},
		"windows git-config:core.autocrlf":           {Kind: "git", Value: "true", Source: "git-config:core.autocrlf"},
		"windows claude-desktop-mcp:files":           {Kind: "mcp", Source: "npm:files-mcp"},

		// 名稱開頭相同但不是設備識別，是使用者自己的自動化
		"wsl orca-automation:Munin Keeper d-daily":               {Kind: "orca", Value: "FREQ=DAILY codex", Source: "orca-automation:Munin Keeper d-daily"},
		"wsl orca-automation:Munin Keeper d-0123456789abcdef 備用": {Kind: "orca", Value: "FREQ=DAILY codex", Source: "orca-automation:Munin Keeper d-0123456789abcdef 備用"},
	} {
		item, ok := got[key]
		if !ok {
			t.Errorf("缺少 %s", key)
			continue
		}
		if (Item{Kind: item.Kind, Version: item.Version, Value: item.Value, Source: item.Source}) != want {
			t.Errorf("%s = %+v", key, item)
		}
		delete(got, key)
	}
	for key := range got {
		if key != "wsl command:uv" && key != "wsl command:pipx" && key != "wsl git-config:init.defaultbranch" {
			t.Errorf("預期外的 %s", key)
		}
	}
	if data, _ := json.Marshal(inventory); strings.Contains(string(data), "SECRET") {
		t.Errorf("盤點結果含不應讀取的內容：%s", data)
	}
	// 失敗與不存在分開，才不會把盤點失敗當成移除。
	for _, want := range []SourceStatus{
		{"wsl", "cargo", Failed, "查詢失敗，結束碼 2"},
		{"wsl", "snap", Absent, ""},
		{"windows", "npm", Failed, "查詢失敗，結束碼 7"},
		{"windows", "orca-setting", Failed, "此版本的偏好存在 ORCA 資料庫，未讀取，請由本人清單補充"},
		{"wsl", "npm", Scanned, ""},
	} {
		if !slices.Contains(inventory.Sources, want) {
			t.Errorf("缺少來源狀態 %+v", want)
		}
	}

	// 同一工具由套件管理器與 Windows 應用程式清單各回報一次時，只需確認一次。
	if slices.ContainsFunc(distinct(inventory.Items), func(i Item) bool { return i.ID == "windows-app:Google Chrome" }) {
		t.Error("重複列出 Google Chrome")
	}
}

// 確實不存在、查詢失敗與沒有項目分開。ORCA 的三種來源都由同一個目錄判斷，npm 失敗時輸出的 JSON 不是空清單。
func TestScanTellsAbsentFromFailed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("替代程式使用 sh")
	}
	here, config := "wsl", ".config"
	if Current() == "macos" {
		here, config = "macos", "Library/Application Support"
	}
	home, bin := t.TempDir(), t.TempDir()
	for name, value := range map[string]string{"HOME": home, "PATH": bin, "WSL_DISTRO_NAME": "Synthetic", "CLAUDE_CONFIG_DIR": "", "CODEX_HOME": "", "XDG_CONFIG_HOME": "", "ORCA_CLI_COMMAND": ""} {
		t.Setenv(name, value)
	}
	fakeTool(t, bin, "powershell.exe", "USERPROFILE", "!1")
	want := func(orca bool, status string, sources ...string) {
		t.Helper()
		found := ScanPart(orca)
		for _, source := range sources {
			if !slices.ContainsFunc(found.Sources, func(s SourceStatus) bool { return s.Environment == here && s.Source == source && s.Status == status }) {
				t.Errorf("%s 應為 %s：%+v", source, status, found.Sources)
			}
		}
	}
	want(true, Absent, "orca-setting", "orca-automation", "orca-bot")
	folder := filepath.Join(home, config, "orca")
	put(t, filepath.Join(folder, "orca-profile-index.json"), "{壞")
	want(true, Failed, "orca-setting") // 找不到 orca-data.json 不代表沒有設定
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("orca", folder); err != nil { // 指向自己，無法判斷是否存在
		t.Fatal(err)
	}
	want(true, Failed, "orca-setting", "orca-automation", "orca-bot")

	want(false, Absent, "npm")
	fakeTool(t, bin, "npm", "ls -g", `!1{"error":{"code":"EACCES","summary":"synthetic"}}`)
	want(false, Failed, "npm")
	fakeTool(t, bin, "npm", "ls -g", `{"name":"lib"}`)
	want(false, Scanned, "npm")
}

// ORCA 指令的尋找順序：本人指定、PATH 的 orca-ide、家目錄的安裝位置。PATH 的 orca 通常是螢幕閱讀器，不使用。
func TestOrcaCLI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("尋找順序只用於 Linux")
	}
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	t.Setenv("ORCA_CLI_COMMAND", "")
	fakeTool(t, bin, "orca")
	if got, want := OrcaCLI(), filepath.Join(home, ".orca", "cli", "bin", "orca"); got != want {
		t.Errorf("PATH 沒有 orca-ide：%s，預期 %s", got, want)
	}
	fakeTool(t, bin, "orca-ide")
	if got := OrcaCLI(); got != "orca-ide" {
		t.Errorf("PATH 有 orca-ide：%s", got)
	}
	t.Setenv("ORCA_CLI_COMMAND", "/synthetic/orca")
	if got := OrcaCLI(); got != "/synthetic/orca" {
		t.Errorf("本人指定：%s", got)
	}
}
