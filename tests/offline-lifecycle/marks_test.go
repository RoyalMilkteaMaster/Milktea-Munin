//go:build unix

package offline

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"milktea-munin/memory"
)

// 排除標記的邊界：工作目錄的狀態、遺忘與復原的先後、匯入紀錄的狀態，以及不留標記的情形。

// purge 徹底刪除一筆，回傳輸出。
func (d *device) purge(id string) string {
	d.t.Helper()
	code := regexp.MustCompile(`範圍代碼：(\S+)`).FindStringSubmatch(d.munin(3, "memory-purge", "--id", id))[1]
	return d.munin(0, "memory-purge", "--id", id, "--confirm", code)
}

func (d *device) restore(id string) string {
	d.t.Helper()
	return d.munin(0, "memory-restore", "--id", id)
}

// tree 是 dir 之下每個項目的種類與內容，不跟著連結走。
func (d *device) tree(dir string) string {
	d.t.Helper()
	var all strings.Builder
	d.must(filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		data := ""
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			data, err = os.Readlink(path)
		case info.Mode().IsRegular():
			var text []byte
			text, err = os.ReadFile(path)
			data = string(text)
		}
		all.WriteString(path + " " + info.Mode().String() + " " + data + "\n")
		return err
	}))
	return all.String()
}

const markText = `{"version":1,"excluded":"0da2b7ced2644276"}` + "\n"

// 標記只看 Git 的提交。任何一台的工作目錄在標記路徑的每一層是什麼，都不影響遺忘與復原的結果，也不會被改動。
func TestWorkingTreeDoesNotAffectMarks(t *testing.T) {
	t.Parallel()
	link := func(at, target string) func(d *device) {
		return func(d *device) {
			d.must(os.MkdirAll(filepath.Dir(filepath.Join(d.library, at)), 0o700))
			d.must(os.Symlink(strings.ReplaceAll(target, "HOME", d.home), filepath.Join(d.library, at)))
		}
	}
	file := func(at, text string) func(d *device) {
		return func(d *device) { d.write(filepath.Join(d.library, at), text) }
	}
	const mark = "archive/excluded/" + markName
	for name, place := range map[string]func(d *device){
		"標記是連結，指向庫內的資料夾":    link(mark, "../../topics"),
		"標記是連結，指向內容完整的庫外檔案": link(mark, "HOME/outside/excluded/"+markName),
		"標記是失效的連結":          link(mark, "missing"),
		"標記是資料夾":            file(mark+"/note.txt", "使用者的檔案\n"),
		"標記是使用者的檔案":         file(mark, `{"version":1,"note":"Keep this"}`+"\n"),
		"標記的內容完整，但不是同步寫的":   file(mark, markText),
		"資料夾是連結，指向庫內":       link("archive/excluded", "../topics"),
		"資料夾是連結，指向庫外":       link("archive/excluded", "HOME/outside/excluded"),
		"資料夾是失效的連結":         link("archive/excluded", "missing"),
		"資料夾是使用者的檔案":        file("archive/excluded", "使用者的檔案\n"),
		"上一層是連結，指向庫外":       link("archive", "HOME/outside"),
		"上一層是使用者的檔案":        file("archive", "使用者的檔案\n"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b, e := importedPair(t)
			b.sync()
			before := map[*device]string{}
			look := func(d *device) string {
				_, err := os.Lstat(filepath.Join(d.library, "archive"))
				d.must(err)
				return d.tree(filepath.Join(d.library, "archive")) + d.tree(filepath.Join(d.library, "topics")) + d.tree(filepath.Join(d.home, "outside"))
			}
			for _, d := range []*device{a, b} {
				d.write(filepath.Join(d.home, "outside", "excluded", markName), markText)
				d.must(os.MkdirAll(filepath.Join(d.library, "topics"), 0o700))
				place(d)
				before[d] = look(d)
			}
			if a.offersNew(); !b.offersNew() {
				t.Error("工作目錄的檔案不是標記，不應停止匯入")
			}
			a.sync()
			b.sync()
			has(t, "遺忘", a.on("memory-forget", a.titled("編輯器")), "本機：已停止使用", "遠端已同步")
			settled(t, "遺忘", a, b, true)
			a.wantGone("甲機")
			b.wantGone("乙機")
			a.restore(e.ID)
			settled(t, "復原", a, b, false)
			for d, was := range before {
				if now := look(d); now != was {
					t.Errorf("使用者的檔案與連結不應改變：\n%s\n%s", was, now)
				}
			}
		})
	}
}

// 只有接收的一台在標記位置有連結時，收到的標記照樣有效，也不經由連結讀取任何內容。
func TestReceiverIgnoresLinksAtTheMark(t *testing.T) {
	t.Parallel()
	for name, target := range map[string]string{"庫內的資料夾": "../../topics", "失效": "missing"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b, e := importedPair(t)
			b.sync()
			at := filepath.Join(b.library, "archive", "excluded")
			b.must(os.MkdirAll(at, 0o700))
			b.must(os.Symlink(target, filepath.Join(at, markName)))
			a.on("memory-forget", e)
			b.munin(0, "memory-sync")
			b.wantGone("乙機")
			if b.offersNew() {
				t.Error("乙機不應再匯入")
			}
		})
	}
}

// 復原以前與之後，標記的位置暫時換成連結又放回來，結果相同，標記不會永久留下。
func TestRestoreWhileTheFolderIsMovedAway(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	a.on("memory-forget", e)
	settled(t, "遺忘", a, b, true)
	folder := filepath.Join(a.library, "archive", "excluded")
	a.must(os.MkdirAll(folder, 0o700))
	away := filepath.Join(a.home, "away")
	a.must(os.Rename(folder, away))
	a.must(os.Symlink(away, folder))
	a.restore(e.ID)
	a.must(os.Remove(folder))
	a.must(os.Rename(away, folder))
	settled(t, "復原", a, b, false)
	for name, d := range map[string]*device{"甲機": a, "乙機": b} {
		has(t, name+"的原文", d.munin(0, "memory-history", d.chatRef()), "我偏好合成編輯器。")
	}
}

