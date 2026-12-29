package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
)

// crashing 是只在這個測試編入執行檔的命令，先輸出再崩潰。前一個的輸出須經過遮蔽，後一個直接輸出。
const crashing = `package main

import (
	"fmt"
	"io"
)

func init() {
	for _, name := range []string{"memory-synthetic-crash", "synthetic-crash"} {
		commands[name] = command{"合成", func(_ []string, stdout, _ io.Writer) int {
			fmt.Fprintln(stdout, "崩潰以前的輸出")
			fmt.Fprintln(stdout, "password=Synth3tic-Before-Crash")
			panic("password=Synth3tic-In-Panic")
		}}
	}
}
`

// A14：程式崩潰時不能沿用 Go 的結束碼 2，它的意義是「輸入不符，未變更」。堆疊與 panic 的值沒有經過遮蔽，不輸出。
func TestCrashIsNotReportedAsUnchanged(t *testing.T) {
	dir := t.TempDir()
	extra, err := filepath.Abs("synthetic_crash.go")
	if err != nil {
		t.Fatal(err)
	}
	overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{extra: filepath.Join(dir, "crash.go")}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "crash.go"), crashing)
	write(t, filepath.Join(dir, "overlay.json"), string(overlay))
	exe := filepath.Join(dir, exeFile())
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-overlay="+filepath.Join(dir, "overlay.json"), "-ldflags", trap.Flags(), "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, name := range []string{"memory-synthetic-crash", "synthetic-crash"} {
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(exe, name)
		cmd.Env = []string{"HOME=" + dir, "USERPROFILE=" + dir}
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		cmd.Run()
		if code := cmd.ProcessState.ExitCode(); code != exitFailed {
			t.Errorf("%s：結束碼 %d，預期 %d", name, code, exitFailed)
		}
		wantContains(t, stdout.String(), "崩潰以前的輸出")
		if want := "程式發生未預期的錯誤，已中止。無法判斷是否已經變更，重做前先檢查目前的內容。\n"; stderr.String() != want {
			t.Errorf("%s：錯誤輸出應只有固定文字：\n%s", name, stderr.String())
		}
		if name == "memory-synthetic-crash" {
			wantLacks(t, stdout.String(), "Synth3tic")
		}
	}
}
