package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"milktea-munin/memory"
)

// 專案乙隔離、由專案甲的對話執行時，封存、遺忘、復原與徹底刪除的成功、拒絕與失敗都不說出乙的識別、檔名、標題、正文與路徑。
// 乙與甲的內容互相關聯：相同的正文、同一個檔案、甲的條目要更新乙的一筆、損壞的復原紀錄，以及寫法不標準的範圍。
func TestLifecycleCommandsDoNotRevealAnIsolatedProject(t *testing.T) {
	const shared = "正式環境固定使用合成資料庫叢集。"
	f := newImport(t)
	munin(t, exitOK, "project-update", "--dir", f.b, "--seen", overviewOf(t, f, f.idB)[3], "--name", "機密乙案", "--progress", "乙案進度")
	save := func(kind, project, title string) []string {
		t.Helper()
		args := []string{"--basis", "requested", "--confirm", "--kind", kind, "--scope", "project:" + project, "--title", title, "--body", shared}
		if kind == "lesson" {
			args = append(args, "--level", "yellow", "--reason", title+"的原因")
		}
		out := remember(t, exitOK, args...)
		return []string{"--id", idOf(t, out), "--seen", versionOf(t, out)}
	}
	forgotten := save("lesson", f.idB, "乙已遺忘的教訓")
	lifecycle(t, exitOK, "memory-forget", forgotten)
	theirs := save("decision", f.idB, "乙的決策")
	save("daily", f.idB, "乙的摘要")
	mine, more := save("decision", f.idA, "甲的決策"), save("daily", f.idA, "甲的摘要")
	damagedMine, damagedTheirs := save("lesson", f.idA, "甲的教訓"), save("lesson", f.idB, "乙的另一個教訓")
	lifecycle(t, exitOK, "memory-forget", damagedMine)
	lifecycle(t, exitOK, "memory-forget", damagedTheirs)
	record := forgottenFile(f.library)
	text := readFile(t, record)
	for _, title := range []string{"甲的教訓", "乙的另一個教訓"} { // 內容改變後鑑別碼不符
		text = strings.Replace(text, "## "+title, "##  "+title, 1)
	}
	write(t, record, text)

	// 直接修改檔案的內容：乙的識別寫在甲的檔案、範圍寫錯，以及使用者的筆記。
	daily := filepath.Join(f.library, "daily", "2026-01-05.md")
	write(t, daily, readFile(t, daily)+"\n"+item(0xb1, "乙的錯字", "daily", `"projcet:`+f.idB+`"`, "active", "", shared)+
		item(0xb2, "乙的候選", "daily", `"project:`+f.idB+`"`, "pending", `,"replaces":"`+more[1]+`"`, shared)+
		"## 乙的筆記\nproject:"+f.idB+" "+shared+"\n")
	write(t, filepath.Join(f.library, "notes", f.idB+".md"), shared+"\n")
	munin(t, exitOK, "memory-access", "--limit", "project:"+f.idB+"=isolated")

	secrets := []string{f.idB, strings.TrimPrefix(f.idB, "p-"), f.b, "機密乙案", "乙案進度", "乙的", "乙已", "m-00000000000000b1", "m-00000000000000b2"}
	run := func(want int, args ...string) string {
		t.Helper()
		code, out := safely(append([]string{args[0], "--project", f.idA, "--ai", "codex", "--environment", "wsl"}, args[1:]...)...)
		t.Logf("munin %s：結束碼 %d\n%s", strings.Join(args, " "), code, out)
		if code != want {
			t.Errorf("munin %q 結束碼 %d，預期 %d", args, code, want)
		}
		for _, secret := range secrets {
			if strings.Contains(out, secret) {
				t.Errorf("munin %q 說出了 %q", args, secret)
			}
		}
		for _, id := range []string{forgotten[1], theirs[1], damagedTheirs[1]} { // 使用者輸入過的識別可以重複
			if !strings.Contains(strings.Join(args, " "), id) && strings.Contains(out, id) {
				t.Errorf("munin %q 說出了 %s", args, id)
			}
		}
		return out
	}
	unchanged := func(want int, args ...string) string {
		t.Helper()
		before := snapshot(t, f.home)
		out := run(want, args...)
		wantSame(t, before, snapshot(t, f.home))
		return out
	}
	// broken 讓記憶庫的檔案都不能寫入。
	broken := func(args ...string) {
		t.Helper()
		write := memory.BeforeWrite
		memory.BeforeWrite = func(path string, remove bool) error {
			if strings.HasPrefix(path, f.library) {
				return errors.New("模擬磁碟錯誤 " + path)
			}
			return nil
		}
		defer func() { memory.BeforeWrite = write }()
		unchanged(exitFailed, args...)
	}
	with := func(command string, target []string, more ...string) []string {
		return append(append([]string{command}, target...), more...)
	}

	// 乙的內容：每個命令都拒絕。
	unchanged(exitFailed, with("memory-archive", theirs, "--confirm")...)
	unchanged(exitFailed, with("memory-forget", theirs, "--confirm")...)
	unchanged(exitFailed, "memory-purge", "--id", theirs[1])
	unchanged(exitFailed, "memory-restore", "--id", forgotten[1])
	unchanged(exitFailed, "memory-purge", "--id", forgotten[1])
	for _, id := range []string{"m-00000000000000b1", "m-00000000000000b2"} {
		secrets = secrets[:len(secrets)-2]
		unchanged(exitFailed, "memory-forget", "--id", id, "--seen", "0", "--confirm")
		unchanged(exitFailed, "memory-archive", "--id", id, "--seen", "0", "--confirm")
		unchanged(exitFailed, "memory-purge", "--id", id)
		secrets = append(secrets, "m-00000000000000b1", "m-00000000000000b2")
	}

	// 甲的內容：失敗、所見版本不同，再成功。
	broken(with("memory-archive", mine, "--confirm")...)
	unchanged(exitNeedsConfirm, "memory-archive", "--id", mine[1], "--seen", "0", "--confirm")
	run(exitOK, with("memory-archive", mine, "--confirm")...)
	for _, e := range stored(t, f.library, "archived") {
		mine[3] = e.Version()
	}
	broken(with("memory-archive", mine, "--undo", "--confirm")...)
	run(exitOK, with("memory-archive", mine, "--undo", "--confirm")...)
	for _, e := range stored(t, f.library, "active") {
		if e.ID == mine[1] {
			mine[3] = e.Version()
		}
	}
	for _, target := range [][]string{mine, more} {
		broken(with("memory-forget", target, "--confirm")...)
		unchanged(exitNeedsConfirm, "memory-forget", "--id", target[1], "--seen", "0", "--confirm")
		out := run(exitOK, with("memory-forget", target, "--confirm")...)
		wantContains(t, out, "已停止使用")
		run(exitOK, "memory-restore")
		broken("memory-restore", "--id", target[1])
		run(exitOK, "memory-restore", "--id", target[1])
		out = unchanged(exitNeedsConfirm, "memory-purge", "--id", target[1])
		confirm := []string{"memory-purge", "--id", target[1], "--confirm", field(t, out, "範圍代碼：")}
		unchanged(exitNeedsConfirm, "memory-purge", "--id", target[1], "--confirm", "0000000000000000")
		broken(confirm...)
		run(exitOK, confirm...)
	}

	// 損壞的紀錄：甲的可以移除，乙的只有代號與「不允許」。
	out := run(exitOK, "memory-restore")
	codes := map[bool][]string{}
	for i, one := range batchesOf(t, snapshot(t, f.home)) {
		if strings.Contains(string(one), "##  ") {
			theirs := strings.Contains(string(one), f.idB)
			codes[theirs] = append(codes[theirs], fmt.Sprintf("%d-%s", i+1, shortSum(string(one))))
		}
	}
	if len(codes[true]) != 1 || len(codes[false]) != 1 {
		t.Fatalf("應有各一筆損壞的紀錄：%v", codes)
	}
	wantContains(t, out, codes[false][0])
	unchanged(exitFailed, "memory-purge", "--record", codes[true][0])
	out = unchanged(exitNeedsConfirm, "memory-purge", "--record", codes[false][0])
	run(exitOK, "memory-purge", "--record", codes[false][0], "--confirm", field(t, out, "範圍代碼："))
}