// 復原不刪除也不覆寫剛好在標記位置的使用者檔案。
func TestRestoreKeepsAUserFile(t *testing.T) {
	t.Parallel()
	for _, before := range []bool{true, false} { // 檔案在遺忘以前或以後放入
		a, _, e := importedPair(t)
		at, text := filepath.Join(a.library, "archive", "excluded", markName), `{"version":1,"note":"Keep this"}`+"\n"
		if before {
			a.write(at, text)
		}
		a.on("memory-forget", e)
		a.write(at, text)
		a.restore(e.ID)
		a.sync()
		if data, err := os.ReadFile(at); err != nil || string(data) != text {
			t.Errorf("使用者的檔案應原樣保留：%v %q", err, data)
		}
	}
}

// 標記不在工作目錄，使用者以 Git 查看或自行提交時不會誤刪它。
func TestMarksSurviveManualCommits(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	a.on("memory-forget", e)
	b.sync()
	for _, d := range []*device{a, b} {
		if status := d.git("status", "--porcelain"); status != "" {
			t.Errorf("同步之後 Git 不應有修改：%s", status)
		}
		d.write(filepath.Join(d.library, "PREFERENCES.md"), "# 偏好\n手動提交。\n")
		d.git("add", "-A")
		d.git("commit", "-qam", "synthetic")
		if len(d.marks()) != 1 {
			t.Errorf("手動提交後標記應還在：%v", d.marks())
		}
	}
}

// Git 的提交中已有使用者的檔案或連結占用位置時，移除不提交、不推送並說明，使用者的檔案不變。移走之後就完成。
func TestRemovalWaitsWhenGitHoldsAUserFile(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ at, link string }{
		{"archive/excluded/" + markName, ""}, {"archive/excluded/" + markName, "../../topics"}, {"archive/excluded/" + markName + "/note.txt", ""},
		{"archive/excluded", ""}, {"archive/excluded", "../topics"}, {"archive", "topics"},
	} {
		t.Run(c.at+" "+c.link, func(t *testing.T) {
			t.Parallel()
			a, b, e := importedPair(t)
			b.sync()
			at := filepath.Join(a.library, c.at)
			if a.must(os.MkdirAll(filepath.Dir(at), 0o700)); c.link == "" {
				a.write(at, "使用者的檔案\n")
			} else {
				a.must(os.Symlink(c.link, at))
			}
			a.git("add", c.at)
			a.git("commit", "-qm", "synthetic")
			head, before := a.git("rev-parse", "HEAD"), a.tree(filepath.Join(a.library, "archive"))
			has(t, "遺忘", a.on("memory-forget", e), "本機：已停止使用")
			out, err := a.command(program, "memory-sync").CombinedOutput()
			if _, exited := err.(interface{ ExitCode() int }); err != nil && !exited {
				t.Fatal(err)
			}
			has(t, "甲機的同步", string(out), "archive/excluded")
			if a.git("rev-parse", "HEAD") != head || a.tree(filepath.Join(a.library, "archive")) != before {
				t.Error("移除不應提交，使用者的檔案也不應改變")
			}
			lacks(t, "遠端", published(a, strings.TrimSpace(a.git("remote", "get-url", "origin"))), "synthetic\n")
			a.wantGone("甲機")
			b.sync()
			b.titled("編輯器")

			a.git("reset", "-q", "--soft", "HEAD^")
			a.git("rm", "-qr", "--cached", c.at)
			settled(t, "移走之後", a, b, true)
			b.wantGone("乙機")
			a.restore(e.ID)
			settled(t, "復原", a, b, false)
			if a.tree(filepath.Join(a.library, "archive")) != before {
				t.Error("使用者的檔案不應改變")
			}
		})
	}
}

// 乙機因其他原因還不能合併時，已取得的標記就有效。
func TestFetchedMarksCountBeforeTheyAreMerged(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	b.must(os.MkdirAll(filepath.Join(b.library, "archive"), 0o700))
	b.must(os.Symlink("../topics", filepath.Join(b.library, "archive", "excluded")))
	b.git("add", "archive/excluded")
	b.git("commit", "-qm", "synthetic")
	a.on("memory-forget", e)
	has(t, "乙機的同步", b.munin(3, "memory-sync"), "無法合併", "archive/excluded")
	if len(b.marks()) != 0 || b.offersNew() {
		t.Error("標記還沒合併，但已取得，乙機不應再匯入")
	}
	has(t, "乙機的原文", b.munin(2, "memory-history", b.chatRef()), "這個項目已排除")
	restore, packed := b.away("refs/remotes/origin"), filepath.Join(b.library, ".git", "packed-refs")
	b.write(packed, "") // 已取得的分支原本合併存放在這裡，斷電後被清空
	has(t, "已取得的分支紀錄被清空", b.munin(1, "memory-import")+b.munin(1, "memory-history", b.chatRef()), "Git 無法讀取")
	b.must(os.Remove(packed))
	restore()
	if os.Getuid() != 0 { // Git 列舉時不回報讀不到的目錄，標記看起來像不存在
		fetched := filepath.Join(b.library, ".git", "refs", "remotes", "origin")
		b.must(os.Chmod(fetched, 0))
		out := b.munin(1, "memory-import") + b.munin(1, "memory-history", b.chatRef())
		b.must(os.Chmod(fetched, 0o700))
		has(t, "讀不到已取得的分支", out, "Git 無法讀取")
		lacks(t, "讀不到已取得的分支", out, "我偏好合成編輯器。")
	}
	b.git("rm", "-q", "--cached", "archive/excluded")
	b.git("commit", "-qm", "synthetic")
	b.git("reset", "-q", "--soft", "HEAD~2") // 沒有送出過，不留在歷史中
	settled(t, "移走之後", b, a, true)
	b.wantGone("乙機")
}

