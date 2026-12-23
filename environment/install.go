package environment

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Runner 是安裝、設定與登入的接縫。terminal 為 true 時連接使用者的終端機並等到指令結束，登入的回呼才能完成。
type Runner func(ctx context.Context, environment string, command []string, terminal bool) error

// ErrIncompatible 表示安裝工具回報這台電腦不相容。
var ErrIncompatible = errors.New("安裝工具回報與這台電腦不相容")

const (
	installTimeout = 30 * time.Minute
	statusTimeout  = 30 * time.Second
	checkTimeout   = time.Minute
)

// RunCommand 在指定環境執行指令。在 WSL 中經由 PowerShell 操作 Windows。不使用 sudo，也不代為同意授權條款。
func RunCommand(ctx context.Context, environment string, command []string, terminal bool) error {
	var cmd *exec.Cmd
	if environment == "windows" {
		if slices.ContainsFunc(command, func(arg string) bool { return strings.ContainsAny(arg, "'\"‘’‚‛") }) {
			return errors.New("參數含引號，未執行")
		}
		// -1978335216 是 winget 的「沒有適用的安裝程式」。WSL 只看得到結束碼的低 8 位元，因此改用固定值。
		var err error
		if cmd, err = powershellCommand(ctx, fmt.Sprintf(
			`$tool = Get-Command '%s' -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1; if (-not $tool) { exit 127 }; & $tool.Source '%s'; if ($LASTEXITCODE -eq -1978335216) { exit 126 }; if ($LASTEXITCODE -ne 0) { exit 1 }`,
			command[0], strings.Join(command[1:], "' '"))); err != nil {
			return err
		}
	} else {
		path, err := exec.LookPath(command[0])
		if err != nil || mountedWindows.MatchString(path) {
			return fmt.Errorf("%s：%w", command[0], errAbsent)
		}
		cmd = exec.CommandContext(ctx, path, command[1:]...)
		if home, err := os.UserHomeDir(); err == nil {
			cmd.Dir = home // 不受目前專案的設定檔影響
		}
	}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if terminal {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	}
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return errors.New("執行逾時或已中斷")
	case !errors.As(err, &exit):
		return err
	case environment == "windows" && exit.ExitCode() == 127:
		return fmt.Errorf("%s：%w", command[0], errAbsent)
	case environment == "windows" && exit.ExitCode() == 126, bytes.Contains(output.Bytes(), []byte("EBADPLATFORM")):
		return ErrIncompatible
	}
	// 輸出可能含路徑或帳號，只回報結束碼。
	return fmt.Errorf("執行失敗，結束碼 %d", exit.ExitCode())
}

var (
	plainName    = regexp.MustCompile(`^(@[A-Za-z0-9][\w.-]*/)?[A-Za-z0-9][\w.+-]*$`)
	gitName      = regexp.MustCompile(gitConfigArgs[len(gitConfigArgs)-1])
	settingValue = regexp.MustCompile(`^[\w.][\w.:-]*$`)
	unixLike     = []string{"wsl", "linux", "macos"}
)

// managers 是各安裝來源支援的環境。
var managers = map[string][]string{
	"apt": {"wsl", "linux"}, "snap": {"wsl", "linux"}, "flatpak": {"wsl", "linux"},
	"brew": unixLike, "cask": {"macos"}, "pipx": unixLike,
	"npm": environments, "pip": environments, "uv": environments, "cargo": environments,
	"winget": {"windows"},
}

// installCommand 組成安裝或更新一個套件的指令。problem 不為空字串時不能自動安裝。
func installCommand(environment, target, version string, upgrade bool) (command []string, problem string) {
	source, name, _ := strings.Cut(target, ":")
	if !plainName.MatchString(name) {
		return nil, "套件名稱無法直接安裝，請依來源的說明處理"
	}
	choose := func(install, update string) string {
		if upgrade {
			return update
		}
		return install
	}
	constraints := clauses(version)
	pinned := slices.ContainsFunc(constraints, func(c clause) bool { return c.op[0] != '>' })
	if pinned && !slices.Contains([]string{"npm", "pip", "uv", "cargo"}, source) && !(source == "pipx" && !upgrade) {
		return nil, source + " 只能安裝最新版，請自行安裝符合條件的版本"
	}
	python := func() string {
		var parts []string
		for _, c := range constraints {
			if c.op == "=" {
				c.op, c.version = "==", c.version+".*"
			}
			parts = append(parts, c.op+c.version)
		}
		return name + strings.Join(parts, ",")
	}
	switch source {
	case "apt":
		return []string{"sudo", "apt-get", "install", "-y", name}, ""
	case "snap":
		return []string{"sudo", "snap", choose("install", "refresh"), name}, ""
	case "flatpak":
		if upgrade {
			return []string{"flatpak", "update", "--user", "--noninteractive", name}, ""
		}
		return []string{"flatpak", "install", "--user", "--noninteractive", "flathub", name}, ""
	case "brew":
		return []string{"brew", choose("install", "upgrade"), name}, ""
	case "cask":
		return []string{"brew", choose("install", "upgrade"), "--cask", name}, ""
	case "npm":
		// 運算子後的空格讓參數在 Windows 會被加上引號，否則 npm 的批次檔會把 > 當成重新導向。
		separator := "@"
		for _, c := range constraints {
			name += separator + c.op + " " + c.exact()
			separator = " "
		}
		return []string{"npm", "install", "-g", name}, ""
	case "pip":
		command = []string{"pip3", "install", "--user"}
		if environment == "windows" {
			command = []string{"pip", "install"}
		}
		if upgrade {
			command = append(command, "--upgrade")
		}
		return append(command, python()), ""
	case "pipx":
		if upgrade {
			return []string{"pipx", "upgrade", name}, ""
		}
		return []string{"pipx", "install", python()}, ""
	case "uv":
		return []string{"uv", "tool", "install", python()}, ""
	case "cargo":
		command = []string{"cargo", "install", name}
		var parts []string
		for _, c := range constraints {
			parts = append(parts, c.op+c.exact())
		}
		if parts != nil {
			command = append(command, "--version", strings.Join(parts, ","))
		}
		return command, ""
	case "winget":
		return []string{"winget", choose("install", "upgrade"), "--id", name, "--exact", "--disable-interactivity"}, ""
	}
	return nil, "沒有自動安裝方式"
}