// 同一個檔案另有一個在紅燈目錄的名稱時，封存、遺忘與復原都以最嚴的等級要求本人確認。
func TestLifecycleUsesTheStrictestNameOfAFile(t *testing.T) {
	library := newMemory(t)
	path := filepath.Join(library, "lessons", "yellow", "x.md")
	text := strings.Replace(lesson(0xa1, "yellow", "部署", `"global"`, "先備份"), `,"level":"yellow"`, "", 1)
	write(t, path, text)
	alias := filepath.Join(library, "lessons", "red", "x.md")
	if err := os.MkdirAll(filepath.Dir(alias), 0o700); err != nil {
		t.Fatal(err)
	}
	if os.Symlink(path, alias) != nil {
		t.Skip("無法建立符號連結")
	}
	target := []string{"--id", "m-00000000000000a1", "--seen", memory.ParseDocument([]byte(text)).Entries()[0].Version()}
	before := snapshot(t, library)
	munin(t, exitNeedsConfirm, append([]string{"memory-archive"}, target...)...)
	munin(t, exitNeedsConfirm, append([]string{"memory-forget"}, target...)...)
	wantSame(t, before, snapshot(t, library))
	munin(t, exitOK, append([]string{"memory-forget", "--confirm"}, target...)...)
	munin(t, exitNeedsConfirm, "memory-restore", target[0], target[1])
	munin(t, exitOK, "memory-restore", target[0], target[1], "--confirm")
	wantText(t, text, readFile(t, path))
}
