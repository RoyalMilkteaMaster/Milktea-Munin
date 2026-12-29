package environment

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"milktea-munin/memory"
)

// Item 是本機偵測到的一個項目，只存在 Runtime Root。
type Item struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Environment string `json:"environment"`
	Version     string `json:"version,omitempty"`
	Value       string `json:"value,omitempty"`    // 設定值
	Source      string `json:"source,omitempty"`   // 可從哪裡取得，不明時留空
	Location    string `json:"location,omitempty"` // 本機位置
}

// 來源的盤點結果。只有 Scanned 能用來判斷項目是否已移除。
const (
	Scanned = "scanned"
	Absent  = "absent"
	Failed  = "failed"
)

// SourceStatus 記錄一個來源能否盤點，Source 等於項目 ID 冒號前的部分。
type SourceStatus struct {
	Environment string `json:"environment"`
	Source      string `json:"source"`
	Status      string `json:"status"`
	Detail      string `json:"detail,omitempty"`
}

// Inventory 是一次盤點的完整結果。
type Inventory struct {
	Items   []Item
	Sources []SourceStatus
}

// installable 是能直接作為安裝來源的識別。
var installable = []string{"apt", "snap", "flatpak", "brew", "cask", "npm", "pip", "pipx", "uv", "cargo", "winget"}

// Current 回傳目前的執行環境：windows、wsl、linux 或 macos。
func Current() string {
	switch runtime.GOOS {
	case "windows":
		return "windows"
	case "darwin":
		return "macos"
	}
	kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	if os.Getenv("WSL_DISTRO_NAME") == "" && !strings.Contains(strings.ToLower(string(kernel)), "microsoft") {
		return "linux"
	}
	return "wsl"
}

// ScanMachine 唯讀盤點這台電腦。在 WSL 中一併查詢 Windows 端。
// 不讀取登入狀態，MCP 與 ORCA 只取名稱與可攜欄位，不取環境變數或完整參數。
func ScanMachine() Inventory { return scan(true, true) }

// ScanPart 只盤點 ORCA，或只盤點 ORCA 以外的來源。另一部分不執行任何查詢，也不列入結果。
func ScanPart(orca bool) Inventory { return scan(!orca, orca) }

func scan(tools, orca bool) Inventory {
	home, err := os.UserHomeDir()
	if err != nil {
		return Inventory{}
	}
	s := &scanner{wantTools: tools, wantOrca: orca}
	switch env := Current(); env {
	case "windows":
		s.windows(home)
	default:
		s.unix(env, home)
	case "wsl":
		s.unix(env, home)
		windowsHome, err := powershell(`$env:USERPROFILE`)
		if err != nil {
			s.record("windows", "windows", nil, fmt.Errorf("無法從 WSL 查詢 Windows：%w", err))
			break
		}
		s.windows(mountedPath(strings.TrimSpace(string(windowsHome))))
	}
	return s.inventory
}

var (
	errAbsent      = errors.New("未偵測到")
	versionNumber  = regexp.MustCompile(`\d+(\.\d+)+`)
	mountedWindows = regexp.MustCompile(`^/mnt/[a-z]/`)
)

type scanner struct {
	inventory           Inventory
	wantTools, wantOrca bool
}

// record 記下一個來源的結果，items 的 ID 此時只含名稱。
func (s *scanner) record(environment, source string, items []Item, err error) {
	status := SourceStatus{Environment: environment, Source: source, Status: Scanned}
	switch {
	case errors.Is(err, errAbsent), errors.Is(err, fs.ErrNotExist):
		status.Status = Absent
	case err != nil:
		status.Status, status.Detail = Failed, err.Error()
	}
	s.inventory.Sources = append(s.inventory.Sources, status)
	if status.Status != Scanned {
		return
	}
	for _, item := range items {
		name := item.ID
		item.ID = source + ":" + name
		item.Environment = environment
		item.Name = cmp.Or(item.Name, name)
		if item.Source == "" && (slices.Contains(installable, source) || slices.Contains(portableSettings, source)) {
			item.Source = item.ID
		}
		s.inventory.Items = append(s.inventory.Items, item)
	}
}

// portableSettings 的來源就是設定本身。
var portableSettings = []string{"wsl", "git-config", "orca-setting", "orca-automation", "orca-bot"}