// checkCommand 是確認前可執行的唯讀查詢，用來驗證來源有這個套件。
// hardware 為 true 表示查詢也會依這台電腦的處理器架構判斷。pip、pipx、uv、cargo 沒有可靠的唯讀查詢。
func checkCommand(target string, install []string) (command []string, hardware bool) {
	source, name, _ := strings.Cut(target, ":")
	switch source {
	case "npm":
		return append(slices.Clone(install), "--dry-run"), true
	case "apt":
		return []string{"apt-get", "install", "-s", name}, true
	case "flatpak":
		return []string{"flatpak", "remote-info", "--user", "flathub", name}, true
	case "snap":
		return []string{"snap", "info", name}, false
	case "brew":
		return []string{"brew", "info", "--formula", name}, false
	case "cask":
		return []string{"brew", "info", "--cask", name}, false
	case "winget":
		return []string{"winget", "show", "--id", name, "--exact", "--disable-interactivity"}, false
	}
	return nil, false
}

type clause struct{ op, version string }

var shortVersion = regexp.MustCompile(`^\d+(\.\d+)?$`)

// exact 補足三段。npm 與 cargo 會把 <=1.2 解讀成包含 1.2.9，與 checkVersion 不同。
func (c clause) exact() string {
	if c.op != "<=" && c.op != ">" || !shortVersion.MatchString(c.version) {
		return c.version
	}
	return c.version + strings.Repeat(".0", 2-strings.Count(c.version, "."))
}

var clausePattern = regexp.MustCompile(`(>=|<=|>|<|=)\s*([\w.+-]+)`)

func clauses(condition string) (list []clause) {
	for _, m := range clausePattern.FindAllStringSubmatch(condition, -1) {
		list = append(list, clause{m[1], m[2]})
	}
	return list
}

// leadingVersion 略過 apt 的 epoch，取開頭的數字部分。
// shortcut: 不分辨預覽版，2.0-beta 視為 2.0，需要分辨時改用完整的版本比較。
var leadingVersion = regexp.MustCompile(`^(?:\d+:)?v?(\d+(?:\.\d+)*)`)

func numbers(version string) []string {
	m := leadingVersion.FindStringSubmatch(version)
	if m == nil {
		return nil
	}
	parts := strings.Split(m[1], ".")
	for i := range parts {
		parts[i] = strings.TrimLeft(parts[i], "0")
	}
	return parts
}

// compareVersions 逐段比較數字，缺少的部分視為 0。
func compareVersions(a, b []string) int {
	for i := range max(len(a), len(b)) {
		x, y := "", ""
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if len(x) != len(y) {
			return len(x) - len(y)
		}
		if c := strings.Compare(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// checkVersion 判斷已安裝版本是否符合條件。known 為 false 表示無法判斷，tooNew 表示要降版才會符合。
func checkVersion(installed, condition string) (ok, known, tooNew bool) {
	if condition == "" {
		return true, true, false
	}
	have := numbers(installed)
	if have == nil {
		return false, false, false
	}
	ok = true
	for _, c := range clauses(condition) {
		want := numbers(c.version)
		order := compareVersions(have, want)
		switch c.op {
		case ">=":
			ok = ok && order >= 0
		case ">":
			ok = ok && order > 0
		case "<=":
			ok, tooNew = ok && order <= 0, tooNew || order > 0
		case "<":
			ok, tooNew = ok && order < 0, tooNew || order >= 0
		case "=": // =1.2 涵蓋 1.2.x
			order = compareVersions(have[:min(len(have), len(want))], want)
			ok, tooNew = ok && order == 0, tooNew || order > 0
		}
	}
	return ok, true, tooNew
}

// login 是需要登入的命令列工具。官方指令會自行開啟登入頁並等待回呼，憑證由官方工具保存。
type login struct {
	command       string
	packages      []string
	status, start []string
}

var logins = []login{
	{"claude", []string{"npm:@anthropic-ai/claude-code", "winget:Anthropic.ClaudeCode", "cask:claude-code"}, []string{"auth", "status"}, []string{"auth", "login"}},
	{"codex", []string{"npm:@openai/codex", "winget:OpenAI.Codex", "cask:codex"}, []string{"login", "status"}, []string{"login"}},
	{"gh", []string{"apt:gh", "snap:gh", "brew:gh", "winget:GitHub.cli"}, []string{"auth", "status"}, []string{"auth", "login", "--web"}},
}

func loginFor(r Requirement) *login {
	for i, l := range logins {
		if slices.ContainsFunc(r.refs(), func(ref string) bool { return ref == "command:"+l.command || slices.Contains(l.packages, ref) }) {
			return &logins[i]
		}
	}
	return nil
}
