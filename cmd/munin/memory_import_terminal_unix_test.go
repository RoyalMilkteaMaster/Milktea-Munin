//go:build !windows

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// terminal 在新的偽終端機執行命令，回傳畫面上的文字與結束碼。原生 Windows 沒有對應的測試。
func terminal(t *testing.T, cmd *exec.Cmd) (string, int) {
	t.Helper()
	screen, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skip("這個環境不能建立偽終端機：", err)
	}
	defer screen.Close()
	control := func(request uintptr, value unsafe.Pointer) {
		if _, _, code := syscall.Syscall(syscall.SYS_IOCTL, screen.Fd(), request, uintptr(value)); code != 0 {
			t.Fatal(code)
		}
	}
	// syscall 只定義目前平台的常數，因此寫出數值。
	var name string
	if runtime.GOOS == "darwin" {
		var path [128]byte
		control(0x20007454, nil)                      // TIOCPTYGRANT
		control(0x20007452, nil)                      // TIOCPTYUNLK
		control(0x40807453, unsafe.Pointer(&path[0])) // TIOCPTYGNAME
		name, _, _ = strings.Cut(string(path[:]), "\x00")
	} else {
		var number, unlocked int32
		control(0x80045430, unsafe.Pointer(&number))   // TIOCGPTN
		control(0x40045431, unsafe.Pointer(&unlocked)) // TIOCSPTLCK
		name = fmt.Sprintf("/dev/pts/%d", number)
	}
	tty, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	err = cmd.Start()
	tty.Close()
	if err != nil {
		t.Fatal(err)
	}
	var shown bytes.Buffer
	shown.ReadFrom(screen) // 程式結束後以 EIO 或檔案結尾結束
	cmd.Wait()
	return strings.ReplaceAll(shown.String(), "\r\n", "\n"), cmd.ProcessState.ExitCode()
}

// A10：不替換任何函式，以編譯後的程式在偽終端機中執行。經管線執行時仍拒絕，也不顯示名稱。
func TestWhereWorksInARealTerminal(t *testing.T) {
	builds, err := buildMunin()
	if err != nil {
		t.Fatal(err)
	}
	f := newImport(t)
	var paths []string
	for _, name := range []string{"n.md", "密碼 筆記.md", "a b'$(false).md", "換\n行.md"} {
		path := f.path("source", "m", "memory", name)
		write(t, path, "- 先備份\n- 密碼 x\n")
		paths = append(paths, path)
	}
	allow(t, "claude-memory", f.path("source"))
	munin(t, exitOK, "memory-import")
	command := func(args ...string) *exec.Cmd {
		cmd := exec.Command(filepath.Join(builds, "v1.0.0"), args...)
		cmd.Dir, cmd.Env = f.home, []string{"HOME=" + f.home, "PATH=" + os.Getenv("PATH")}
		return cmd
	}
	listed, err := command("memory-import", "--hidden").Output()
	if err != nil {
		t.Fatal(err)
	}
	commands := whereCommand.FindAllStringSubmatch(string(listed), -1)
	if len(commands) != len(paths) {
		t.Fatalf("應有 %d 個命令：\n%s", len(paths), listed)
	}
	var shown string
	for _, m := range commands {
		out, code := terminal(t, command("memory-import", "--where", m[1]))
		if code != exitOK {
			t.Errorf("在終端機執行的結束碼是 %d：%s", code, out)
		}
		shown += out

		piped, err := command("memory-import", "--where", m[1]).CombinedOutput()
		if err == nil {
			t.Error("經管線執行時應拒絕")
		}
		wantContains(t, string(piped), "自己的終端機")
		wantLacks(t, string(piped), ".md", f.home)
	}
	for _, path := range paths {
		if strings.Contains(path, "\n") {
			path = fmt.Sprintf("%q", path)
		}
		wantContains(t, shown, path+"\n")
	}
	if out, code := terminal(t, command("memory-import", "--where", "0000000000000000")); code != exitUsage {
		t.Errorf("短碼不符時的結束碼是 %d：%s", code, out)
	}
}