func (s *scanner) unix(env, home string) {
	config := cmp.Or(os.Getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config"))
	if env == "macos" {
		config = filepath.Join(home, "Library", "Application Support")
	}
	if s.wantTools {
		s.unixTools(env)
		s.files(env, home, config, os.Getenv("CLAUDE_CONFIG_DIR"), os.Getenv("CODEX_HOME"))
	}
	if s.wantOrca {
		s.orca(env, filepath.Join(config, "orca"), func(args ...string) ([]byte, error) { return execute(OrcaCLI(), args...) })
	}
}

func (s *scanner) unixTools(env string) {
	table := func(source, kind, name string, args ...string) {
		out, err := execute(name, args...)
		s.record(env, source, packages(out, kind), err)
	}
	items, err := aptPackages()
	s.record(env, "apt", items, err)
	out, err := execute("snap", "list")
	s.record(env, "snap", snapPackages(out), err)
	table("flatpak", "app", "flatpak", "list", "--app", "--columns=application,version")
	items, err = brewFormulae()
	s.record(env, "brew", items, err)
	table("cask", "app", "brew", "list", "--cask", "--versions")
	out, err = execute("npm", "ls", "-g", "--depth=0", "--json")
	items, err = npmPackages(out, err)
	s.record(env, "npm", items, err)
	out, err = execute("pip3", "list", "--user", "--not-required", "--format=json", "--disable-pip-version-check")
	items, err = pipPackages(out, err)
	s.record(env, "pip", items, err)
	for source, args := range map[string][]string{"pipx": {"list", "--short"}, "uv": {"tool", "list"}, "cargo": {"install", "--list"}} {
		out, err := execute(source, args...)
		s.record(env, source, versioned(packages(out, "package")), err)
	}
	s.record(env, "command", commands(), nil)
	out, err = execute("git", gitConfigArgs...)
	items, err = gitSettings(out, err)
	s.record(env, "git-config", items, err)
}

// windowsTool 執行 Windows 的工具，不存在時以 127 結束，與執行失敗分開。
func windowsTool(name, script string) ([]byte, error) {
	return powershell(fmt.Sprintf(`if (-not (Get-Command '%s' -ErrorAction SilentlyContinue)) { exit 127 }; %s`, name, script))
}

func (s *scanner) windows(home string) {
	const env = "windows"
	roaming := filepath.Join(home, "AppData", "Roaming")
	if s.wantTools {
		s.windowsTools(env)
		claude, codex := "", ""
		if runtime.GOOS == "windows" {
			claude, codex = os.Getenv("CLAUDE_CONFIG_DIR"), os.Getenv("CODEX_HOME")
		}
		s.files(env, home, roaming, claude, codex)
	}
	if s.wantOrca {
		s.orca(env, filepath.Join(roaming, "orca"), func(args ...string) ([]byte, error) {
			return windowsTool("orca", `& orca '`+strings.Join(args, "' '")+`'; exit $LASTEXITCODE`)
		})
	}
}

func (s *scanner) windowsTools(env string) {
	tool := windowsTool
	out, err := powershell(`ConvertTo-Json -Compress -InputObject @(Get-ItemProperty 'HKLM:\Software\Microsoft\Windows\CurrentVersion\Uninstall\*','HKLM:\Software\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall\*','HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\*' -ErrorAction SilentlyContinue | Where-Object { $_.DisplayName -and -not $_.SystemComponent -and -not $_.ParentKeyName } | Select-Object @{n='name';e={$_.DisplayName}},@{n='version';e={[string]$_.DisplayVersion}},@{n='location';e={[string]$_.InstallLocation}})`)
	items, err := windowsItems(out, err, "app")
	s.record(env, "windows-app", items, err)
	out, err = powershell(`ConvertTo-Json -Compress -InputObject @(Get-AppxPackage | Where-Object { $_.SignatureKind -ne 'System' -and -not $_.IsFramework -and -not $_.IsResourcePackage -and -not $_.NonRemovable } | Select-Object @{n='name';e={$_.Name}},@{n='version';e={[string]$_.Version}},@{n='location';e={[string]$_.InstallLocation}})`)
	items, err = windowsItems(out, err, "app")
	s.record(env, "appx", items, err)
	out, err = tool("winget", `$f = [IO.Path]::GetTempFileName(); try { $null = winget export -o $f --include-versions --disable-interactivity; [IO.File]::ReadAllText($f) } finally { Remove-Item $f }`)
	items, err = wingetPackages(out, err)
	s.record(env, "winget", items, err)
	out, err = tool("npm.cmd", `& npm.cmd ls -g --depth=0 --json; exit $LASTEXITCODE`)
	items, err = npmPackages(out, err)
	s.record(env, "npm", items, err)
	out, err = tool("pip.exe", `& pip.exe list --not-required --format=json --disable-pip-version-check; exit $LASTEXITCODE`)
	items, err = pipPackages(out, err)
	s.record(env, "pip", items, err)
	out, err = tool("uv.exe", `& uv.exe tool list; exit $LASTEXITCODE`)
	s.record(env, "uv", versioned(packages(out, "package")), err)
	out, err = tool("cargo.exe", `& cargo.exe install --list; exit $LASTEXITCODE`)
	s.record(env, "cargo", versioned(packages(out, "package")), err)
	out, err = powershell(fmt.Sprintf(`ConvertTo-Json -Compress -InputObject @(Get-Command '%s' -CommandType Application -ErrorAction SilentlyContinue | Where-Object { $_.Source -notlike '*\Microsoft\WindowsApps\python*' } | Select-Object @{n='name';e={[IO.Path]::GetFileNameWithoutExtension($_.Name)}},@{n='version';e={[string]$_.Version}},@{n='location';e={$_.Source}})`, strings.Join(commandNames(), "','")))
	items, err = windowsItems(out, err, "cli")
	s.record(env, "command", items, err)
	out, err = tool("wsl.exe", `$env:WSL_UTF8 = '1'; & wsl.exe -l -v; exit $LASTEXITCODE`)
	s.record(env, "wsl", distributions(out), err)
	out, err = tool("git.exe", `& git.exe `+strings.Join(gitConfigArgs[:len(gitConfigArgs)-1], " ")+` '`+gitConfigArgs[len(gitConfigArgs)-1]+`'; exit $LASTEXITCODE`)
	items, err = gitSettings(out, err)
	s.record(env, "git-config", items, err)
}

// execute 執行唯讀查詢。WSL 的 PATH 可能含 Windows 工具，由 Windows 端另行盤點。
func execute(name string, args ...string) ([]byte, error) {
	path, err := exec.LookPath(name)
	if err != nil || mountedWindows.MatchString(path) {
		return nil, errAbsent
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, path, args...)
	command.Env = append(os.Environ(), "LC_ALL=C")
	command.WaitDelay = time.Second
	out, err := command.Output()
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return nil, errors.New("查詢逾時")
	case errors.As(err, &exit):
		// 錯誤輸出可能含路徑或帳號，只回報結束碼。
		return out, &exitError{exit.ExitCode()}
	}
	return out, err
}

