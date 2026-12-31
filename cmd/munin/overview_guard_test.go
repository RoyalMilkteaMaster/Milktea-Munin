package main

import (
	"bytes"
	"cmp"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/cryptotest"

	"milktea-munin/memory"
)

// 概覽的整檔保護：由命令的登記表與旗標說明列舉所有能改變概覽的命令，標記之後可能有同一專案的概覽時都要拒絕。
// 之後新增的 memory-* 與 project-* 命令會自動列入，不需修改本檔。

const (
	guardMark = "\n## 筆記\n" + pemBegin + " PRIVATE KEY-----\nMIIE\n"
	orphan    = "p-00000000000000cc" // 只有候選，沒有概覽的專案
)

// overviewGuard 是記憶庫的一種起始狀態：甲有概覽與要取代它的候選，乙的概覽本身是待確認，另有一個沒有概覽的專案的候選。
type overviewGuard struct {
	readFixture
	base  map[string]string // 整個使用者環境
	other string            // 沒有登記的專案目錄
	ids   []string          // 概覽與候選的識別，第一個是甲的概覽
}

// overviewCommand 是內容可見時會改變概覽的一組參數。
type overviewCommand struct {
	args   []string
	owners []string // 改變的概覽屬於哪些既有專案，只另建新專案時為空
	diff   string
}

func newOverviewGuard(t *testing.T) overviewGuard {
	t.Helper()
	onDay(t, "2026-01-05")
	t.Setenv("MUNIN_EPHEMERAL", "0")
	g := overviewGuard{readFixture: newReadFixture(t)}
	g.other = newProject(t, filepath.Join(g.home, "丙"), "丙")
	for _, id := range []string{g.idA, g.idB} {
		data, _ := os.ReadFile(filepath.Join(g.library, "project-overviews", id+".md"))
		g.ids = append(g.ids, memory.ParseDocument(data).Entries()[0].ID)
		if id == g.idB {
			write(t, filepath.Join(g.library, "project-overviews", id+".md"), strings.Replace(string(data), `"active"`, `"pending"`, 1))
		}
	}
	g.add(t, "notes.md", item(0x50, "甲", "overview", `"project:`+g.idA+`"`, "pending", `,"replaces":"`+g.ids[0]+`"`, "- 簡介：候選"))
	g.add(t, "preferences/z.md", item(0x51, "己", "overview", `"project:`+orphan+`"`, "pending", "", "- 簡介：候選"))
	g.ids = append(g.ids, "m-0000000000000050", "m-0000000000000051")
	g.base = snapshot(t, g.home)
	return g
}