// 徹底刪除與期滿之後的排除是永久的。另一台復原讓同一筆回來，再遺忘、再復原都不解除，三台結果相同。
func TestPermanentExclusionOutlivesLaterRestores(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(a *device, id string){
		"徹底刪除": func(a *device, id string) { a.purge(id) },
		"期滿": func(a *device, _ string) {
			a.must(memory.RemoveExpired(a.runtimeRoot(), time.Now().Add(memory.RecoveryPeriod+time.Hour)))
		},
	} {
		for _, forgotten := range []bool{false, true} { // 徹底刪除以前有沒有先遺忘
			if name == "期滿" && !forgotten {
				continue
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				a, b, e := importedPair(t)
				b.sync()
				third := newDevice(t, "third", strings.TrimSpace(b.git("remote", "get-url", "origin")))
				third.export(newMessage, theme)
				third.allowExport()
				plug := unplug(t, strings.TrimSpace(b.git("remote", "get-url", "origin")))
				b.on("memory-forget", e)
				if forgotten {
					a.on("memory-forget", e)
				}
				end(a, e.ID)
				plug()
				settled(t, "都移除", a, b, true)
				b.restore(e.ID)
				settled(t, "乙機復原", b, a, true)
				for range 2 { // 再遺忘與復原幾次都一樣
					a.on("memory-forget", a.titled("編輯器"))
					settled(t, "甲機再遺忘", a, b, true)
					a.restore(e.ID)
					settled(t, "甲機再復原", a, b, true)
				}
				b.on("memory-forget", b.titled("編輯器"))
				b.restore(e.ID)
				b.sync()
				settled(t, "乙機再遺忘並復原", a, b, true) // 甲機同步時補回，在那以前有空窗，見 docs/memory-lifecycle.md
				settled(t, "第三台", third, a, true)
				has(t, "原文", b.munin(2, "memory-history", b.chatRef()), "這個項目已排除")
			})
		}
	}
}

// 三台之中只要還有一台沒有復原，每一台都不再匯入。
func TestThreeDevicesAgree(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	remote := strings.TrimSpace(b.git("remote", "get-url", "origin"))
	third := newDevice(t, "third", remote)
	third.export(editor, theme)
	third.allowExport()
	plug := unplug(t, remote)
	all := []*device{a, b, third}
	for _, d := range all {
		d.on("memory-forget", e)
	}
	plug()
	round := func(where string, excluded bool) {
		for range 2 {
			for _, d := range all {
				d.sync()
			}
		}
		settled(t, where, a, b, excluded)
		settled(t, where, third, a, excluded)
	}
	round("都遺忘", true)
	a.restore(e.ID)
	round("一台復原", true)
	third.restore(e.ID)
	round("兩台復原", true)
	b.restore(e.ID)
	round("都復原", false)
}

// 還沒同步就復原時，之前的標記不再擋住這台，同步後另一台也恢復。復原後又遺忘則照樣排除。
func TestRestoreBeforeTheNextSync(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	a.on("memory-forget", e)
	b.sync()
	a.manual()
	a.restore(e.ID)
	if len(a.marks()) != 1 || !a.offersNew() || !a.hasIndex() {
		t.Error("還沒提交移除時，這台就應可再匯入")
	}
	a.on("memory-forget", a.titled("編輯器"))
	if a.offersNew() {
		t.Error("又遺忘後不應匯入")
	}
	settled(t, "又遺忘", a, b, true)
	a.restore(e.ID)
	settled(t, "復原", a, b, false)
	a.on("memory-forget", a.titled("編輯器")) // 從未提交這次的移除
	a.restore(e.ID)
	settled(t, "遺忘後立刻復原", a, b, false)
}

// 匯入紀錄存在卻讀不出來時，這台記下的限制與標記都無從得知，整個同步、匯入與復原停止，不提交也不推送。修好之後就完成。
func TestDamagedImportRecordStopsTheSync(t *testing.T) {
	t.Parallel()
	for name, damage := range map[string]func(d *device, record string){
		"不是 JSON":  func(d *device, record string) { d.write(record, "{") },
		"內容是 null": func(d *device, record string) { d.write(record, "null") },
		"空的檔案":     func(d *device, record string) { d.write(record, "") },
		"失效的連結": func(d *device, record string) {
			d.must(os.Remove(record))
			d.must(os.Symlink(filepath.Join(d.home, "missing.json"), record))
		},
		"資料夾": func(d *device, record string) {
			d.must(os.Remove(record))
			d.must(os.Mkdir(record, 0o700))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b, e := importedPair(t)
			b.sync()
			record := filepath.Join(a.runtimeRoot(), "import-record.json")
			keep := func() (restore func()) {
				good, err := os.ReadFile(record)
				a.must(err)
				damage(a, record)
				return func() {
					a.must(os.RemoveAll(record))
					a.write(record, string(good))
				}
			}
			a.manual()
			a.on("memory-forget", e)
			head := a.git("rev-parse", "HEAD")
			repair := keep()
			a.write(filepath.Join(a.library, "topics", "normal.md"), "手寫的一般內容。\n")
			has(t, "同步", a.munin(1, "memory-sync"), "import-record.json", "同步因此停止")
			if a.git("rev-parse", "HEAD") != head {
				t.Error("不能判定時不應提交")
			}
			a.munin(1, "memory-restore", "--id", e.ID)
			has(t, "匯入", a.munin(1, "memory-import"), "import-record.json")
			b.sync()
			b.titled("編輯器")
			repair()
			settled(t, "修好之後", a, b, true)
			has(t, "乙機", b.texts(), "手寫的一般內容。")
		})
	}
}

// 遺忘不寫同步的紀錄，其他程序持有同步鎖時也一樣。
func TestForgettingDoesNotWriteSyncRecords(t *testing.T) {
	t.Parallel()
	a, _, _ := importedPair(t)
	a.manual()
	a.write(filepath.Join(a.library, "private", "note.md"), "## 本機筆記\n<!-- munin {\"id\":\"m-00000000000000f1\",\"kind\":\"preference\",\"scope\":[\"global\"],\"sources\":[\"user:2026-01-05\"],\"status\":\"active\"} -->\n合成的本機內容。\n")
	a.prefer("引用", "依據另一筆。", "--source", "memory:m-00000000000000f1")
	unlock, err := memory.Lock(filepath.Join(a.runtimeRoot(), "sync.lock"))
	a.must(err)
	records := func() (all string) {
		for _, name := range []string{"sync-limits.json", "sync.json"} {
			data, err := os.ReadFile(filepath.Join(a.runtimeRoot(), name))
			if err == nil {
				all += name + string(data)
			}
		}
		return all
	}
	before := records()
	a.on("memory-forget", a.titled("編輯器"))
	a.purge(a.titled("主題").ID)
	if now := records(); now != before {
		t.Errorf("同步的紀錄不應改變：\n%s\n%s", before, now)
	}
	unlock()
	a.sync()
	if !strings.Contains(records(), "m-00000000000000f1") {
		t.Error("測試須包含會寫入限制紀錄的內容")
	}
}