type exitError struct{ code int }

func (e *exitError) Error() string { return fmt.Sprintf("查詢失敗，結束碼 %d", e.code) }

func powershell(script string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	command, err := powershellCommand(ctx, script)
	if err != nil {
		return nil, err
	}
	command.WaitDelay = time.Second
	out, err := command.Output()
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return nil, errors.New("查詢逾時")
	case errors.As(err, &exit) && exit.ExitCode() == 127:
		return nil, errAbsent
	case errors.As(err, &exit):
		err = &exitError{exit.ExitCode()}
	}
	return bytes.TrimPrefix(out, []byte("\ufeff")), err
}

// windowsPowerShell 供測試替換，避免執行真實的 Windows。
var windowsPowerShell = "/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe"

func powershellCommand(ctx context.Context, script string) (*exec.Cmd, error) {
	name := "powershell.exe"
	if _, err := exec.LookPath(name); err != nil {
		name = windowsPowerShell // WSL 可設定不帶入 Windows 的 PATH
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return nil, errAbsent
	}
	return exec.CommandContext(ctx, path, "-NoProfile", "-NonInteractive", "-Command",
		`$ErrorActionPreference = 'Stop'; [Console]::OutputEncoding = [Text.Encoding]::UTF8; Set-Location $env:SystemRoot; `+script), nil
}

