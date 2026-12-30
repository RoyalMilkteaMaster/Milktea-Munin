package keeper

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakePrograms 讓 PATH 只含替代程式，確保測試碰不到真實的排程。
func fakePrograms(t *testing.T, programs map[string]string) (dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("替代程式使用 sh")
	}
	dir = t.TempDir()
	for name, script := range programs {
		must(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nD='"+dir+"'\n"+script), 0o700))
	}
	t.Setenv("PATH", dir)
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("ORCA_CLI_COMMAND", "")
	return dir
}

// programAt 建立會記錄參數的替代 munin，路徑刻意含空白、引號與百分比。
func programAt(t *testing.T) (path, record string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), `it's 100% "合成"`)
	must(t, os.MkdirAll(dir, 0o700))
	path, record = filepath.Join(dir, "munin"), filepath.Join(t.TempDir(), "record")
	must(t, os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+record+"'\n"), 0o700))
	return path, record
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	must(t, err)
	return string(data)
}

func installed(t *testing.T, s Scheduler, id string, want bool) {
	t.Helper()
	if got, err := s.Installed(id); err != nil || got != want {
		t.Errorf("%s 已登記=%v %v，預期 %v", s.Name(), got, err, want)
	}
}

const testID = "d-0123456789abcdef"

const fakeCrontab = `
case "$1" in
-l) if [ -e "$D/table" ]; then /bin/cat "$D/table"; else echo "no crontab for user" >&2; exit 1; fi;;
-) echo write >> "$D/writes"; /bin/cat > "$D/table";;
esac
`

func TestCrontabKeepsOtherEntries(t *testing.T) {
	dir := fakePrograms(t, map[string]string{"crontab": fakeCrontab})
	program, record := programAt(t)
	entry := Entry{ID: testID, Command: []string{program, "keeper-run", "--runtime-root", "/a b/%c"}}
	table := filepath.Join(dir, "table")

	must(t, crontab{}.Available(entry))
	installed(t, crontab{}, testID, false)
	must(t, crontab{}.Install(entry))
	must(t, crontab{}.Remove(testID))
	if got := read(t, table); got != "" {
		t.Errorf("移除後殘留 %q", got)
	}

	own := "# 我的排程\nMAILTO=me\n\n5 4 * * * /usr/bin/true # munin-keeper d-other\n0 0 * * * echo 無結尾換行"
	must(t, os.WriteFile(table, []byte(own), 0o600))
	must(t, crontab{}.Install(entry))
	must(t, crontab{}.Install(entry))
	installed(t, crontab{}, testID, true)
	got := read(t, table)
	if !strings.HasPrefix(got, own+"\n") || strings.Count(got, testID) != 1 {
		t.Errorf("既有排程未保留或重複登記：\n%s", got)
	}
	if n := strings.Count(read(t, filepath.Join(dir, "writes")), "write"); n != 3 {
		t.Errorf("內容相同時不應改寫，實際寫入 %d 次", n)
	}

	// 依 cron 規則還原命令後實際執行，確認參數完整送達。
	line := strings.TrimSpace(strings.TrimPrefix(got, own))
	fields := strings.SplitN(line, " ", 6)
	if strings.Join(fields[:5], " ") != "17 * * * *" {
		t.Errorf("應每小時喚醒：%s", line)
	}
	must(t, exec.Command("/bin/sh", "-c", strings.ReplaceAll(fields[5], `\%`, "%")).Run())
	if args := read(t, record); args != "keeper-run\n--runtime-root\n/a b/%c\n" {
		t.Errorf("參數：%q", args)
	}

	must(t, crontab{}.Remove(testID))
	if got := read(t, table); got != own+"\n" {
		t.Errorf("移除後既有排程改變：%q", got)
	}
}