// 同一個對話的索引有不能同步的文字時，只略過那一筆，已同步的條目照樣留下標記。
func TestUnsyncableTextInTheIndexDoesNotCancelTheMark(t *testing.T) {
	t.Parallel()
	for _, note := range []string{"乙的備註。", "檔案在 HOME/work/app。"} {
		for _, synced := range []bool{false, true} { // 索引改動以後有沒有同步過
			a, b, _ := pair(t)
			for _, d := range []*device{a, b} {
				d.export(editor)
				d.allowExport()
			}
			e := a.save("合成編輯器", "編輯器", "使用合成編輯器。")
			b.sync()
			files, err := filepath.Glob(filepath.Join(a.library, "history", "*.md"))
			a.must(err)
			text, err := os.ReadFile(files[0])
			a.must(err)
			a.write(files[0], strings.Replace(string(text), "則訊息\n", "則訊息\n- 備註："+strings.ReplaceAll(note, "HOME", a.home)+"\n", 1))
			if synced {
				a.sync()
			}
			lacks(t, "遺忘", a.on("memory-forget", e), "沒有為其他設備留下排除標記")
			b.export(newMessage)
			settled(t, note, a, b, true)
			b.wantGone("乙機")
			lacks(t, "遠端歷史", published(a, strings.TrimSpace(a.git("remote", "get-url", "origin"))), a.home+"/work")
			a.restore(e.ID)
			b.sync()
			b.munin(0, "memory-import") // 甲機的索引不能同步時，乙機有自己的
			settled(t, note+"，復原", a, b, false)
		}
	}
}

// 本機限定的內容不留標記，不論移動有沒有同步過。還會從 Git 移除時說明其他設備仍可能匯入，遺忘與徹底刪除都一樣。
func TestForgettingWhatWasMovedToPrivateLeavesNoMark(t *testing.T) {
	t.Parallel()
	const told = "沒有為其他設備留下排除標記"
	for _, synced := range []bool{false, true} {
		for _, content := range []string{"standard", "memory-only"} {
			for _, purge := range []bool{false, true} {
				a, b, remote := pair(t)
				for _, d := range []*device{a, b} {
					d.munin(0, "settings", "--set", "sync_content="+content, "--confirm")
					d.export(editor)
					d.allowExport()
				}
				a.save("合成編輯器", "編輯器", "使用合成編輯器。")
				b.sync()
				shared := filepath.Join(a.library, "PREFERENCES.md")
				text, err := os.ReadFile(shared)
				a.must(err)
				at := strings.Index(string(text), "## 編輯器")
				a.write(filepath.Join(a.library, "private", "PREFERENCES.md"), string(text[at:]))
				a.write(shared, string(text[:at]))
				if synced {
					a.sync()
				}
				e, out := a.titled("編輯器"), ""
				if purge {
					out = a.purge(e.ID)
				} else {
					out = a.on("memory-forget", e)
				}
				if leaves := !synced || content == "standard"; leaves != strings.Contains(out, told) { // standard 另有已同步的索引一併移除
					t.Errorf("先同步為 %v、內容為 %s、徹底刪除為 %v，有內容從 Git 移除時才說明：\n%s", synced, content, purge, out)
				}
				a.sync()
				b.sync()
				lacks(t, "遠端歷史", published(a, remote), exclusion)
				if len(a.marks())+len(b.marks()) != 0 {
					t.Errorf("不應有標記：%v %v", a.marks(), b.marks())
				}
				lacks(t, "甲機的重匯", a.munin(0, "memory-import"), "合成編輯器")
				has(t, "乙機的原文", b.munin(0, "memory-history", b.chatRef()), "我偏好合成編輯器。")
			}
		}
	}
}

// 記憶庫由同一台電腦的另一個執行環境負責 Git 時，它不知道這裡的遺忘，因此明說。改由這裡負責後補上標記。
func TestForgetSaysWhenAnotherEnvironmentRunsGit(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	runner := filepath.Join(a.library, ".git", "munin-executor")
	a.write(runner, "d-0123456789abcdef\n")
	has(t, "遺忘", a.on("memory-forget", e), "另一個執行環境", "沒有為其他設備留下排除標記")
	a.munin(0, "memory-sync", "--take-over")
	settled(t, "改由這裡負責", a, b, true)
	a.write(runner, "d-0123456789abcdef\n")
	has(t, "復原", a.restore(e.ID), "已復原", "排除標記還在")
	b.sync()
	if len(b.marks()) != 1 {
		t.Error("還沒有由這裡同步，標記應還在")
	}
	a.munin(0, "memory-sync", "--take-over")
	settled(t, "再改由這裡負責", a, b, false)
}