// mountedPath 把 Windows 路徑轉成 WSL 路徑。
// shortcut: 假設磁碟掛在 /mnt，使用者改過 wsl.conf 的 automount root 時改用 wslpath。
func mountedPath(path string) string {
	if len(path) < 3 || path[1] != ':' {
		return path
	}
	return "/mnt/" + strings.ToLower(path[:1]) + strings.ReplaceAll(path[2:], `\`, "/")
}

// packages 解析「名稱 版本」逐行輸出，版本可以空白或不是數字，略過縮排的附屬指令。
func packages(out []byte, kind string) (items []Item) {
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "-") {
			continue
		}
		item := Item{ID: fields[0], Kind: suggestKind(fields[0], kind)}
		if len(fields) > 1 {
			item.Version = strings.TrimSuffix(fields[1], ":")
		}
		items = append(items, item)
	}
	return items
}

// versioned 用於一定有版本號、但沒有項目時會輸出說明文字的工具。
func versioned(items []Item) (result []Item) {
	for _, item := range items {
		if item.Version = strings.TrimPrefix(item.Version, "v"); versionNumber.MatchString(item.Version) {
			result = append(result, item)
		}
	}
	return result
}

// aptPackages 只列手動安裝的套件，略過發行版的必要套件。
func aptPackages() ([]Item, error) {
	manual, err := execute("apt-mark", "showmanual")
	if err != nil {
		return nil, err
	}
	out, err := execute("dpkg-query", "-W", "-f", `${Package}\t${Version}\t${Priority}\t${Essential}\n`)
	if err != nil {
		return nil, err
	}
	wanted := strings.Fields(string(manual))
	var items []Item
	for line := range strings.Lines(string(out)) {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) == 4 && slices.Contains(wanted, f[0]) && f[2] != "required" && f[2] != "important" && f[3] != "yes" {
			items = append(items, Item{ID: f[0], Kind: suggestKind(f[0], "package"), Version: f[1]})
		}
	}
	return items, nil
}

func snapPackages(out []byte) (items []Item) {
	for i, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		// 最後一欄是註記，base 與 snapd 是執行基礎。
		if i == 0 || len(fields) < 5 || strings.Contains(fields[len(fields)-1], "base") || fields[0] == "snapd" {
			continue
		}
		items = append(items, Item{ID: fields[0], Kind: suggestKind(fields[0], "app"), Version: fields[1]})
	}
	return items
}

func brewFormulae() ([]Item, error) {
	leaves, err := execute("brew", "leaves")
	if err != nil {
		return nil, err
	}
	out, err := execute("brew", "list", "--formula", "--versions")
	if err != nil {
		return nil, err
	}
	wanted := strings.Fields(string(leaves))
	return slices.DeleteFunc(packages(out, "package"), func(i Item) bool {
		return !slices.ContainsFunc(wanted, func(w string) bool { return w == i.ID || strings.HasSuffix(w, "/"+i.ID) })
	}), nil
}

// npmPackages 在相依警告時仍會輸出完整 JSON，以能否解析為準。查詢失敗時也會輸出 JSON，但沒有套件清單，不當成沒有套件。
func npmPackages(out []byte, err error) ([]Item, error) {
	var list struct {
		Dependencies map[string]struct{ Version string }
	}
	if len(bytes.TrimSpace(out)) == 0 && err != nil {
		return nil, err
	}
	if json.Unmarshal(out, &list) != nil {
		return nil, errors.New("無法解析 npm 的輸出")
	}
	if err != nil && list.Dependencies == nil {
		return nil, err
	}
	var items []Item
	for _, name := range sortedKeys(list.Dependencies) {
		if name != "npm" && name != "corepack" {
			items = append(items, Item{ID: name, Kind: suggestKind(name, "package"), Version: list.Dependencies[name].Version})
		}
	}
	return items, nil
}

func pipPackages(out []byte, err error) ([]Item, error) {
	if err != nil {
		return nil, err
	}
	var list []struct{ Name, Version string }
	if json.Unmarshal(out, &list) != nil {
		return nil, errors.New("無法解析 pip 的輸出")
	}
	var items []Item
	for _, p := range list {
		items = append(items, Item{ID: p.Name, Kind: suggestKind(p.Name, "package"), Version: p.Version})
	}
	return items, nil
}

func wingetPackages(out []byte, err error) ([]Item, error) {
	if err != nil {
		return nil, err
	}
	var export struct {
		Sources []struct {
			Packages []struct{ PackageIdentifier, Version string }
		}
	}
	if json.Unmarshal(out, &export) != nil {
		return nil, errors.New("無法解析 winget 的輸出，可能尚未同意來源條款")
	}
	var items []Item
	for _, source := range export.Sources {
		for _, p := range source.Packages {
			_, name, _ := strings.Cut(p.PackageIdentifier, ".")
			items = append(items, Item{ID: p.PackageIdentifier, Name: name, Kind: suggestKind(p.PackageIdentifier, "app"), Version: p.Version})
		}
	}
	return items, nil
}

func windowsItems(out []byte, err error, kind string) ([]Item, error) {
	if err != nil {
		return nil, err
	}
	var list []struct{ Name, Version, Location string }
	if json.Unmarshal(out, &list) != nil {
		return nil, errors.New("無法解析 Windows 的輸出")
	}
	var items []Item
	for _, p := range list {
		if p.Version == "0.0.0.0" {
			p.Version = ""
		}
		// 顯示名稱常含版本號，去除後更新版本才不會變成另一個項目。
		name := strings.TrimSpace(p.Name)
		if p.Version != "" {
			name = strings.ReplaceAll(name, p.Version, "")
		}
		name = strings.Trim(strings.Join(strings.Fields(versionNumber.ReplaceAllString(name, "")), " "), " -")
		if name != "" {
			items = append(items, Item{ID: name, Kind: suggestKind(name, kind), Version: p.Version, Location: p.Location})
		}
	}
	return items, nil
}

func distributions(out []byte) (items []Item) {
	// 舊版 wsl.exe 固定輸出 UTF-16，去除 NUL 後即可解析 ASCII 欄位。
	text := strings.ReplaceAll(string(out), "\x00", "")
	for i, line := range strings.Split(text, "\n") {
		fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "*"))
		if i > 0 && len(fields) >= 3 {
			items = append(items, Item{ID: fields[0], Kind: "wsl", Version: fields[len(fields)-1]})
		}
	}
	return items
}

// probes 是不一定由套件管理器安裝的常用工具，值為查詢版本的參數，空白表示不執行。
var probes = map[string]string{
	"claude": "--version", "codex": "--version", "gemini": "--version", "agy": "", "opencode": "--version", "copilot": "", "ollama": "", "aider": "", "cursor-agent": "",
	"go": "version", "node": "--version", "python3": "--version", "python": "", "rustc": "--version", "java": "", "dotnet": "--version", "ruby": "--version", "php": "--version", "deno": "--version", "bun": "--version",
	"git": "--version", "gh": "--version", "git-lfs": "--version", "docker": "--version", "kubectl": "", "uv": "--version", "pipx": "--version",
	"tmux": "-V", "zsh": "--version", "fish": "--version", "pwsh": "--version", "starship": "--version", "oh-my-posh": "",
	"google-chrome": "", "chromium": "", "firefox": "", "brave-browser": "", "microsoft-edge": "",
}

func commandNames() []string { return sortedKeys(probes) }

func commands() (items []Item) {
	for _, name := range commandNames() {
		path, err := exec.LookPath(name)
		if err != nil || mountedWindows.MatchString(path) {
			continue
		}
		item := Item{ID: name, Kind: suggestKind(name, "cli"), Location: path}
		if probes[name] != "" {
			out, _ := execute(name, probes[name])
			item.Version = versionNumber.FindString(string(out))
		}
		items = append(items, item)
	}
	return items
}

// gitConfigArgs 只取可攜的偏好，不讀身分、憑證與路徑。
var gitConfigArgs = []string{"config", "--global", "--get-regexp",
	`^(init\.defaultbranch|core\.(autocrlf|eol|quotepath|longpaths)|pull\.(rebase|ff)|push\.(default|autosetupremote)|fetch\.prune|rebase\.(autostash|autosquash)|merge\.conflictstyle|diff\.(algorithm|colormoved)|rerere\.enabled|commit\.gpgsign)$`}

func gitSettings(out []byte, err error) (items []Item, _ error) {
	var exit *exitError
	if errors.As(err, &exit) && exit.code == 1 {
		return nil, nil // 沒有符合的設定
	}
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(out)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		if name != "" {
			items = append(items, Item{ID: name, Kind: "git", Value: value})
		}
	}
	return items, nil
}

// files 盤點以檔案保存的 AI 設定。預設帳號之外的設定目錄一併讀取。
func (s *scanner) files(env, home, config, claudeAccount, codexAccount string) {
	claude, claudeState := []string{filepath.Join(home, ".claude")}, []string{filepath.Join(home, ".claude.json")}
	if claudeAccount != "" {
		claude, claudeState = append(claude, claudeAccount), append(claudeState, filepath.Join(claudeAccount, ".claude.json"))
	}
	codex := []string{filepath.Join(home, ".codex")}
	if codexAccount != "" {
		codex = append(codex, codexAccount)
	}
	s.each(env, "claude-mcp", claudeState, jsonServers)
	s.each(env, "claude-desktop-mcp", []string{filepath.Join(config, "Claude", "claude_desktop_config.json")}, jsonServers)
	s.each(env, "gemini-mcp", []string{filepath.Join(home, ".gemini", "settings.json")}, jsonServers)
	s.each(env, "antigravity-mcp", []string{filepath.Join(home, ".gemini", "antigravity", "mcp_config.json")}, jsonServers)
	s.each(env, "codex-mcp", within(codex, "config.toml"), func(path string) ([]Item, error) { return tomlTables(path, "mcp_servers", "mcp") })
	s.each(env, "codex-plugin", within(codex, "config.toml"), func(path string) ([]Item, error) { return tomlTables(path, "plugins", "skill") })
	s.each(env, "claude-plugin", within(claude, "plugins", "installed_plugins.json"), claudePlugins)
	s.each(env, "claude-skill", within(claude, "skills"), skills)
	s.each(env, "codex-skill", within(codex, "skills"), skills)
	s.each(env, "agents-skill", []string{filepath.Join(home, ".agents", "skills")}, skills)
}

func within(roots []string, parts ...string) (paths []string) {
	for _, root := range roots {
		paths = append(paths, filepath.Join(append([]string{root}, parts...)...))
	}
	return paths
}

// each 合併多個帳號的結果。任一處無法讀取就不視為完整盤點。
func (s *scanner) each(env, source string, paths []string, read func(string) ([]Item, error)) {
	var all []Item
	result := errAbsent
	for _, path := range paths {
		items, err := read(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			s.record(env, source, nil, errors.New("設定檔無法讀取或解析"))
			return
		}
		all, result = append(all, items...), nil
	}
	s.record(env, source, all, result)
}

type server struct {
	Command string
	Args    []string
	URL     string
}

func jsonServers(path string) ([]Item, error) {
	var file struct{ McpServers map[string]server }
	if err := readJSON(path, &file); err != nil {
		return nil, err
	}
	var items []Item
	for _, name := range sortedKeys(file.McpServers) {
		source, version := file.McpServers[name].source()
		items = append(items, Item{ID: name, Kind: "mcp", Source: source, Version: version, Location: path})
	}
	return items, nil
}

var packageName = regexp.MustCompile(`^((?:@[\w.-]+/)?[A-Za-z0-9][\w.-]*)(?:@([\w.^~-]+))?$`)

// source 只取套件名稱或網址主機。參數與網址其餘部分可能含憑證，不記錄。
// 指定的版本另外回傳，調整版本才不會被當成更換來源。
func (s server) source() (source, version string) {
	if u, err := url.Parse(s.URL); err == nil && u.Host != "" {
		return u.Scheme + "://" + u.Host, ""
	}
	prefix := map[string]string{"npx": "npm:", "bunx": "npm:", "uvx": "uv:"}[strings.TrimSuffix(filepath.Base(strings.ReplaceAll(s.Command, `\`, "/")), ".cmd")]
	for _, arg := range s.Args {
		if arg == "-y" || arg == "--yes" {
			continue
		}
		if m := packageName.FindStringSubmatch(arg); prefix != "" && m != nil {
			return prefix + m[1], m[2]
		}
		break
	}
	return "", ""
}

// tomlTables 取出 [name.項目] 表格。
// shortcut: 只解析單行的 command、args、url，跨行寫法的來源會留空，由使用者補充。
func tomlTables(path, name, kind string) ([]Item, error) {
	data, err := memory.ReadRegular(path)
	if err != nil {
		return nil, err
	}
	header := regexp.MustCompile(`^\s*\[` + name + `\.(?:"([^"]+)"|'([^']+)'|([\w-]+))\]`)
	var items []Item
	servers := map[string]server{}
	current := ""
	for line := range strings.Lines(string(data)) {
		if m := header.FindStringSubmatch(line); m != nil {
			current = m[1] + m[2] + m[3]
			items = append(items, Item{ID: current, Kind: kind, Location: path})
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "[") {
			current = ""
		}
		key, value, ok := strings.Cut(line, "=")
		if current == "" || !ok {
			continue
		}
		s := servers[current]
		target := map[string]any{"command": &s.Command, "args": &s.Args, "url": &s.URL}[strings.TrimSpace(key)]
		if target != nil && json.Unmarshal([]byte(value), target) == nil {
			servers[current] = s
		}
	}
	for i := range items {
		items[i].Source, items[i].Version = servers[items[i].ID].source()
	}
	return items, nil
}

func claudePlugins(path string) ([]Item, error) {
	var installed struct {
		Plugins map[string]json.RawMessage
	}
	if err := readJSON(path, &installed); err != nil {
		return nil, err
	}
	var markets map[string]struct {
		Source struct{ Source, Repo string }
	}
	if err := readJSON(filepath.Join(filepath.Dir(path), "known_marketplaces.json"), &markets); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var items []Item
	for _, id := range sortedKeys(installed.Plugins) {
		item := Item{ID: id, Kind: "skill", Location: path}
		var versions []struct{ Version string }
		if json.Unmarshal(installed.Plugins[id], &versions) == nil && len(versions) > 0 {
			item.Version = versions[0].Version
		}
		if at := strings.LastIndex(id, "@"); at >= 0 {
			if source := markets[id[at+1:]].Source; source.Source == "github" && source.Repo != "" {
				item.Source = "https://github.com/" + source.Repo
			}
		}
		items = append(items, item)
	}
	return items, nil
}

// Munin 的四個入口由它的安裝命令帶入，不進入盤點：不是需求，也不能代替使用者自己寫的同名 Skill。
// 名稱與安裝命令寫入的標記都相符才算，自己的同名 Skill 與改名的副本照常列出。標記見 ai-platforms/ 各平台的 entry.md。
var muninSkills = []string{"munin-memory-init", "munin-make-a-requirement-backup", "munin-newpc-requirement-setup", "munin-settings"}

const muninEntry = "<!-- munin:entry"

func skills(path string) ([]Item, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	var items []Item
	for _, entry := range entries {
		folder := filepath.Join(path, entry.Name())
		if _, err := os.Stat(filepath.Join(folder, "SKILL.md")); err == nil {
			if slices.Contains(muninSkills, entry.Name()) {
				text, _ := memory.ReadRegular(filepath.Join(folder, "SKILL.md")) // 無法讀取時照常列出，由使用者確認
				if bytes.Contains(text, []byte(muninEntry)) {
					continue
				}
			}
			items = append(items, Item{ID: entry.Name(), Kind: "skill", Location: folder})
		}
	}
	return items, nil
}

// orcaSettings 是可攜的 ORCA 偏好。帳號、路徑、代理伺服器、權限與執行狀態不列入。
var orcaSettings = []string{
	"theme", "uiLanguage", "leftSidebarAppearanceMode", "editorAutoSave", "editorFormatOnSave", "editorWordWrap",
	"terminalFontSize", "terminalFontFamily", "terminalLineHeight", "terminalCursorStyle", "terminalCursorBlink",
	"terminalThemeDark", "terminalThemeLight", "terminalScrollbackRows", "terminalClipboardOnSelect", "terminalRightClickToPaste",
	"terminalWindowsShell", "terminalShortcutPolicy", "defaultTuiAgent", "nestWorkspaces", "diffDefaultView",
	"sourceControlViewMode", "ctrlTabOrderMode", "botsEnabled", "keepComputerAwakeWhileAgentsRun",
}

// Keeper 登記在排程平台的名稱是 KeeperTitle 後接設備識別，盤點與 Keeper 共用同一份規則。
const (
	KeeperTitle    = "Munin Keeper "
	KeeperDeviceID = "d-[0-9a-f]{16}" // 正規表示式
)

var keeperWake = regexp.MustCompile("^" + KeeperTitle + KeeperDeviceID + "$")

// OrcaCLI 回傳這個執行環境的 ORCA 指令，盤點與 Keeper 的排程共用。
func OrcaCLI() string {
	program := os.Getenv("ORCA_CLI_COMMAND")
	if program == "" {
		program = "orca"
		if runtime.GOOS == "linux" {
			program = "orca-ide" // Linux 的 PATH 中，orca 通常是 GNOME 螢幕閱讀器
			if home, err := os.UserHomeDir(); err == nil {
				if _, err := exec.LookPath(program); err != nil {
					program = filepath.Join(home, ".orca", "cli", "bin", "orca") // WSL 的安裝位置
				}
			}
		}
	}
	return program
}

var profileID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// orca 盤點可攜的 ORCA 設定。自動化與 Bot 只取名稱、排程與 AI，指示內容可能含私人資訊，不複製。
func (s *scanner) orca(env, folder string, run func(args ...string) ([]byte, error)) {
	if _, err := os.Stat(folder); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			err = errors.New("無法確認 ORCA 的設定目錄是否存在")
		}
		for _, source := range []string{"orca-setting", "orca-automation", "orca-bot"} { // 三種都由這個目錄判斷
			s.record(env, source, nil, err)
		}
		return
	}
	items, err := orcaPreferences(folder)
	s.record(env, "orca-setting", items, err)

	var automations struct {
		Result *struct {
			Automations []struct {
				Name, AgentID, Rrule string
				Once, CreatedBy      any
			}
		}
	}
	out, err := run("automations", "list", "--json")
	if err == nil && (json.Unmarshal(out, &automations) != nil || automations.Result == nil) {
		err = errors.New("無法解析 ORCA 自動化清單")
	}
	items = nil
	if err == nil {
		for _, a := range automations.Result.Automations {
			// 一次性等待與外掛自行建立的項目不需重建，Keeper 的喚醒由建置時接回。
			if a.Once == nil && a.CreatedBy == nil && !keeperWake.MatchString(a.Name) {
				items = append(items, Item{ID: a.Name, Kind: "orca", Value: strings.TrimSpace(a.Rrule + " " + a.AgentID)})
			}
		}
	}
	s.record(env, "orca-automation", items, err)

	var bots struct {
		Result *struct {
			Bots []struct{ Name, Agent string }
		}
	}
	out, err = run("bot", "list", "--json")
	if err == nil && (json.Unmarshal(out, &bots) != nil || bots.Result == nil) {
		err = errors.New("無法解析 ORCA Bot 清單")
	}
	items = nil
	if err == nil {
		for _, b := range bots.Result.Bots {
			items = append(items, Item{ID: b.Name, Kind: "orca", Value: b.Agent})
		}
	}
	s.record(env, "orca-bot", items, err)
}