// 讀不到現有排程時不得寫入，否則會清掉使用者的排程。
func TestCrontabReadFailureWritesNothing(t *testing.T) {
	dir := fakePrograms(t, map[string]string{"crontab": `
[ "$1" = -l ] && { echo "permission denied" >&2; exit 1; }
echo write >> "$D/writes"`})
	entry := Entry{ID: testID, Command: []string{"munin"}}
	if (crontab{}).Available(entry) == nil || (crontab{}).Install(entry) == nil || (crontab{}).Remove(testID) == nil {
		t.Error("讀取失敗應回報")
	}
	if _, err := os.Stat(filepath.Join(dir, "writes")); err == nil {
		t.Error("讀取失敗後仍寫入排程")
	}
}

func TestSystemdTimer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd 只用於 Linux")
	}
	dir := fakePrograms(t, map[string]string{"systemctl": `
echo "$*" >> "$D/calls"
case "$*" in *is-enabled*) [ -e "$D/.config/systemd/user/munin-keeper-` + testID + `.timer" ];; esac`})
	entry := Entry{ID: testID, Command: []string{"/a b/munin", "keeper-run", `100% $HOME "x"`}}
	must(t, systemd{}.Available(entry))
	must(t, systemd{}.Remove(testID))
	must(t, systemd{}.Install(entry))
	must(t, systemd{}.Install(entry))
	installed(t, systemd{}, testID, true)
	units := filepath.Join(dir, ".config", "systemd", "user")
	service := read(t, filepath.Join(units, "munin-keeper-"+testID+".service"))
	if !strings.Contains(service, `ExecStart="/a b/munin" "keeper-run" "100%% $$HOME \"x\""`+"\n") {
		t.Errorf("服務內容：\n%s", service)
	}
	must(t, systemd{}.Remove(testID))
	installed(t, systemd{}, testID, false)
	if entries, _ := os.ReadDir(units); len(entries) != 0 {
		t.Errorf("殘留 %v", entries)
	}
	if calls := read(t, filepath.Join(dir, "calls")); !strings.Contains(calls, "--user enable --now munin-keeper-"+testID+".timer") ||
		!strings.Contains(calls, "--user disable --now munin-keeper-"+testID+".timer") {
		t.Errorf("呼叫：%s", calls)
	}
}

// 替代 ORCA 依官方文件的命令與旗標保存自動化。
const fakeOrca = `
echo "$*" >> "$D/calls"
case "$2" in
list) if [ -e "$D/list" ]; then /bin/cat "$D/list"; else echo '{"ok":true,"result":{"automations":[{"id":"other","name":"我的自動化"}]}}'; fi;;
create) for a in "$@"; do [ "$p" = --precheck ] && printf %s "$a" > "$D/precheck"; p=$a; done
  echo '{"ok":true,"result":{"automations":[{"id":"other","name":"我的自動化"},{"id":"a1","name":"Munin Keeper ` + testID + `"}]}}' > "$D/list";;
remove) /bin/rm "$D/list";;
esac
`