// 標記不帶範圍，因此專案隔離之後照常隨最後一台的復原移除，不碰隔離的內容。
// 只隔離平台或只隔離專案時，讀不到原文的對話都看不出有沒有標記。
func TestMarksSayNothingAboutOtherProjects(t *testing.T) {
	t.Parallel()
	outputs := map[bool]map[string]string{}
	for _, marked := range []bool{false, true} {
		a, b, _ := pair(t)
		shareProject(a, b)
		for _, d := range []*device{a, b} { // 帶工作目錄的對話檔，因此對話屬於這個專案
			d.munin(0, "settings", "--set", "history_import=full", "--layer", "local", "--confirm")
			d.write(filepath.Join(d.home, "cli", "app", chatEditor+".jsonl"), `{"type":"user","cwd":"`+d.dir+`","timestamp":"2026-01-02T12:00:00Z","message":{"role":"user","content":"我偏好合成編輯器。"}}`+"\n")
			d.munin(0, "memory-import-source", "--allow", "orca-claude", "--path", filepath.Join(d.home, "cli"), "--confirm")
		}
		project := regexp.MustCompile(`p-[0-9a-f]{16}`).FindString(a.munin(0, "project-update"))
		a.sync()
		b.sync()
		b.munin(0, "project-update")
		e := a.save("合成編輯器", "編輯器", "使用合成編輯器。", "--scope", "project:"+project)
		b.sync()
		b.munin(0, "memory-import") // 有自己的紀錄
		b.sync()
		a.sync()
		a.on("memory-forget", e)
		b.sync()
		if len(b.marks()) != 1 {
			t.Fatal("乙機應有標記")
		}
		b.write(filepath.Join(b.home, "work", "other", "README.md"), "另一個合成專案\n")
		b.munin(0, "project-update", "--dir", b.home+"/work/other", "--name", "另一個專案", "--new")
		b.dir = filepath.Join(b.home, "work", "other")
		b.manual()
		if !marked { // 其他內容都相同，只少了標記
			b.git("rm", "-q", "--cached", "--sparse", b.marks()[0])
			b.git("commit", "-qm", "synthetic")
			if len(b.marks()) != 0 {
				t.Fatal("乙機不應有標記")
			}
		}
		outputs[marked] = map[string]string{}
		for kind, limit := range map[string]string{"平台": "ai:claude", "專案": "project:" + project} {
			b.munin(0, "memory-access", "--limit", limit+"=isolated", "--confirm")
			all := ""
			for _, args := range [][]string{{"memory-read"}, {"memory-search", "--deep", "合成"}, {"memory-history", b.chatRef()}, {"memory-import"}, {"memory-pending"}, {"memory-restore"}} {
				args = slices.Concat(args[:1], []string{"--ai", "codex", "--account", "none"}, args[1:])
				out, _ := b.command(program, args...).CombinedOutput()
				all += strings.Join(args, " ") + "\n" + string(out)
			}
			b.munin(0, "memory-access", "--limit", limit+"=read-write", "--confirm")
			has(t, "只隔離"+kind, all, "的授權不允許這項操作", "授權不允許或來自隨拋聊天 1 項")
			lacks(t, "只隔離"+kind, all, strings.TrimSuffix(markName, ".json"), "已排除")
			outputs[marked][kind] = regexp.MustCompile(`p-[0-9a-f]{16}|版本 [0-9a-f]+`).ReplaceAllString(strings.ReplaceAll(all, b.home, ""), "")
		}
	}
	for kind := range outputs[true] {
		if outputs[false][kind] != outputs[true][kind] {
			t.Errorf("只隔離%s時，有沒有標記的輸出應相同：\n%s\n----\n%s", kind, outputs[false][kind], outputs[true][kind])
		}
	}
}

// hideGit 讓這台找不到 Git，回傳放回的方法。
func (d *device) hideGit() (show func()) {
	d.t.Helper()
	move := func(from, to string) {
		d.t.Helper()
		syscall.ForkLock.RLock()
		defer syscall.ForkLock.RUnlock()
		d.must(os.Rename(filepath.Join(d.bin, from), filepath.Join(d.bin, to)))
	}
	move("git", "away")
	return func() { move("away", "git") }
}

// away 移走 .git 中的一項，空字串是整個 .git，回傳放回的方法。
func (d *device) away(name string) (restore func()) {
	d.t.Helper()
	path := filepath.Join(d.library, ".git", filepath.FromSlash(name))
	d.must(os.Rename(path, path+"-away"))
	return func() { d.must(os.Rename(path+"-away", path)) }
}

// 設有遠端而 Git 讀不出來時不能確認有沒有標記，匯入與原文先停止，不當成沒有。
func TestUnreadableGitStopsImport(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	b.munin(0, "memory-import")
	if !b.hasIndex() {
		t.Fatal("乙機應有索引")
	}
	show := b.hideGit()
	if b.hasIndex() {
		t.Error("不能確認是否已排除時，不應提供索引")
	}
	show()
	a.on("memory-forget", e)
	b.sync()
	b.manual() // 查找附帶的同步會由遠端修復不見的分支
	damages := map[string]func() (repair func()){
		"沒有 Git": b.hideGit,
		"分支的紀錄是空的": func() func() { // 斷電後常見。Git 只給警告，看起來像還沒有任何提交
			ref := filepath.Join(b.library, ".git", strings.TrimSpace(b.git("symbolic-ref", "HEAD")))
			good, err := os.ReadFile(ref)
			b.must(err)
			b.write(ref, "")
			return func() { b.write(ref, string(good)) }
		},
		"設定檔讀不到": func() func() {
			config := filepath.Join(b.library, ".git", "config")
			b.must(os.Rename(config, config+"-away"))
			b.must(os.Mkdir(config, 0o700))
			return func() {
				b.must(os.Remove(config))
				b.must(os.Rename(config+"-away", config))
			}
		},
		"HEAD 不見": func() func() { return b.away("HEAD") },
		"目前的分支不見": func() func() { return b.away("refs/heads/main") }, // 看起來也像還沒有任何提交
		"合併存放的分支紀錄是空的": func() func() {
			restore := b.away("refs")
			b.must(os.CopyFS(filepath.Join(b.library, ".git", "refs"), os.DirFS(filepath.Join(b.library, ".git", "refs-away"))))
			b.git("pack-refs", "--all")
			packed := filepath.Join(b.library, ".git", "packed-refs")
			b.write(packed, "")
			return func() {
				b.must(os.Remove(packed))
				b.must(os.RemoveAll(filepath.Join(b.library, ".git", "refs")))
				restore()
			}
		},
		".git 是空的檔案": func() func() {
			restore := b.away("")
			b.write(filepath.Join(b.library, ".git"), "")
			return func() {
				b.must(os.Remove(filepath.Join(b.library, ".git")))
				restore()
			}
		},
	}
	if os.Getuid() != 0 {
		damages["分支的目錄讀不到"] = func() func() {
			heads := filepath.Join(b.library, ".git", "refs", "heads")
			b.must(os.Chmod(heads, 0))
			return func() { b.must(os.Chmod(heads, 0o700)) }
		}
	}
	for name, damage := range damages {
		repair := damage()
		has(t, name+"的匯入", b.munin(1, "memory-import"), "Git 無法讀取", "匯入與歷史查閱先停止")
		has(t, name+"的原文", b.munin(1, "memory-history", b.chatRef()), "Git 無法讀取")
		b.munin(0, "memory-read")
		has(t, name+"的深入查找", b.munin(0, "memory-search", "--deep", "合成"), "使用合成主題。", "排除標記無法讀取")
		repair()
	}
	b.wantGone("乙機")
}

