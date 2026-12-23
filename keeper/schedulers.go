package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	orcaName = "orca"
	// 每小時只做一次本機檢查。自訂間隔最短一小時，因此不需要更密。
	hourly = "17 * * * *"
)

// Entry 是要登記的唯一排程項目。
type Entry struct {
	ID        string   // 設備識別，用來找出自己的項目
	Command   []string // 每小時執行的命令，使用 ORCA 時作為預檢
	Agent     string
	Workspace string // ORCA 工作區選擇器
	Prompt    string // 預檢通過後由 ORCA 交給 AI
}

// Scheduler 是排程登記的接縫。
type Scheduler interface {
	Name() string
	Available(Entry) error             // 不可用時說明原因
	Install(Entry) error               // 建立或更新，同一 ID 只保留一個項目
	Remove(id string) error            // 沒有該項目時不視為錯誤
	Installed(id string) (bool, error) // 查詢實際狀態
}

// SystemSchedulers 依優先順序回傳這個作業系統可用的排程方式。
func SystemSchedulers() []Scheduler {
	if runtime.GOOS == "windows" {
		return []Scheduler{orca{}, schtasks{}}
	}
	return []Scheduler{orca{}, crontab{}, systemd{}}
}

// output 執行排程工具並回傳標準輸出，錯誤包含工具的說明。
func output(stdin, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C") // crontab 依語系翻譯訊息
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		err = fmt.Errorf("%w：%s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return string(out), err
}

var plainArg = map[bool]*regexp.Regexp{
	false: regexp.MustCompile(`^[A-Za-z0-9_@+=:,./-]+$`),
	true:  regexp.MustCompile(`^[A-Za-z0-9_@+=:,./\\-]+$`),
}

// quoteCommand 組成該作業系統命令列可直接執行的一行，只在必要時加引號。
func quoteCommand(goos string, args []string) string {
	windows := goos == "windows"
	quoted := make([]string, len(args))
	for i, arg := range args {
		switch {
		case plainArg[windows].MatchString(arg):
			quoted[i] = arg
		case windows: // 路徑不可能含雙引號
			quoted[i] = `"` + arg + `"`
		default:
			quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}
	}
	return strings.Join(quoted, " ")
}

// orca 以 ORCA automations 喚醒。預檢沒有回報待判斷工作時，ORCA 不會啟動 AI。
type orca struct{}

func (orca) Name() string { return orcaName }

func (orca) run(args ...string) (string, error) {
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
	return output("", program, append([]string{"automations"}, args...)...)
}

func entryTitle(id string) string { return "Munin Keeper " + id }

// find 回傳名稱相符的自動化識別。
func (o orca) find(id string) ([]string, error) {
	out, err := o.run("list", "--json")
	if err != nil {
		return nil, err
	}
	var reply struct {
		Result struct {
			Automations *[]struct{ ID, Name string }
		}
	}
	if err := json.Unmarshal([]byte(out), &reply); err != nil || reply.Result.Automations == nil {
		return nil, errors.New("無法解讀 ORCA 的自動化清單")
	}
	var ids []string
	for _, a := range *reply.Result.Automations {
		if a.ID == "" || a.Name == "" {
			return nil, errors.New("ORCA 的自動化清單缺少識別或名稱，無法確認是否已登記")
		}
		if a.Name == entryTitle(id) {
			ids = append(ids, a.ID)
		}
	}
	return ids, nil
}

func (o orca) Available(e Entry) error {
	if e.Agent == "" || e.Workspace == "" {
		return errors.New("需要指定 AI 與 ORCA 工作區")
	}
	_, err := o.find(e.ID)
	return err
}

func (o orca) Install(e Entry) error {
	ids, err := o.find(e.ID)
	if err != nil {
		return err
	}
	args := []string{"create"}
	if len(ids) > 0 {
		args = []string{"edit", ids[0], "--enabled"}
	}
	if _, err := o.run(append(args, "--name", entryTitle(e.ID), "--trigger", hourly, "--precheck", quoteCommand(runtime.GOOS, e.Command),
		"--precheck-timeout", "300", "--prompt", e.Prompt, "--provider", e.Agent, "--workspace", e.Workspace, "--json")...); err != nil {
		return err
	}
	for _, extra := range ids[min(1, len(ids)):] {
		if _, err := o.run("remove", extra, "--json"); err != nil {
			return err
		}
	}
	return nil
}

func (o orca) Remove(id string) error {
	ids, err := o.find(id)
	for _, found := range ids {
		if _, removeErr := o.run("remove", found, "--json"); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
	}
	return err
}

func (o orca) Installed(id string) (bool, error) {
	ids, err := o.find(id)
	return len(ids) > 0, err
}

// crontab 只增減自己標記的一行。
type crontab struct{}

func (crontab) Name() string { return "crontab" }

func cronMark(id string) string { return "# munin-keeper " + id }

func (crontab) read() (string, error) {
	table, err := output("", "crontab", "-l")
	if err != nil && strings.Contains(err.Error(), "no crontab for") {
		return "", nil
	}
	return table, err
}

func (c crontab) Available(Entry) error {
	_, err := c.read()
	return err
}

// rewrite 以 line 取代自己的項目，空字串表示移除。
func (c crontab) rewrite(id, line string) error {
	table, err := c.read()
	if err != nil {
		return err
	}
	var kept strings.Builder
	for l := range strings.Lines(table) {
		if !strings.HasSuffix(strings.TrimSpace(l), cronMark(id)) {
			kept.WriteString(l)
		}
	}
	next := kept.String()
	if line != "" {
		if next != "" && !strings.HasSuffix(next, "\n") {
			next += "\n"
		}
		next += line + "\n"
	}
	if next == table {
		return nil
	}
	_, err = output(next, "crontab", "-")
	return err
}

func (c crontab) Install(e Entry) error {
	command := quoteCommand("", e.Command)
	if strings.ContainsAny(command, "\r\n") {
		return errors.New("路徑含換行，無法登記")
	}
	// cron 將未跳脫的 % 視為換行。輸出導向空裝置，避免每小時寄信。
	command = strings.ReplaceAll(command, "%", `\%`)
	return c.rewrite(e.ID, hourly+" "+command+" >/dev/null 2>&1 "+cronMark(e.ID))
}

func (c crontab) Remove(id string) error { return c.rewrite(id, "") }

func (c crontab) Installed(id string) (bool, error) {
	table, err := c.read()
	return strings.Contains(table, cronMark(id)), err
}

// systemd 使用目前使用者的計時器，不需要管理員權限。
type systemd struct{}

func (systemd) Name() string { return "systemd" }

func (systemd) unit(id string) (dir, name string, err error) {
	config, err := os.UserConfigDir()
	return filepath.Join(config, "systemd", "user"), "munin-keeper-" + id, err
}

func (systemd) Available(Entry) error {
	_, err := output("", "systemctl", "--user", "show-environment")
	return err
}

func (s systemd) Install(e Entry) error {
	dir, name, err := s.unit(e.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	command := make([]string, len(e.Command))
	for i, arg := range e.Command {
		if strings.ContainsAny(arg, "\r\n") {
			return errors.New("路徑含換行，無法登記")
		}
		command[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(arg) + `"`
	}
	for suffix, content := range map[string]string{
		".service": "[Unit]\nDescription=Munin Keeper\n\n[Service]\nType=oneshot\nExecStart=" + strings.Join(command, " ") + "\n",
		".timer":   "[Unit]\nDescription=Munin Keeper\n\n[Timer]\nOnCalendar=*-*-* *:17:00\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name+suffix), []byte(content), 0o600); err != nil {
			return err
		}
	}
	if _, err := output("", "systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	_, err = output("", "systemctl", "--user", "enable", "--now", name+".timer")
	return err
}

func (s systemd) Remove(id string) error {
	dir, name, err := s.unit(id)
	if err != nil {
		return err
	}
	timer := filepath.Join(dir, name+".timer")
	if _, err := os.Stat(timer); os.IsNotExist(err) {
		return nil
	}
	if _, err := output("", "systemctl", "--user", "disable", "--now", name+".timer"); err != nil {
		return err
	}
	if err := errors.Join(os.Remove(filepath.Join(dir, name+".service")), os.Remove(timer)); err != nil {
		return err
	}
	_, err = output("", "systemctl", "--user", "daemon-reload")
	return err
}

func (s systemd) Installed(id string) (bool, error) {
	_, name, err := s.unit(id)
	if err != nil {
		return false, err
	}
	_, err = output("", "systemctl", "--user", "is-enabled", name+".timer")
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return false, nil
	}
	return err == nil, err
}

// schtasks 使用 Windows 工作排程器，只在使用者登入時執行。
type schtasks struct{}

func (schtasks) Name() string { return "schtasks" }

func (schtasks) Available(e Entry) error {
	if n := len(utf16.Encode([]rune(quoteCommand("windows", e.Command)))); n > 261 {
		return fmt.Errorf("命令長 %d 字元，超過工作排程器的 261 字元上限", n)
	}
	_, err := exec.LookPath("schtasks")
	return err
}

func (schtasks) Install(e Entry) error {
	_, err := output("", "schtasks", "/Create", "/TN", entryTitle(e.ID), "/SC", "HOURLY", "/TR", quoteCommand("windows", e.Command), "/F")
	return err
}

func (s schtasks) Remove(id string) error {
	if found, err := s.Installed(id); err != nil || !found {
		return err
	}
	_, err := output("", "schtasks", "/Delete", "/TN", entryTitle(id), "/F")
	return err
}

func (schtasks) Installed(id string) (bool, error) {
	_, err := output("", "schtasks", "/Query", "/TN", entryTitle(id))
	var exit *exec.ExitError
	if errors.As(err, &exit) { // 查無項目與其他失敗使用相同結束碼
		return false, nil
	}
	return err == nil, err
}