func TestOrcaAutomation(t *testing.T) {
	name := "orca-ide"
	if runtime.GOOS != "linux" {
		name = "orca"
	}
	dir := fakePrograms(t, map[string]string{name: fakeOrca})
	program, record := programAt(t)
	entry := Entry{ID: testID, Command: []string{program, "keeper-run", "--scheduler", "orca"}, Agent: "codex", Workspace: "active", Prompt: "提示"}
	calls := func(action string) (lines []string) {
		for _, line := range strings.Split(read(t, filepath.Join(dir, "calls")), "\n") {
			if strings.HasPrefix(line, "automations "+action) {
				lines = append(lines, line)
			}
		}
		return lines
	}

	for _, incomplete := range []Entry{{ID: testID, Agent: "codex"}, {ID: testID, Workspace: "active"}} {
		if (orca{}).Available(incomplete) == nil {
			t.Error("缺少 AI 或工作區時不應使用 ORCA")
		}
	}
	must(t, orca{}.Available(entry))
	installed(t, orca{}, testID, false)
	must(t, orca{}.Install(entry))
	installed(t, orca{}, testID, true)
	entry.Agent = "claude"
	must(t, orca{}.Install(entry))
	if n := len(calls("create")); n != 1 {
		t.Errorf("重複建立 %d 個自動化", n)
	}
	edits := calls("edit a1 ")
	if len(edits) != 1 || !strings.Contains(edits[0], "--provider claude") {
		t.Errorf("更換 AI：%v", edits)
	}
	if create := calls("create")[0]; !strings.Contains(create, "--provider codex") || !strings.Contains(create, "--workspace active") || !strings.Contains(create, "17 * * * *") {
		t.Errorf("建立：%s", create)
	}
	must(t, exec.Command("/bin/sh", "-c", read(t, filepath.Join(dir, "precheck"))).Run())
	if args := read(t, record); args != "keeper-run\n--scheduler\norca\n" {
		t.Errorf("預檢參數：%q", args)
	}
	must(t, orca{}.Remove(testID))
	must(t, orca{}.Remove(testID))
	if removes := calls("remove"); len(removes) != 1 || !strings.HasPrefix(removes[0], "automations remove a1") {
		t.Errorf("只應移除自己的自動化：%v", removes)
	}

	// 看不懂清單時不得建立，否則可能重複。
	for _, list := range []string{
		`{"ok":true}`,
		`{"ok":true,"result":{"automations":[{"id":"a1","title":"Munin Keeper ` + testID + `"}]}}`,
		`{"ok":true,"result":{"automations":[{"name":"Munin Keeper ` + testID + `"}]}}`,
	} {
		must(t, os.WriteFile(filepath.Join(dir, "list"), []byte(list), 0o600))
		if (orca{}).Install(entry) == nil || len(calls("create")) != 1 {
			t.Errorf("無法確認現況時仍建立自動化：%s", list)
		}
	}
}

// 不在 ORCA 終端機中執行時，沒有環境變數也不在 PATH，改用 ORCA 自己的安裝位置。
func TestOrcaInstalledInHome(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux 與 WSL 的安裝位置")
	}
	dir := fakePrograms(t, map[string]string{"orca": "echo reader > \"$D/reader\""})
	home := filepath.Join(dir, ".orca", "cli", "bin")
	must(t, os.MkdirAll(home, 0o700))
	must(t, os.WriteFile(filepath.Join(home, "orca"), []byte("#!/bin/sh\nD='"+dir+"'\n"+fakeOrca), 0o700))
	must(t, orca{}.Available(Entry{ID: testID, Agent: "codex", Workspace: "active"}))
	if _, err := os.Stat(filepath.Join(dir, "reader")); err == nil {
		t.Error("執行了 PATH 中的 orca，可能是螢幕閱讀器")
	}
}

func TestWindowsTask(t *testing.T) {
	dir := fakePrograms(t, map[string]string{"schtasks": `
case "$1" in
/Create) printf '%s\n' "$@" > "$D/task";;
/Query) [ -e "$D/task" ];;
/Delete) /bin/rm "$D/task";;
esac`})
	entry := Entry{ID: testID, Command: []string{`C:\Program Files\munin.exe`, "keeper-run"}}
	must(t, schtasks{}.Available(entry))
	must(t, schtasks{}.Install(entry))
	must(t, schtasks{}.Install(entry))
	installed(t, schtasks{}, testID, true)
	if got := read(t, filepath.Join(dir, "task")); !strings.Contains(got, "\"C:\\Program Files\\munin.exe\" keeper-run\n") || !strings.Contains(got, "/F\n") {
		t.Errorf("工作：%s", got)
	}
	must(t, schtasks{}.Remove(testID))
	must(t, schtasks{}.Remove(testID))
	installed(t, schtasks{}, testID, false)
	entry.Command = append(entry.Command, strings.Repeat("x", 300))
	if (schtasks{}).Available(entry) == nil {
		t.Error("超過長度上限應說明不可用")
	}
}

func TestNoSchedulerPrograms(t *testing.T) {
	fakePrograms(t, nil)
	for _, s := range []Scheduler{orca{}, crontab{}, systemd{}, schtasks{}} {
		if s.Available(Entry{ID: testID, Agent: "codex", Workspace: "active"}) == nil {
			t.Errorf("%s 不存在時應回報不可用", s.Name())
		}
	}
}
