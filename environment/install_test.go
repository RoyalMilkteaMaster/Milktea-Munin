package environment

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCheckVersion(t *testing.T) {
	for _, c := range []struct {
		installed, condition string
		ok, known, tooNew    bool
	}{
		{"", "", true, true, false},
		{"1.10.0", ">=1.9", true, true, false},
		{"1:2.43.0-1ubuntu7", ">=2.43", true, true, false},
		{"v14.1", ">=14.1.0", true, true, false},
		{"1.2.9", "=1.2", true, true, false},
		{"1.20", "=1.2", false, true, true},
		{"1.2", "=1.2.3", false, true, false},
		{"2.0", ">=1.2,<2", false, true, true},
		{"1.1", ">=1.2, <2", false, true, false},
		{"20240101123456789012345", ">20240101123456789012344", true, true, false},
		{"3.1", "<=3.0.9", false, true, true},
		{"latest", ">=1", false, false, false},
	} {
		ok, known, tooNew := checkVersion(c.installed, c.condition)
		if ok != c.ok || known != c.known || tooNew != c.tooNew {
			t.Errorf("%q 對 %q：符合 %v、可判斷 %v、需降版 %v", c.installed, c.condition, ok, known, tooNew)
		}
	}
}

// B4：交給各工具的條件與 checkVersion 的解讀一致，段數不足時不包含後續修訂版。
func TestInstallConditionsMatchCheckVersion(t *testing.T) {
	for target, want := range map[string]string{
		"npm:x":   "npm install -g x@> 1.0.0 <= 1.2.0",
		"cargo:x": "cargo install x --version >1.0.0,<=1.2.0",
		"pip:x":   "pip3 install --user x>1,<=1.2",
	} {
		command, problem := installCommand("wsl", target, ">1,<=1.2", false)
		if got := strings.Join(command, " "); got != want || problem != "" {
			t.Errorf("%s：%s %s", target, got, problem)
		}
	}
	if ok, _, _ := checkVersion("1.2.9", "<=1.2"); ok {
		t.Error("1.2.9 不應符合 <=1.2")
	}
}

// 正式執行接縫只對合成的程式執行，驗證參數、工作目錄與結果分類。
func TestRunCommand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("以 Linux 指令模擬 WSL")
	}
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	record := filepath.Join(home, "record")
	fake := func(name, body string) {
		put(t, filepath.Join(bin, name), "#!/bin/sh\nprintf '%s|' \"$PWD\" \"$@\" > '"+record+"'\n"+body+"\n")
		if err := os.Chmod(filepath.Join(bin, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	result := func(environment string, command ...string) (string, error) {
		os.Remove(record)
		err := RunCommand(context.Background(), environment, command, false)
		data, _ := os.ReadFile(record)
		return string(data), err
	}

	fake("npm", "")
	if got, err := result("wsl", "npm", "install", "-g", "x@>= 2 < 3"); err != nil || got != home+"|install|-g|x@>= 2 < 3|" {
		t.Fatalf("%q %v", got, err)
	}
	fake("npm", "echo 'npm error code EBADPLATFORM' >&2; exit 1")
	if _, err := result("wsl", "npm", "install"); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("應辨識為不相容：%v", err)
	}
	fake("npm", "echo /home/synthetic/token; exit 7")
	if _, err := result("wsl", "npm", "install"); err == nil || !strings.Contains(err.Error(), "結束碼 7") || strings.Contains(err.Error(), "synthetic") {
		t.Fatalf("只應回報結束碼：%v", err)
	}
	if _, err := result("wsl", "uv", "tool"); !errors.Is(err, errAbsent) {
		t.Fatalf("應回報找不到工具：%v", err)
	}

	for code, want := range map[string]error{"0": nil, "126": ErrIncompatible, "127": errAbsent} {
		fake("powershell.exe", "exit "+code)
		got, err := result("windows", "winget", "install", "--id", "Synthetic.Editor")
		if !errors.Is(err, want) || !strings.Contains(got, "'winget'") || !strings.Contains(got, "'install' '--id' 'Synthetic.Editor'") {
			t.Fatalf("結束碼 %s：%v\n%s", code, err, got)
		}
	}
	if got, err := result("windows", "git", "’; exit"); err == nil || got != "" {
		t.Fatalf("含引號的參數不應執行：%q %v", got, err)
	}
}