// 讀不到標記時日常的記住與更正照常完成，包含引用對話而且設有存取限制的條目。讀得到時，標記也不影響引用。
func TestDailyWritesDoNotNeedMarks(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	a.on("memory-forget", e)
	b.sync()
	b.manual()
	b.munin(0, "memory-access", "--limit", "environment:windows=isolated", "--confirm")
	for i, hidden := range []bool{false, true} {
		show := func() {}
		if hidden {
			show = b.hideGit()
			b.munin(1, "memory-history", b.chatRef())
		} else {
			b.munin(2, "memory-history", b.chatRef())
		}
		other, _, _ := strings.Cut(b.titled("主題").Sources[0], "@")
		for _, id := range []string{b.chatRef(), other} { // 已由甲機遺忘的對話，與沒有遺忘的
			title := "引用" + id[len(id)-4:] + string(rune('甲'+i))
			has(t, "記住", b.prefer(title, "由使用者決定的內容。", "--source", id), "本機：已保存")
			has(t, "更正", b.correct(b.titled(title), "由使用者更正的內容。"), "本機：已保存")
		}
		has(t, "更正匯入的條目", b.correct(b.titled("主題"), "使用合成主題"+string(rune('甲'+i))+"。"), "本機：已保存")
		show()
	}
}

// 核對分支時只看 Git 也看的名稱，不開啟檔案，也不跟隨連結：連到記憶庫以外的無關連結讀不到時不影響匯入。
// 分支的資料夾本身是連結時不能確認列舉完整，因此停止，不論其中讀不讀得到：只憑 Git 列出的一部分會漏掉還沒合併的標記。
func TestRefCheckStaysInsideTheLibrary(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	b.manual()
	b.git("update-ref", "refs/remotes/second/main", "HEAD") // 另一個遠端，沒有標記
	a.on("memory-forget", e)
	b.git("fetch", "-q", "origin") // 標記已取得，還沒合併
	outside, heads := t.TempDir(), filepath.Join(b.library, ".git", "refs", "heads")
	file, folder := filepath.Join(outside, "info", "synthetic.txt"), filepath.Join(outside, "closed")
	b.write(file, "合成\n")
	b.must(os.Chmod(file, 0))
	b.must(os.Mkdir(folder, 0))
	t.Cleanup(func() { os.Chmod(folder, 0o700) })
	b.must(os.Symlink(outside, filepath.Join(heads, ".synthetic")))
	b.must(os.Symlink(folder, filepath.Join(heads, "synthetic.lock")))
	b.must(os.Mkdir(filepath.Join(heads, ".closed"), 0))
	b.write(filepath.Join(heads, "main~"), "編輯器的備份\n")
	excluded := func(where string) {
		t.Helper()
		if b.offersNew() {
			t.Errorf("%s不應再匯入", where)
		}
		has(t, where+"的原文", b.munin(2, "memory-history", b.chatRef()), "這個項目已排除")
	}
	excluded("乙機")
	b.must(os.Chmod(filepath.Join(heads, ".closed"), 0o700))

	remotes := filepath.Join(b.library, ".git", "refs", "remotes")
	b.must(os.Rename(remotes, filepath.Join(outside, "remotes")))
	b.must(os.Symlink(filepath.Join(outside, "remotes"), remotes)) // Git 會跟隨
	stopped := func(where string) {
		t.Helper()
		out := b.munin(1, "memory-import") + b.munin(1, "memory-history", b.chatRef())
		has(t, where, out, "Git 無法讀取")
		lacks(t, where, out, "我偏好合成編輯器。")
	}
	stopped("分支的資料夾是連結")
	if os.Getuid() != 0 { // Git 只列出 second，看起來沒有標記
		origin := filepath.Join(outside, "remotes", "origin")
		b.must(os.Chmod(origin, 0))
		stopped("連結中有一個遠端讀不到")
		b.must(os.Chmod(origin, 0o700))
	}
	b.must(os.Remove(remotes))
	b.must(os.Rename(filepath.Join(outside, "remotes"), remotes))
	excluded("放回之後的乙機")
}