// commandFlags 由命令的說明取得旗標，值表示需要參數。對話情境的旗標只限制授權，不影響寫入的內容，因此不列入。
func commandFlags(name string) map[string]bool {
	var out bytes.Buffer
	run([]string{name, "-h"}, &out, &out)
	found := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^  -(\S+)( \S+)?`).FindAllStringSubmatch(out.String(), -1) {
		found[m[1]] = m[2] != ""
	}
	context, shared := flag.NewFlagSet("", flag.ContinueOnError), true
	contextFlags(context)
	context.VisitAll(func(f *flag.Flag) { shared = shared && found[f.Name] })
	if shared {
		context.VisitAll(func(f *flag.Flag) { delete(found, f.Name) })
	}
	return found
}

func (g overviewGuard) run(t *testing.T, args []string) (code int, out string, after map[string]string) {
	t.Helper()
	cryptotest.SetGlobalRandom(t, 13)
	var text bytes.Buffer
	code = run(args, &text, &text)
	return code, text.String(), snapshot(t, g.home)
}

// overviews 是每一筆概覽的位置與版本，以及概覽目錄內的檔案，值是所屬的專案。
func overviews(files map[string]string) map[string]string {
	found := map[string]string{}
	for name, text := range files {
		if !strings.HasPrefix(name, "agents-memory/") || path.Ext(name) != ".md" {
			continue
		}
		inside := strings.Contains(name, "/project-overviews/")
		if inside {
			found[name+"\n"+text] = ""
		}
		for _, e := range memory.ParseDocument([]byte(text)).Entries() {
			if inside || e.Kind == "overview" {
				found[name+" "+e.ID+" "+e.Version()] = projectID.FindString(strings.Join(e.Scope, " "))
			}
		}
	}
	return found
}

// find 以旗標的所有組合執行命令，找出會改變概覽的，最多 5 個旗標。
// 只留下最小的組合與再多一個旗標的組合，後者可能是略過檢查的旗標。
func (g overviewGuard) find(t *testing.T, name string) (found []overviewCommand, runs int) {
	t.Helper()
	version, before := map[string]string{}, overviews(g.base)
	for _, text := range g.base {
		for _, e := range memory.ParseDocument([]byte(text)).Entries() {
			version[e.ID] = e.Version()
		}
	}
	// VERSION 是同一組參數中 --id 指定的那一筆的版本，沒有時為甲的概覽。
	known := map[string][]string{
		"id": g.ids, "seen": {"VERSION"}, "current": {version[g.ids[0]]}, "dir": {g.other}, "project": {g.idA}, "scope": {"project:" + g.idA},
		"basis": {"requested"}, "kind": {"overview"}, "title": {"新標題"}, "body": {"- 簡介：新內容"}, "source": {"user:x"}, "level": {"yellow"}, "reason": {"原因"}, "time": {"2026-01-05"}, "exception": {"例外"},
		"name": {"新名稱"}, "summary": {"新簡介"}, "progress": {"新進度"}, "state": {"暫停"}, "doc": {"CONTEXT.md"},
		"budget": {"2000"}, "continue": {"VERSION:0"}, "known": {"VERSION"}, "domain": {"x"}, "data-root": {g.library}, "strategy": {"auto"}, "density": {"full"}, "layer": {"global"},
		"limit": {"project:" + g.idB + "=read-only"}, "ephemeral": {"read-only"}, "ephemeral-dir": {g.other}, "remove-ephemeral-dir": {g.other},
	}
	// 之後新增的旗標各試一次這些值。
	unknown := []string{g.ids[0], "VERSION", g.idA, filepath.Join(g.library, "project-overviews", g.idA+".md"), "x"}

	flags := commandFlags(name)
	order := slices.Sorted(maps.Keys(flags))
	smaller := map[string][][]string{} // 影響相同專案的組合
	try := func(chosen []string) {
		runs++
		args, id := []string{name}, g.ids[0]
		for _, c := range chosen {
			if v, ok := strings.CutPrefix(c, "--id="); ok {
				id = v
			}
		}
		for _, c := range chosen {
			args = append(args, strings.Replace(c, "VERSION", version[id], 1))
		}
		_, _, after := g.run(t, args)
		if maps.Equal(g.base, after) {
			return
		}
		restore(t, g.home, g.base)
		c := overviewCommand{args: args, diff: changes(withoutMark(g.base), withoutMark(after))}
		touched, now := false, overviews(after)
		for _, m := range [][2]map[string]string{{before, now}, {now, before}} {
			for key, project := range m[0] {
				if _, ok := m[1][key]; ok {
					continue
				}
				touched = true
				if slices.Contains([]string{g.idA, g.idB, orphan}, project) && !slices.Contains(c.owners, project) {
					c.owners = append(c.owners, project)
				}
			}
		}
		if !touched {
			return
		}
		slices.Sort(c.owners)
		key := strings.Join(c.owners, " ")
		if !slices.ContainsFunc(smaller[key], func(s []string) bool {
			return len(chosen)-len(s) > 1 && !slices.ContainsFunc(s, func(arg string) bool { return !slices.Contains(chosen, arg) })
		}) {
			found = append(found, c)
		}
		smaller[key] = append(smaller[key], chosen)
	}
	var pick func(from, size int, chosen []string)
	pick = func(from, size int, chosen []string) {
		if size == 0 {
			try(chosen)
			if len(chosen) < 3 { // 不帶旗標的參數
				try(append(slices.Clone(chosen), g.ids[0]))
			}
			return
		}
		for i := from; i < len(order); i++ {
			if !flags[order[i]] {
				pick(i+1, size-1, append(slices.Clone(chosen), "--"+order[i]))
				continue
			}
			values := known[order[i]]
			if values == nil {
				values = unknown
			}
			for _, v := range values {
				pick(i+1, size-1, append(slices.Clone(chosen), "--"+order[i]+"="+v))
			}
		}
	}
	for size := range min(len(order), 5) + 1 {
		pick(0, size, nil)
	}
	return found, runs
}

// aroundItem 是復原紀錄中隨檔案其餘內容改變的欄位：其餘內容的摘要與整批的鑑別碼。
var aroundItem = regexp.MustCompile(`"(?:rest|mac)":"[0-9a-f]+"`)

// withoutMark 略過加在結尾的標記與空白行，供比較可見與遮蔽後的變更。
func withoutMark(files map[string]string) map[string]string {
	plain := map[string]string{}
	for name, text := range files {
		plain[name] = strings.TrimRight(strings.TrimSuffix(text, strings.TrimLeft(guardMark, "\n")), "\n")
	}
	if text, ok := plain[".munin/forgotten.json"]; ok {
		plain[".munin/forgotten.json"] = aroundItem.ReplaceAllString(text, "")
	}
	return plain
}

// violations 逐一把標記加在各檔案的結尾，比較每個命令在可見與遮蔽後的結果。
// project-update 更新同一專案會因標記被拒時，其他命令也必須被拒。不會被拒時，成功的命令須與可見時的變更相同。
func (g overviewGuard) violations(t *testing.T, commands []overviewCommand) (problems []string) {
	t.Helper()
	defer func() { restore(t, g.home, g.base) }()
	for _, place := range []string{
		"project-overviews/" + g.idA + ".md", "project-overviews/" + g.idB + ".md", "project-overviews/copy.md", "private/project-overviews/p-copy.md",
		"notes.md", "private/notes.md", "MEMORY.md", "private/archive/x.md", "lessons/red/data.md", "preferences/z.md",
	} {
		start := func() map[string]string {
			restore(t, g.home, g.base)
			full := filepath.Join(g.library, filepath.FromSlash(place))
			old, _ := os.ReadFile(full)
			write(t, full, strings.TrimRight(string(old), "\n")+"\n"+guardMark)
			return snapshot(t, g.home)
		}
		refused := map[string]bool{}
		for _, project := range []string{g.idA, g.idB, orphan} {
			start()
			code, out, _ := g.run(t, []string{"project-update", "--project", project, "--summary", "基準"})
			refused[project] = code == exitFailed && strings.Contains(out, "PEM 的起始標記")
		}
		for _, c := range commands {
			before := start()
			code, out, after := g.run(t, c.args)
			wrote := changes(before, after)
			same := changes(withoutMark(before), withoutMark(after))
			switch {
			case slices.ContainsFunc(c.owners, func(project string) bool { return refused[project] }):
				if code != exitFailed || wrote != "" || !strings.Contains(out, "PEM 的起始標記") {
					problems = append(problems, fmt.Sprintf("標記在 %s，project-update 會被拒，但 %v 的結束碼是 %d，變更 %q\n%s", place, c.args, code, wrote, out))
				}
			case code == exitOK && same != c.diff:
				problems = append(problems, fmt.Sprintf("標記在 %s，%v 的結束碼是 %d，與可見時的變更不同：\n%s\n----\n%s", place, c.args, code, c.diff, same))
			}
		}
	}
	return problems
}

// B25：每個能改變概覽的命令都套用同一份保護，不得比 project-update 寬鬆。
func TestEveryCommandGuardsMaskedOverviews(t *testing.T) {
	g := newOverviewGuard(t)
	writers := map[string]int{}
	for _, name := range slices.Sorted(maps.Keys(commands)) {
		if !strings.HasPrefix(name, "memory-") && !strings.HasPrefix(name, "project-") {
			continue // 不使用記憶條目，見 TestOnlyTheSharedWriterChangesMemory
		}
		found, runs := g.find(t, name)
		t.Logf("%s：%d 種組合，%d 種會改變概覽", name, runs, len(found))
		for _, c := range found {
			t.Logf("  %v", c.args[1:])
		}
		writers[name] = len(found)
		for _, problem := range g.violations(t, found) {
			t.Error(problem)
		}
	}
	if writers["memory-pending"] == 0 || writers["project-update"] == 0 {
		t.Errorf("列舉沒有找到已知會改變概覽的命令：%v", writers)
	}
}

// 徹底刪除須有當時的範圍代碼，復原須先有遺忘的內容，上面的列舉走不到，因此另外執行。
func TestPurgeAndRestoreGuardMaskedOverviews(t *testing.T) {
	g := newOverviewGuard(t)
	at := func(place string) string { return filepath.Join(g.library, filepath.FromSlash(place)) }
	version := func(files map[string]string, id string) string {
		for _, text := range files {
			for _, e := range memory.ParseDocument([]byte(text)).Entries() {
				if e.ID == id {
					return e.Version()
				}
			}
		}
		t.Fatal("找不到", id)
		return ""
	}
	purged := func(id string) (int, string) {
		code, out := safely("memory-purge", "--id", id)
		if code != exitNeedsConfirm {
			return code, out
		}
		return safely("memory-purge", "--id", id, "--confirm", field(t, out, "範圍代碼："))
	}
	seen := map[bool]int{}
	for _, place := range []string{
		"project-overviews/" + g.idA + ".md", "project-overviews/" + g.idB + ".md", "project-overviews/copy.md", "private/project-overviews/p-copy.md",
		"notes.md", "private/notes.md", "MEMORY.md", "private/archive/x.md", "lessons/red/data.md", "preferences/z.md",
	} {
		for i, id := range g.ids {
			project := []string{g.idA, g.idB, g.idA, orphan}[i]
			for name, act := range map[string]func() (int, string){
				"徹底刪除": func() (int, string) { return purged(id) },
				"復原":   func() (int, string) { return safely("memory-restore", "--id", id) },
			} {
				restore(t, g.home, g.base)
				if name == "復原" {
					munin(t, exitOK, "memory-forget", "--id", id, "--seen", version(g.base, id), "--confirm")
				}
				old, _ := os.ReadFile(at(place))
				write(t, at(place), strings.TrimRight(string(old), "\n")+"\n"+guardMark)
				before := snapshot(t, g.home)
				code, out := safely("project-update", "--project", project, "--summary", "基準")
				refused := code == exitFailed && strings.Contains(out, "PEM 的起始標記")
				restore(t, g.home, before)
				code, out = act()
				seen[refused]++
				if refused && (code != exitFailed || !strings.Contains(out, "PEM 的起始標記") || changes(before, snapshot(t, g.home)) != "") {
					t.Errorf("標記在 %s，project-update 會被拒，但%s %s 的結束碼是 %d：\n%s", place, name, id, code, out)
				}
				if data := readFile(t, at(place)); !strings.HasSuffix(data, strings.TrimLeft(guardMark, "\n")) || strings.Contains(out, "MIIE") {
					t.Errorf("%s %s 後標記與之後的內容應不變，也不顯示：\n%s\n%s", name, id, data, out)
				}
			}
		}
	}
	if seen[true] == 0 || seen[false] == 0 {
		t.Errorf("兩種情況都要測到：%v", seen)
	}
}

// 之後新增的命令沒有經過共用寫入處時，上面的列舉要找得出來；經過時不需另外處理。
func TestNewCommandsCannotSkipTheOverviewGuard(t *testing.T) {
	g := newOverviewGuard(t)
	for name, save := range map[string]func(file string, e memory.Entry) error{
		"memory-direct": func(file string, e memory.Entry) error {
			data, _ := os.ReadFile(file)
			doc := memory.ParseDocument(data)
			e.Body = "- 簡介：匯入"
			if err := doc.Put(e); err != nil {
				return err
			}
			return os.WriteFile(file, doc.Bytes(), 0o600)
		},
		"memory-shared": func(file string, e memory.Entry) error {
			seen := e.Version()
			e.Body = "- 簡介：匯入"
			return memory.SaveEntry(filepath.Join(g.home, ".munin"), file, seen, e)
		},
	} {
		commands[name] = command{"測試用", func(args []string, stdout, stderr io.Writer) int {
			flags := flag.NewFlagSet(name, flag.ContinueOnError)
			flags.SetOutput(stderr)
			from := flags.String("from", "", "這個旗標沒有列在測試中")
			apply := flags.Bool("apply", false, "執行")
			if flags.Parse(args) != nil || !*apply {
				return exitUsage
			}
			file := filepath.Join(g.library, "project-overviews", g.idA+".md")
			data, _ := os.ReadFile(file)
			for _, e := range memory.ParseDocument(data).Entries() {
				if e.ID != *from {
					continue
				}
				if err := save(file, e); err != nil {
					fmt.Fprintln(stderr, err)
					return exitFailed
				}
				return exitOK
			}
			return exitUsage
		}}
		found, _ := g.find(t, name)
		problems := g.violations(t, found)
		delete(commands, name)
		if len(found) == 0 || (len(problems) > 0) != (name == "memory-direct") {
			t.Errorf("%s：找到 %d 種會改變概覽的組合，%d 個問題\n%s", name, len(found), len(problems), strings.Join(problems, "\n"))
		}
	}
}

// 不能決定的概覽候選不提供命令，並說明原因。無權得知的位置不列出。
func TestLockedOverviewCandidatesOfferNoCommand(t *testing.T) {
	g := newOverviewGuard(t)
	data, _ := os.ReadFile(filepath.Join(g.library, "notes.md"))
	decide := []string{"memory-pending", "--id", g.ids[2], "--seen", memory.ParseDocument(data).Entries()[0].Version()}
	wantContains(t, munin(t, exitOK, "memory-pending"), "--id "+g.ids[2]+" --seen", "--id "+g.ids[1]+" --seen")
	for place, limit := range map[string]string{"private/notes.md": "", "private/archive/x.md": "", "project-overviews/copy.md": "project:" + g.idB} {
		restore(t, g.home, g.base)
		mark := guardMark
		if limit != "" {
			memoryAccess(t, exitOK, "--limit", limit+"=isolated")
			mark = item(0x60, pemBegin, "overview", `"project:`+g.idB+`"`, "active", "", "")
		}
		g.add(t, place, mark)
		listed := place == "private/notes.md"
		more := []string{"--project", g.idA, "--ai", "codex"} // 有隔離對象時須指明情境
		out := munin(t, exitOK, slices.Concat(decide, more)...)
		wantContains(t, out, "候選", "目前不能採用，也不能捨棄", "整個 PEM 區塊")
		wantLacks(t, out, "--accept", "--discard")
		for _, how := range []string{"--accept", "--discard"} {
			refused := munin(t, exitFailed, slices.Concat(decide, more, []string{how})...)
			if strings.Contains(slashed(refused), place) != listed || strings.Contains(refused, "這次對話無權得知") == listed {
				t.Errorf("%s：是否指出位置應為 %v\n%s", place, listed, refused)
			}
		}
	}
	// 整段移除後恢復正常。
	restore(t, g.home, g.base)
	munin(t, exitOK, append(decide, "--discard")...)

	// 誤放在概覽目錄的其他種類候選，所在檔案含標記時同樣不能改寫。
	misplaced := item(0x74, "偏好", "preference", `"global"`, "pending", "", "正文")
	decide = []string{"memory-pending", "--id", "m-0000000000000074", "--seen", memory.ParseDocument([]byte(misplaced)).Entries()[0].Version()}
	g.add(t, "project-overviews/copy.md", misplaced)
	wantContains(t, munin(t, exitOK, decide...), "--accept", "--discard")
	g.add(t, "project-overviews/copy.md", guardMark)
	wantLacks(t, munin(t, exitOK, decide...), "--accept", "--discard")
	for _, how := range []string{"--accept", "--discard"} {
		wantContains(t, munin(t, exitFailed, append(decide, how)...), "project-overviews/copy.md")
	}
}

// B25：直接呼叫共用寫入處也不能略過。其他種類的內容不受影響，只有概覽目錄內含標記的檔案不能改寫。
func TestSharedWriterGuardsOverviews(t *testing.T) {
	g := newOverviewGuard(t)
	at := func(file string) string { return filepath.Join(g.library, filepath.FromSlash(file)) }
	entries := func(file string) []memory.Entry {
		data, _ := os.ReadFile(at(file))
		return memory.ParseDocument(data).Entries()
	}
	own, private := "project-overviews/"+g.idA+".md", "private/project-overviews/"+g.idA+".md"
	bare := "project-overviews/" + orphan + ".md"
	write(t, at(bare), strings.Replace(item(0x72, "己", "", `"project:`+orphan+`"`, "active", "", "- 簡介：沒有種類"), `"kind":"",`, "", 1))
	for file, id := range map[string]int{"notes.md": 0x73, "project-overviews/copy.md": 0x71} {
		g.add(t, file, item(id, "偏好", "preference", `"global"`, "active", "", "正文"))
	}
	base := snapshot(t, g.home)
	overview, plain, unnamed, stray := entries(own)[0], entries("PREFERENCES.md")[0], entries(bare)[0], entries("project-overviews/copy.md")[0]
	candidate, beside := entries("notes.md")[0], entries("notes.md")[1]
	moved, archived, retyped := overview, overview, candidate
	moved.ID, archived.Status = "m-0000000000000070", "archived"
	retyped.Kind, retyped.Scope, retyped.Status = "preference", []string{"global"}, "active"
	for _, e := range []*memory.Entry{&overview, &plain, &unnamed, &stray, &beside} {
		e.Body += "\n新內容"
	}
	for name, c := range map[string]struct {
		mark, file, seen string
		entry            memory.Entry
		refused          bool
	}{
		"修改":           {"private/notes.md", own, overview.Version(), overview, true},
		"停用":           {"private/notes.md", own, archived.Version(), archived, true},
		"另存到本機限定的位置":   {own, private, "", moved, true},
		"另存到其他位置":      {own, "decisions/new.md", "", moved, true},
		"同一檔案有標記":      {own, own, overview.Version(), overview, true},
		"改成其他種類":       {"private/notes.md", "notes.md", retyped.Version(), retyped, true},
		"種類由位置決定":      {"private/notes.md", bare, unnamed.Version(), unnamed, true},
		"與概覽同一檔案的其他種類": {"private/notes.md", "notes.md", beside.Version(), beside, false},
		"不相關的檔案":       {"lessons/red/data.md", own, overview.Version(), overview, false},
		"其他種類":         {own, "PREFERENCES.md", plain.Version(), plain, false},
		"其他種類，概覽目錄的檔案": {"project-overviews/copy.md", "project-overviews/copy.md", stray.Version(), stray, true},
	} {
		t.Run(name, func(t *testing.T) {
			restore(t, g.home, base)
			g.add(t, c.mark, guardMark)
			before := snapshot(t, g.home)
			err := memory.SaveEntry(filepath.Join(g.home, ".munin"), at(c.file), c.seen, c.entry)
			if refused := err != nil && strings.Contains(err.Error(), "PEM 的起始標記"); refused != c.refused || err != nil != c.refused {
				t.Fatalf("應被拒：%v，結果 %v", c.refused, err)
			}
			if c.refused {
				wantSame(t, before, snapshot(t, g.home))
				if strings.Contains(slashed(err.Error()), c.mark) != (c.mark == c.file) { // 不知道對話的授權，其他檔案的位置不列出
					t.Errorf("列出的位置不正確：%v", err)
				}
			}
		})
	}
}

// B23-③：概覽檔案的後面看不到時，沒有登記的位置不能自動另建專案，由使用者以 --new 決定。
func TestMaskedTailKeepsTheChoiceOfProject(t *testing.T) {
	const begin = pemBegin + " PRIVATE KEY-----"
	g := newOverviewGuard(t)
	own := g.base["agents-memory/project-overviews/"+g.idA+".md"]
	cut := strings.TrimRight(own, "\n")
	for _, file := range []string{"project-overviews/" + g.idA + ".md", "private/project-overviews/" + g.idA + ".md", "project-overviews/" + orphan + ".md", "project-overviews/copy.md"} {
		for _, owner := range []string{g.idA, orphan} {
			second := item(0x70, "丙", "overview", `"project:`+owner+`"`, "active", "", "- 簡介：同名")
			for how, text := range map[string]string{
				"可見": cut + "\n\n" + second, "第一筆的正文": cut + "\n" + begin + "\n\n" + second, "獨立的手寫段落": cut + "\n\n## 筆記\n" + begin + "\n\n" + second,
				"第二筆的標題": cut + "\n\n" + strings.Replace(second, "丙", "丙 "+begin, 1),
			} {
				for _, args := range [][]string{nil, {"--summary", "新簡介"}, {"--progress", "新進度"}, {"--name", "己"}, {"--new"}, {"--new", "--progress", "新進度"}} {
					restore(t, g.home, g.base)
					os.Remove(filepath.Join(g.library, "project-overviews", g.idA+".md"))
					write(t, filepath.Join(g.library, filepath.FromSlash(file)), text)
					before := snapshot(t, g.home)
					want := exitNeedsConfirm
					if slices.Contains(args, "--new") {
						want = exitOK
					}
					code, out, after := g.run(t, append([]string{"project-update", "--dir", g.other}, args...))
					if code != want || want != exitOK && !maps.Equal(before, after) || want != exitOK && how != "可見" && !strings.Contains(out, "PEM 的起始標記") {
						t.Errorf("%s，第二筆屬於 %s，%s，%v：結束碼 %d，預期 %d\n%s", file, owner, how, args, code, want, out)
					}
				}
			}
		}
	}
}

// writers 是能改變檔案的函式，依匯入路徑列出。os.Mkdir 等只建立目錄的不算。
var writers = map[string]*regexp.Regexp{
	"os":                   regexp.MustCompile(`^(WriteFile|Rename|Remove|RemoveAll|Create|CreateTemp|OpenFile|OpenRoot|NewFile|Truncate|Symlink|Link|CopyFS)$`),
	"io/ioutil":            regexp.MustCompile(`^(WriteFile|TempFile)$`),
	"milktea-munin/memory": regexp.MustCompile(`^(WriteFileAtomic|removeFile)$`),
	// 系統呼叫只允許檔案鎖。
	"syscall": regexp.MustCompile(`^(Open|Creat|Rename|Unlink|Rmdir|Truncate|Ftruncate|Link|Symlink|Write|Pwrite|Syscall|RawSyscall|CreateFile|MoveFile|DeleteFile|RemoveDirectory|WriteFile|NewLazyDLL|LoadDLL|LoadLibrary)`),
}

// directWrites 列出原始碼中直接使用上述函式的位置，格式是「所在的函式 使用的函式」，套件層級的宣告沒有所在的函式。
// 以匯入路徑辨識套件，因此別名與句點匯入也算。所有引用都算，不只呼叫，因此先把函式放進變數或當成參數也算。
// inside 是檔案所屬套件的匯入路徑，套件內不寫套件名稱也能使用自己的函式。
func directWrites(t *testing.T, name string, source any, inside string) []string {
	t.Helper()
	return directUses(t, name, source, inside, func(at, name string) bool { return writers[at] != nil && writers[at].MatchString(name) })
}

func directUses(t *testing.T, name string, source any, inside string, writes func(at, name string) bool) (found []string) {
	t.Helper()
	tree, err := parser.ParseFile(token.NewFileSet(), name, source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	packages, bare := map[string]string{}, []string{inside}
	for _, spec := range tree.Imports {
		at, _ := strconv.Unquote(spec.Path.Value)
		switch {
		case spec.Name == nil:
			packages[path.Base(at)] = at
		case spec.Name.Name == ".":
			bare = append(bare, at)
		default:
			packages[spec.Name.Name] = at
		}
	}
	for _, decl := range tree.Decls {
		in := ""
		if f, ok := decl.(*ast.FuncDecl); ok {
			in = f.Name.Name
			if f.Recv != nil {
				of := f.Recv.List[0].Type
				if star, ok := of.(*ast.StarExpr); ok {
					of = star.X
				}
				in = of.(*ast.Ident).Name + "." + in
			}
		}
		var visit func(n ast.Node) bool
		visit = func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl: // 名稱本身不是引用
				ast.Inspect(n.Type, visit)
				if n.Body != nil {
					ast.Inspect(n.Body, visit)
				}
				return false
			case *ast.SelectorExpr:
				if of, ok := n.X.(*ast.Ident); ok && writes(packages[of.Name], n.Sel.Name) {
					found = append(found, in+" "+n.Sel.Name)
				}
				ast.Inspect(n.X, visit) // 欄位與方法的名稱不是引用
				return false
			case *ast.Ident:
				if slices.ContainsFunc(bare, func(at string) bool { return writes(at, n.Name) }) {
					found = append(found, in+" "+n.Name)
				}
			}
			return true
		}
		ast.Inspect(decl, visit)
	}
	return found
}

func TestDirectWritesAreFoundHoweverTheyAreWritten(t *testing.T) {
	for name, c := range map[string]struct {
		source, inside string
		want           []string
	}{
		"直接呼叫":       {`import "os"; func f() { os.WriteFile("", nil, 0) }`, "", []string{"f WriteFile"}},
		"套件層級的函式變數":  {`import "os"; var put = os.WriteFile; func f() { put("", nil, 0) }`, "", []string{" WriteFile"}},
		"函式內的函式變數":   {`import "os"; func f() { put := os.Rename; put("", "") }`, "", []string{"f Rename"}},
		"匯入別名":       {`import fs2 "os"; func f() { fs2.WriteFile("", nil, 0) }`, "", []string{"f WriteFile"}},
		"別名加上函式變數":   {`import fs2 "os"; var put = fs2.Remove`, "", []string{" Remove"}},
		"句點匯入":       {`import . "os"; func f() { WriteFile("", nil, 0) }`, "", []string{"f WriteFile"}},
		"當成參數":       {`import "os"; func f() { use(os.RemoveAll) }`, "", []string{"f RemoveAll"}},
		"放在結構或集合":    {`import "os"; var all = map[string]any{"x": os.Create}`, "", []string{" Create"}},
		"匿名函式":       {`import "os"; var put = func() { os.Truncate("", 0) }`, "", []string{" Truncate"}},
		"方法":         {`import "os"; func (s *store) save() { os.Link("", "") }`, "", []string{"store.save Link"}},
		"舊的套件":       {`import "io/ioutil"; func f() { ioutil.WriteFile("", nil, 0) }`, "", []string{"f WriteFile"}},
		"系統呼叫":       {`import "syscall"; func f() { syscall.Unlink("") }`, "", []string{"f Unlink"}},
		"共用的寫檔函式":    {`import m "milktea-munin/memory"; var put = m.WriteFileAtomic`, "", []string{" WriteFileAtomic"}},
		"套件內的寫檔函式":   {`func f() { put := WriteFileAtomic; put("", nil) }`, "milktea-munin/memory", []string{"f WriteFileAtomic"}},
		"只是同名":       {`import "os"; func WriteFile() { doc.Remove(os.Args[0]); os.ReadFile(""); WriteFile() }`, "", nil},
		"宣告寫檔函式本身不算": {`func WriteFileAtomic() {}`, "milktea-munin/memory", nil},
	} {
		if got := directWrites(t, name+".go", "package x; "+c.source, c.inside); !slices.Equal(got, c.want) {
			t.Errorf("%s：找到 %q，預期 %q", name, got, c.want)
		}
	}
}

// 直接寫檔的程式只能是下列與記憶條目無關的函式，其他都須經過 prepareEdits 與 writeFiles，概覽與起始標記的保護都在那裡。
func TestOnlyTheSharedWriterChangesMemory(t *testing.T) {
	allowed := map[string][]string{
		"memory": {
			"writeFiles",                                                                                           // 共用的寫入處
			"writeTemp", "WriteFileAtomic", "editConfig", "Access.writePreference", "Access.recordChat", "TryLock", // 本機設定、設定值與鎖
			"writeState",                                       // 這台電腦的匯入紀錄與金鑰
			"createIfMissing", "excludePrivate", "checkAccess", // memory-init 只建立缺少的檔案與補上 .gitignore
			"claimExecutor", "repository.commitTree", "SyncState.save", "keepLimits", // Git 目錄內的執行者與暫存索引，以及 Runtime Root 的同步狀態與限制的紀錄
			"syncRun.removeEmptyFolders",                // 只移除空目錄
			"removeFile",                                // 移除檔案的函式，使用它的每一處也要列在這裡
			"saveForgotten", "exclude", "writer.forget", // 只移除這台電腦的復原紀錄、它的金鑰與匯入紀錄
			"openRegular", // 只以唯讀開啟，需要 OpenFile 才能指定不等待具名管道
			"unwrite",     // 還原時只移除這次建立、現在是空的目錄，檔案的還原仍經過 writeFiles
		},
		"cmd/munin": {"tellOnce"}, // 通知的紀錄，由主線的 notices.go 提供
	}
	outside := []string{"environment", "keeper", "release", "ai-platforms", "tests"} // 只寫自己的設定、狀態與成品
	root, checked := filepath.Join("..", ".."), 0
	err := filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
			return err
		}
		rel, _ := filepath.Rel(root, file)
		dir := filepath.ToSlash(filepath.Dir(rel))
		if top, _, _ := strings.Cut(dir, "/"); slices.Contains(outside, top) {
			return nil
		}
		for _, use := range directWrites(t, file, nil, "milktea-munin/"+dir) {
			checked++
			if in, called, _ := strings.Cut(use, " "); in == "" || !slices.Contains(allowed[dir], in) {
				t.Errorf("%s 的 %s 直接使用 %s。寫入記憶庫時請改用 memory.SaveEntry 等經過 prepareEdits 的函式，確認與記憶條目無關時才加入清單", filepath.ToSlash(rel), cmp.Or(in, "套件層級的宣告"), called)
			}
		}
		return nil
	})
	if err != nil || checked == 0 {
		t.Fatal(checked, err)
	}
}

// 匯入的命令只能使用下列已由 memory 套件判定過的結果，不能自行讀取記憶庫或另外判斷。memory 套件內的輸出由 TestMemoryContentIsJudgedBeforeItIsShown 檢查。
func TestImportCommandsOnlyShowJudgedContent(t *testing.T) {
	allowed := map[string]*regexp.Regexp{
		"milktea-munin/memory": regexp.MustCompile(`^(Import|ImportSources|DecideImport|SetChatScope|ReadHistory|FindHidden|ClearScopeNotices|AllowImportSource|RemoveImportSource` + // 結果由 memory 判定
			`|ImportReport|ImportRequest|ImportDecision|ImportSource|ImportRange|ImportKind|Candidate|HistoryRequest|Context|InvalidInput|Restricted|NeedsConfirmation|SecretError` + // 型別
			`|ScopeNotice|HoldConfig` + // 範圍通知的識別與範圍已在 plan 經過 id 與 tags；HoldConfig 只取得設定的鎖並核對記憶庫
			`|ImportNotes|ImportChats|ImportBudget|ImportFormats|Hidden|None|Read|Write|EstimateTokens|MaskSecrets)$`), // 常數與不接觸記憶庫的函式
		"os":            regexp.MustCompile(`^(File|ModeCharDevice|Stat)$`), // 判斷輸出是不是終端機，以及背景作業的狀態檔是否存在
		"path/filepath": regexp.MustCompile(`^Join$`),
		"io/fs":         regexp.MustCompile(`^$`),
		"io/ioutil":     regexp.MustCompile(`^$`),
	}
	files, err := filepath.Glob("memory_import*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		for _, use := range directUses(t, file, nil, "milktea-munin/cmd/munin", func(at, name string) bool {
			if allowed[at] != nil {
				checked++
			}
			return allowed[at] != nil && !allowed[at].MatchString(name)
		}) {
			t.Errorf("%s 的 %s：確認結果已由 memory 套件判定，不會說出讀取不提供的內容時，才加入清單", file, use)
		}
	}
	if checked < 30 {
		t.Errorf("只檢查了 %d 處", checked)
	}
}