func orcaPreferences(folder string) ([]Item, error) {
	var index struct{ ActiveProfileID string }
	if err := readJSON(filepath.Join(folder, "orca-profile-index.json"), &index); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("ORCA 的設定檔索引無法讀取或解析")
	} else if profileID.MatchString(index.ActiveProfileID) {
		folder = filepath.Join(folder, "profiles", index.ActiveProfileID)
	}
	if _, err := os.Stat(filepath.Join(folder, "profile-state.db")); err == nil {
		// 新版以資料庫為準，旁邊的 JSON 可能是舊值。
		return nil, errors.New("此版本的偏好存在 ORCA 資料庫，未讀取，請由本人清單補充")
	}
	var state struct{ Settings map[string]any }
	if err := readJSON(filepath.Join(folder, "orca-data.json"), &state); err != nil {
		return nil, err
	}
	var items []Item
	for _, name := range orcaSettings {
		switch value := state.Settings[name].(type) {
		case string, bool, float64:
			if value != "" {
				items = append(items, Item{ID: name, Kind: "orca", Value: fmt.Sprint(value)})
			}
		}
	}
	return items, nil
}

func readJSON(path string, value any) error {
	data, err := memory.ReadRegular(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(bytes.TrimPrefix(data, []byte("\ufeff")), value)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// kindHints 依序比對，只作為建議，使用者確認時可修改。
var kindHints = []struct {
	kind    string
	pattern *regexp.Regexp
}{
	{"ai", regexp.MustCompile(`(?i)claude|codex|chatgpt|gemini|antigravity|copilot|ollama|opencode|aider|cursor|lm.?studio|^agy$`)},
	{"browser", regexp.MustCompile(`(?i)chrome|chromium|firefox|brave|vivaldi|\bopera\b|microsoft[ .-]edge$|ego.?lite`)},
	{"git", regexp.MustCompile(`(?i)^(git|git-lfs|gh|git\.git|github\.(cli|gitlfs)|tortoisegit.*)$`)},
	{"terminal", regexp.MustCompile(`(?i)windowsterminal|windows terminal|wezterm|alacritty|kitty|iterm|mobaxterm|starship|oh-my-posh|^(tmux|zsh|fish|pwsh)$|microsoft\.powershell`)},
	{"language", regexp.MustCompile(`(?i)^(go|golang.*|node|nodejs|node\.js|python\d*|rustc?|rustup|java|openjdk.*|dotnet.*|ruby|php|deno|bun)$|^(openjs\.nodejs|python\.python|golang\.go|rustlang\.|microsoft\.openjdk)`)},
}

func suggestKind(name, fallback string) string {
	for _, hint := range kindHints {
		if hint.pattern.MatchString(name) {
			return hint.kind
		}
	}
	return fallback
}