// 沒有設定遠端時不讀取標記，也不需要 Git：匯入與原文照常。有沒有遠端由記憶庫自己的 Git 設定得知，與 .git 的形式無關。
// 設定檔引用其他檔案時（unsure）不由讀檔判定，交給 Git：不能執行 Git 就停止，不當成沒有。各種寫法由 memory 套件與 git remote 比對。
func TestMarksNeedARemote(t *testing.T) {
	t.Parallel()
	const no, yes, unsure = 0, 1, 2
	remove := func(d *device) { d.git("remote", "remove", "origin") }
	config := func(edit func(text string) string) func(d *device) {
		return func(d *device) {
			path := filepath.Join(d.library, ".git", "config")
			text, err := os.ReadFile(path)
			d.must(err)
			d.write(path, edit(string(text)))
		}
	}
	const section = "[remote \"origin\"]"
	for name, c := range map[string]struct {
		change func(d *device)
		remote int
	}{
		"沒有 .git": {func(d *device) { d.must(os.RemoveAll(filepath.Join(d.library, ".git"))) }, no},
		"空的 .git": {func(d *device) {
			d.must(os.RemoveAll(filepath.Join(d.library, ".git")))
			d.must(os.Mkdir(filepath.Join(d.library, ".git"), 0o700))
		}, no},
		"移除遠端":      {remove, no},
		"只有遠端的一般設定": {func(d *device) { remove(d); d.git("config", "remote.pushDefault", "origin") }, no},
		"有遠端":       {func(*device) {}, yes},
		".git 是檔案":  {func(d *device) { d.git("init", "-q", "--separate-git-dir", filepath.Join(d.home, "repository")) }, yes},
		".git 是檔案，沒有遠端": {func(d *device) {
			remove(d)
			d.git("init", "-q", "--separate-git-dir", filepath.Join(d.home, "repository"))
		}, no},
		"記憶庫是另一個儲存庫的工作樹": {func(d *device) {
			main := filepath.Join(d.home, "main")
			d.must(os.Mkdir(main, 0o700))
			d.must(os.Rename(filepath.Join(d.library, ".git"), filepath.Join(main, ".git")))
			d.gitAt(main, "checkout", "-q", "--detach")
			d.gitAt(main, "worktree", "add", "-q", filepath.Join(d.home, "linked"), "main")
			d.must(os.Rename(filepath.Join(d.home, "linked", ".git"), filepath.Join(d.library, ".git")))
			d.gitAt(main, "worktree", "repair", d.library)
		}, yes},
		"遠端寫在引用的設定檔": {func(d *device) {
			remove(d)
			d.write(filepath.Join(d.library, ".git", "more"), "[remote \"origin\"]\n\turl = https://git.example.invalid/memory.git\n")
			d.git("config", "include.path", "more")
		}, yes},
		"引用的位置經過連結再回到上層": {func(d *device) { // Git 先跟隨連結，讀到的是庫外的檔案
			remove(d)
			extras := filepath.Join(d.home, "extras")
			d.write(filepath.Join(extras, "dir", "unused"), "")
			d.write(filepath.Join(extras, "remoteconfig"), "[remote \"origin\"]\n\turl = https://git.example.invalid/memory.git\n")
			d.write(filepath.Join(d.library, ".git", "remoteconfig"), "[user]\n\tname = synthetic\n")
			d.must(os.Symlink(filepath.Join(extras, "dir"), filepath.Join(d.library, ".git", "configs")))
			d.git("config", "include.path", "configs/../remoteconfig")
		}, yes},
		"遠端的段落在開頭，前面有 BOM": {config(func(text string) string {
			before, after, _ := strings.Cut(text, section)
			return "\ufeff" + section + after + before
		}), yes},
		"遠端的段落與其他段落同一行": {config(func(text string) string { return strings.Replace(text, section, "[user] "+section, 1) }), yes},
		"遠端的段落是大寫":      {config(func(text string) string { return strings.Replace(text, section, `[REMOTE "origin"]`, 1) }), yes},
		"遠端在工作樹的設定": {func(d *device) {
			remove(d)
			d.git("config", "extensions.worktreeConfig", "true")
			d.git("config", "--worktree", "remote.origin.url", "https://git.example.invalid/memory.git")
		}, yes},
		"設定檔被清空": {config(func(string) string { return "" }), yes}, // Git 不回報，看起來像沒有遠端
		"設定檔不見":  {func(d *device) { d.must(os.Remove(filepath.Join(d.library, ".git", "config"))) }, yes},
		"引用的設定檔沒有遠端": {func(d *device) {
			remove(d)
			d.write(filepath.Join(d.library, ".git", "more"), "[user]\n\tname = synthetic\n")
			d.git("config", "include.path", "more")
		}, unsure},
		"空的遠端段落": {func(d *device) { remove(d); config(func(text string) string { return text + section + "\n" })(d) }, no},
		"沒有啟用的工作樹設定": {func(d *device) {
			remove(d)
			d.write(filepath.Join(d.library, ".git", "config.worktree"), section+"\n\turl = https://git.example.invalid/memory.git\n")
		}, no},
		"註解掉的遠端": {func(d *device) {
			remove(d)
			config(func(text string) string { return text + "# " + section + "\n" })(d)
		}, no},
		"沒有版本欄位": {func(d *device) { remove(d); d.git("config", "--unset", "core.repositoryformatversion") }, no},
		"條件不成立的引用有遠端": {func(d *device) {
			remove(d)
			d.write(filepath.Join(d.library, ".git", "more"), section+"\n\turl = https://git.example.invalid/memory.git\n")
			d.git("config", "includeIf.gitdir:/synthetic/nowhere/.path", "more")
		}, unsure},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b, e := importedPair(t)
			b.sync()
			a.on("memory-forget", e)
			b.sync() // 已取得標記
			b.manual()
			c.change(b)
			b.export(newMessage, theme)
			for _, hidden := range []bool{false, true} {
				if hidden {
					defer b.hideGit()()
				}
				switch {
				case c.remote == no || c.remote == unsure && !hidden:
					has(t, "匯入", b.munin(0, "memory-import"), "合成編輯器改用新版。")
					has(t, "原文", b.munin(0, "memory-history", b.chatRef()), "我偏好合成編輯器。")
					if !b.hasIndex() {
						t.Error("查找應提供索引")
					}
				case hidden:
					has(t, "匯入", b.munin(1, "memory-import"), "Git 無法讀取")
				default:
					lacks(t, "匯入", b.munin(0, "memory-import"), "合成編輯器")
					has(t, "原文", b.munin(2, "memory-history", b.chatRef()), "這個項目已排除")
				}
			}
		})
	}
}

// 先在沒有遠端時遺忘，之後才接上遠端：標記已經在提交中，另一台照樣不匯入。
func TestMarksMadeBeforeTheRemote(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	remote := strings.TrimSpace(a.git("remote", "get-url", "origin"))
	a.git("remote", "remove", "origin")
	a.munin(0, "memory-forget", "--id", e.ID, "--seen", e.Version())
	a.munin(0, "memory-sync")
	a.munin(0, "memory-sync", "--remote", remote, "--confirm")
	settled(t, "接上遠端", a, b, true)
}

// 記憶庫有隔離的對象或受保護的內容時，讀不到標記的說明不含 Git 訊息中的檔名。沒有時照常顯示，才看得出原因。
func TestGitMessagesDoNotNameFilesWhenRestricted(t *testing.T) {
	t.Parallel()
	const name = "topics/synthetic-name.md"
	for kind, restrict := range map[string]func(d *device){
		"沒有限制": nil,
		"隔離": func(d *device) {
			d.munin(0, "memory-access", "--limit", "project:p-0123456789abcdef=isolated", "--confirm")
		},
		"受保護": func(d *device) {
			d.write(filepath.Join(d.runtimeRoot(), "sync-limits.json"), `[{"place":"guard","path":"topics/other.md","text":"0"}]`)
		},
	} {
		_, b, _ := importedPair(t)
		b.sync()
		b.munin(0, "memory-import")
		if restrict != nil {
			restrict(b)
		}
		b.hideGit()
		b.write(filepath.Join(b.bin, "git"), "#!/bin/sh\necho 'error: "+name+" is damaged' >&2\nexit 128\n")
		b.must(os.Chmod(filepath.Join(b.bin, "git"), 0o700))
		for _, args := range [][]string{{"memory-import"}, {"memory-history", b.chatRef()}, {"memory-import-apply", "--item", b.chatRef(), "--exclude"}} {
			out := b.munin(1, args...)
			has(t, kind, out, "Git 無法讀取")
			if strings.Contains(out, name) != (restrict == nil) {
				t.Errorf("%s：說出檔名應為 %v：\n%s", kind, restrict == nil, out)
			}
		}
		lacks(t, kind+"的查找", b.munin(0, "memory-search", "--deep", "合成"), name)
	}
}

