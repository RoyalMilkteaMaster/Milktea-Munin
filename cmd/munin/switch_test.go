package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// withGit 執行命令，它每次呼叫 git 以前先執行 before。
func withGit(t *testing.T, before string, args ...string) (int, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("替身是 shell 腳本")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	stub, path := filepath.Join(t.TempDir(), "git"), os.Getenv("PATH")
	write(t, stub, "#!/bin/sh\n"+before+"\nexec '"+git+"' \"$@\"\n")
	if err := os.Chmod(stub, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(stub)+string(os.PathListSeparator)+path)
	defer t.Setenv("PATH", path)
	return call(args...)
}

// switchDuring 執行命令，並在它取得授權、辨識專案而呼叫 git 時，把本機設定換成 config。
// 替身在命令讀取設定之後才執行，因此切換的時機固定，不依賴時間。
func switchDuring(t *testing.T, home, config string, args ...string) (int, string) {
	t.Helper()
	next, current := filepath.Join(t.TempDir(), "next"), filepath.Join(home, ".munin", "config.json")
	write(t, next, config)
	code, out := withGit(t, "[ ! -e '"+next+"' ] || mv '"+next+"' '"+current+"'", args...)
	if _, err := os.Stat(next); err == nil {
		t.Fatalf("munin %v 沒有在辨識專案時切換", args)
	}
	return code, out
}

// 授權、專案辨識與讀取的內容須屬於同一個記憶庫，途中改接另一個時不能以舊的授權讀取新的內容。
func TestLibrarySwitchedDuringCommand(t *testing.T) {
	home, _ := settingsUser(t)
	config := filepath.Join(home, ".munin", "config.json")
	record := filepath.Join(home, ".munin", "notices.json")
	connectTo := func(name string) string {
		os.Remove(config) // 已接入時不能直接改接，這裡代表使用者另行處理
		memoryInit(t, exitOK, "--data-root", filepath.Join(home, name), "--confirm")
		return filepath.Join(home, name)
	}
	first := connectTo("記憶庫甲")
	remember(t, exitOK, preference("甲庫偏好", "甲庫正文。")...)

	// 乙庫有全域的待確認內容，以及與工作目錄同名、已隔離的專案。
	second := connectTo("記憶庫乙")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", newProject(t, filepath.Join(home, "原處", "同名"), "同名"), "--summary", "合成專案"))
	candidate(t, "乙庫主題", "global")
	remember(t, exitOK, preference("乙庫偏好", "乙庫正文。")...)
	munin(t, exitOK, "memory-access", "--limit", "project:"+id+"=isolated")
	setB := readFile(t, config)
	setA := strings.Replace(setB, second, first, 1) // 只有記憶庫位置不同
	if setA == setB {
		t.Fatal("兩份設定相同")
	}
	work := newProject(t, filepath.Join(home, "別處", "同名"), "同名")
	gitIn(t, work, "init", "-q")
	t.Chdir(work)

	commands := []string{"memory-pending", "settings", "notices", "memory-read", "memory-policy", "project-show"}
	write(t, config, setB)
	for _, name := range commands {
		_, out := call(name, "--project", "none")
		if name == "project-show" {
			_, out = call(name)
		}
		wantLacks(t, out, "乙庫", "待決：記憶")
	}
	for _, name := range commands {
		t.Run(name, func(t *testing.T) {
			write(t, config, setA)
			os.Remove(record)
			args := []string{name}
			if name != "project-show" {
				args = append(args, "--project", "none")
			}
			code, out := switchDuring(t, home, setB, args...)
			wantLacks(t, out, "乙庫", "記憶庫乙", "待決：記憶", id)
			if _, err := os.Stat(record); err == nil {
				t.Errorf("記下已告知：%s", readFile(t, record))
			}
			switch name {
			case "memory-pending": // 整個命令使用取得授權時的記憶庫
				if wantContains(t, out, "待確認：0 項"); code != exitOK {
					t.Errorf("結束碼 %d", code)
				}
			case "memory-read":
				if wantContains(t, out, "甲庫正文"); code != exitOK {
					t.Errorf("結束碼 %d", code)
				}
			case "project-show":
				if wantContains(t, out, "尚未登記"); code != exitOK {
					t.Errorf("結束碼 %d", code)
				}
			case "settings", "notices": // 提供其他模組的狀態以前再核對一次，因此停止
				if wantContains(t, out, "已改變，請重新執行"); code != exitFailed {
					t.Errorf("結束碼 %d，預期 %d", code, exitFailed)
				}
			}
		})
	}

	// 只收緊授權、記憶庫不變時，同樣不提供結果。
	tightened := strings.Replace(setA, `"access_limits": {`, `"access_limits": {"ai:codex": "isolated",`, 1)
	if tightened == setA {
		t.Fatal("沒有收緊授權")
	}
	for _, name := range []string{"settings", "notices"} {
		write(t, config, setA)
		os.Remove(record)
		code, out := switchDuring(t, home, tightened, name, "--ai", "codex", "--project", "none")
		if wantContains(t, out, "已改變，請重新執行"); code != exitFailed {
			t.Errorf("%s 結束碼 %d，預期 %d", name, code, exitFailed)
		}
		if _, err := os.Stat(record); err == nil {
			t.Errorf("%s 停止後記下已告知：%s", name, readFile(t, record))
		}
	}

	// 寫入時以舊的授權都不能變更乙庫。memory-write 的授權與寫入都屬於甲庫，等同在切換以前完成，其他命令停止。
	for _, args := range [][]string{
		append([]string{"memory-write", "--project", "none"}, preference("新偏好", "新正文。")...),
		{"memory-policy", "--project", "none", "--strategy", "manual", "--layer", "global"},
		{"settings", "--project", "none", "--set", "write_density=full"},
		{"project-update", "--new", "--progress", "新進度"},
	} {
		write(t, config, setA)
		before := [2]map[string]string{snapshot(t, first), snapshot(t, second)}
		want := exitFailed
		if args[0] == "memory-write" {
			want = exitOK
		}
		if code, out := switchDuring(t, home, setB, args...); code != want || strings.Contains(out, "乙庫") {
			t.Errorf("munin %v 結束碼 %d，預期 %d\n%s", args, code, want, out)
		}
		if want == exitFailed {
			wantSame(t, before[0], snapshot(t, first))
		}
		wantSame(t, before[1], snapshot(t, second))
	}
}

// 辨識專案要走訪完整的 Git 歷史，沿用同一份授權的命令只做一次。
func TestCommandsIdentifyTheProjectOnce(t *testing.T) {
	home, _ := settingsUser(t)
	memoryInit(t, exitOK)
	candidate(t, "合成主題", "global")
	work := newProject(t, filepath.Join(home, "未登記"), "未登記")
	gitIn(t, work, "init", "-q")
	t.Chdir(work)
	for _, name := range []string{"settings", "notices", "memory-pending", "memory-read", "memory-policy", "project-show"} {
		log := filepath.Join(t.TempDir(), "log")
		write(t, log, "")
		if code, out := withGit(t, `echo "$*" >> '`+log+`'`, name); code != exitOK {
			t.Fatalf("%s 結束碼 %d\n%s", name, code, out)
		}
		if n := strings.Count(readFile(t, log), "rev-list"); n != 1 {
			t.Errorf("%s 走訪 %d 次 Git 歷史，預期 1 次", name, n)
		}
	}
}