// 復原只移除一次標記。已移除之後，由另一台留下的標記與這台無關。
func TestTheMarkIsReleasedOnlyOnce(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	a.on("memory-forget", e)
	a.restore(e.ID)
	settled(t, "甲機復原", a, b, false)
	b.on("memory-forget", b.titled("編輯器"))
	a.sync()
	a.sync()
	if len(a.marks()) != 1 || a.offersNew() {
		t.Error("另一台留下的標記不應由這台移除")
	}
	b.sync()
	a.wantGone("甲機")
}

// 徹底刪除同一個對話的一筆之後，另一筆較早的遺忘復原也不解除。
func TestPurgeEndsEveryClaimOnTheChat(t *testing.T) {
	t.Parallel()
	a, b, _ := pair(t)
	for _, d := range []*device{a, b} {
		d.export(editor)
		d.allowExport()
	}
	first := a.save("合成編輯器", "編輯器", "使用合成編輯器。", "--scope", "global", "--more")
	second := a.save("合成編輯器", "快捷鍵", "使用合成快捷鍵。")
	b.sync()
	a.on("memory-forget", first)
	a.purge(second.ID)
	settled(t, "徹底刪除", a, b, true)
	a.restore(first.ID)
	settled(t, "復原另一筆", a, b, true)
}

// 遺忘在保存紀錄之後、移出記憶庫以前中斷，重做後仍可由復原解除。
func TestRedoneForgetStillReleasesTheMark(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	files := map[string]string{}
	for _, path := range []string{"PREFERENCES.md", "history"} {
		a.must(filepath.Walk(filepath.Join(a.library, path), func(path string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() {
				var data []byte
				data, err = os.ReadFile(path)
				files[path] = string(data)
			}
			return err
		}))
	}
	a.manual()
	a.on("memory-forget", e)
	for path, text := range files { // 與中斷時相同：紀錄已保存，內容還在
		a.write(path, text)
	}
	a.on("memory-forget", a.titled("編輯器"))
	settled(t, "重做", a, b, true)
	a.restore(e.ID)
	settled(t, "復原", a, b, false)
}

// 復原後還沒同步，另一台先送出別的修改：已取得的提交仍含原有的標記，但不是新留下的，不擋住這台。
func TestFetchedCommitsDoNotUndoARestore(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	a.on("memory-forget", e)
	b.sync()
	b.prefer("回覆語言", "使用繁體中文回覆。")
	b.sync()
	a.manual()
	a.restore(e.ID)
	a.git("fetch", "-q", "origin")
	if !a.offersNew() || !a.hasIndex() {
		t.Error("原有的標記已由這台復原")
	}
	settled(t, "同步", a, b, false)
}

// 等待移除的標記只屬於當時的記憶庫。改接的記憶庫中，由其他設備留下的同一個標記照常有效。
func TestPendingReleaseStaysInItsOwnLibrary(t *testing.T) {
	t.Parallel()
	a, _, e := importedPair(t)
	a.on("memory-forget", e)
	a.manual()
	a.restore(e.ID)
	other := bareRemote(t)
	c := newDevice(t, "third", other)
	c.export(editor, theme)
	c.allowExport()
	saved := c.save("合成編輯器", "編輯器", "使用合成編輯器。")
	c.sync()
	c.on("memory-forget", saved)
	c.sync()
	a.library = newDevice(t, "another-memory", other).library
	a.munin(0, "memory-init", "--data-root", a.library, "--confirm")
	a.munin(0, "memory-sync", "--take-over")
	for range 2 {
		if len(a.marks()) != 1 || a.offersNew() {
			t.Errorf("另一個記憶庫的標記應仍有效：%v", a.marks())
		}
		a.sync()
	}
}

// 同一個對話的兩筆都遺忘時，復原其中一筆不解除，兩筆都復原才解除。
func TestTheLastRestoreReleasesTheMark(t *testing.T) {
	t.Parallel()
	a, b, _ := pair(t)
	for _, d := range []*device{a, b} {
		d.export(editor)
		d.allowExport()
	}
	first := a.save("合成編輯器", "編輯器", "使用合成編輯器。", "--scope", "global", "--more")
	second := a.save("合成編輯器", "快捷鍵", "使用合成快捷鍵。")
	b.sync()
	a.on("memory-forget", first)
	a.on("memory-forget", second)
	a.restore(first.ID)
	settled(t, "復原一筆", a, b, true)
	a.restore(second.ID)
	settled(t, "都復原", a, b, false)
}

// 整理未送出的歷史後，遺忘當時的提交只留在 refs/munin/，仍認得是同一個記憶庫，復原照樣移除標記。
func TestCleanedHistoryStillReleasesTheMark(t *testing.T) {
	t.Parallel()
	a, b, e := importedPair(t)
	b.sync()
	a.manual()
	a.write(filepath.Join(a.library, "private", "note.md"), "合成的本機內容\n")
	a.git("add", "-f", "private/note.md")
	a.git("commit", "-qm", "synthetic") // 不能送出，因此須整理歷史
	head := a.git("rev-parse", "HEAD")
	a.on("memory-forget", e)
	has(t, "同步", a.munin(3, "memory-sync"), "--clean-history")
	a.munin(0, "memory-sync", "--clean-history", "--confirm")
	if err := a.command("git", "-C", a.library, "merge-base", "--is-ancestor", strings.TrimSpace(head), "HEAD").Run(); err == nil {
		t.Fatal("當時的提交應已離開歷史")
	}
	a.git("reflog", "expire", "--expire=now", "--all")
	a.git("gc", "-q", "--prune=now")
	settled(t, "整理歷史", a, b, true)
	a.restore(e.ID)
	settled(t, "復原", a, b, false)
}
