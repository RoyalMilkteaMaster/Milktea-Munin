package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/environment"
	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
	"milktea-munin/tests/syncforms"
)

// 同步的授權：條目的範圍或任一來源屬於不得同步的對象時，不進 Git 也不接收。等鎖之後以當下的設定為準。

// limited 是可以設限的對象，near 是寫法相近的另一個對象。
type limited struct{ kind, id, near string }

// elsewhere 不是執行測試的環境。環境以作業系統為準，宣告不採用，限制自己的環境時連同步都不能執行。
var elsewhere = map[bool]string{true: "windows", false: "wsl"}[environment.Current() == "wsl"]

var limitable = []limited{
	{"project", isolatedProject, "p-00000000000000ab"}, {"account", "codex/work", "codex/work-2"}, {"ai", "codex", "codex-lite"}, {"environment", elsewhere, elsewhere + "-2"},
}

// sourceForms 是來源提到一個對象的各種寫法。
var sourceForms = []func(kind, id string) string{
	func(kind, id string) string { return kind + ":" + id },
	func(kind, id string) string { return kind + ":" + id + "/docs/a.md" },
	func(kind, id string) string { return kind + ":" + id + "#第一節" },
	func(kind, id string) string { return kind + ":" + id + `\docs\a.md` },
	func(kind, id string) string { return " " + strings.ToUpper(kind) + " : " + strings.ToUpper(id) + " " },
	func(kind, id string) string { return kind + "：" + id + "/a.md" },
	func(kind, id string) string { return "user:" + kind + ":" + id + "/a.md" },
	func(kind, id string) string { return kind + ":" + id + ":第二層" },
	func(kind, id string) string { // 平台自己的對話與記憶庫中的專案檔案，沒有寫出對象的種類
		switch kind {
		case "ai":
			return id + ":s-01"
		case "project":
			return "file:projects/" + strings.ToUpper(id) + "/overview.md"
		}
		return kind + ":" + id
	},
}

// scopeForms 是範圍標籤的寫法。
var scopeForms = []func(kind, id string) string{
	func(kind, id string) string { return kind + ":" + id },
	func(kind, id string) string { return " " + strings.ToUpper(kind) + ": " + strings.ToUpper(id) },
}

func sourcedEntry(id, body string, scope, sources []string) string {
	meta, _ := json.Marshal(map[string]any{"id": id, "kind": "decision", "scope": scope, "sources": sources, "status": "active"})
	return "## 標題 " + body + "\n<!-- munin " + string(meta) + " -->\n" + body + "\n"
}

// citeForms 是來源引用另一筆條目的各種寫法，id 與 name 是它的識別與檔案。
var citeForms = []func(id, name string) string{
	func(id, name string) string { return "memory:" + id },
	func(id, name string) string { return "Memory：" + strings.ToUpper(id) + "#一" },
	func(id, name string) string { return "file:" + name },
	func(id, name string) string { return `file:.\` + strings.ReplaceAll(name, "/", `\`) },
	func(id, name string) string { return "file:" + strings.Replace(name, "/", "/./", 1) + "#第一節" },
	func(id, name string) string { return "file:topics/../" + strings.Replace(name, "/", "//", 1) },
	func(id, name string) string { return "file:" + strings.Replace(name, "/", "/other/../", 1) + "/" },
	func(id, name string) string { return "user:file:../agents-memory/" + strings.ToUpper(name) + "/." },
}

// unreadable 是檔名中的標記，這種檔案放好之後沒有讀取權限。
const unreadable = "-locked"

// sentEntry 是一筆只在自己檔案中的條目。
type sentEntry struct {
	id, name, body, text string
	isolated             bool  // 範圍或來源直接寫出被隔離的對象
	private, gone        bool  // 只在這台的 private/，或只在較早的提交
	cites                []int // 引用的條目
	hidden, blocked      bool  // 一路引用到被隔離的內容；或再加上本機限定的內容

	// 同一識別在另一個 ref 的版本，限制可能不同。
	aside, asideText string
	asideIsolated    bool
}

// lock 讓檔案無法讀取。
func lock(t *testing.T, d device, name string) {
	t.Helper()
	full := filepath.Join(d.library, filepath.FromSlash(name))
	if err := os.Chmod(full, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(full); err == nil {
		t.Skip("這個身分不受檔案權限限制")
	}
}

// loseLimits 隨機刪除限制紀錄中的幾筆，回傳剩下的紀錄仍看得出受限的識別與檔案：引用或提到其他內容的，以及被引用或提到的。
func loseLimits(t *testing.T, r *rand.Rand, d device) (proven map[string]bool) {
	t.Helper()
	name := filepath.Join(d.home, ".munin", "sync-limits.json")
	data, err := os.ReadFile(name)
	if os.IsNotExist(err) {
		return nil
	}
	var records, kept []map[string]any
	if err := errors.Join(err, json.Unmarshal(data, &records)); err != nil {
		t.Fatal(err)
	}
	proven = map[string]bool{}
	for _, one := range records {
		if r.Intn(4) == 0 {
			continue
		}
		kept = append(kept, one)
		if id, _ := one["id"].(string); one["place"] == nil && (one["cites"] != nil || one["mentions"] != nil) {
			proven[id] = true
		}
		for _, key := range []string{"cites", "mentions"} {
			names, _ := one[key].([]any)
			for _, name := range names {
				proven[name.(string)] = true
			}
		}
	}
	data, _ = json.Marshal(kept)
	write(t, name, string(data))
	return proven
}

// commitAside 把同一識別的其他版本放進不同種類與名稱的 ref，不改變目前的分支。回傳刪除它們的方法。
func commitAside(t *testing.T, r *rand.Rand, d device, list []sentEntry) (forget func()) {
	t.Helper()
	branch, before := strings.TrimSpace(d.git(t, "branch", "--show-current")), d.git(t, "for-each-ref", "--format=%(refname)")
	for i, e := range list {
		if e.aside == "" {
			continue
		}
		as := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid"}
		d.git(t, "checkout", "-q", "-b", "aside")
		put(t, d, map[string]string{e.aside: e.asideText})
		d.git(t, "add", e.aside)
		d.git(t, append(as, "commit", "-qm", "synthetic")...)
		name := fmt.Sprintf("%s-%s-%d", pick(r, "other", "工作/草稿", "HEAD-2"), e.id, i)
		pick(r,
			func() { d.git(t, "branch", name) },
			func() { d.git(t, "tag", name) },
			func() { d.git(t, append(as, "tag", "-a", "-m", "synthetic", name)...) },
			func() { d.git(t, "update-ref", "refs/"+name+"/x", "HEAD") },
			func() { d.git(t, "update-ref", "refs/synthetic/"+name, "HEAD^{tree}") },
			func() { d.git(t, "worktree", "add", "-q", "--detach", filepath.Join(t.TempDir(), name), "HEAD") },
		)()
		d.git(t, "checkout", "-q", branch)
		d.git(t, "branch", "-qD", "aside")
	}
	added := strings.Fields(d.git(t, "for-each-ref", "--format=%(refname)"))
	return func() {
		for i, line := range strings.Split(d.git(t, "worktree", "list", "--porcelain"), "\n") {
			if folder, ok := strings.CutPrefix(line, "worktree "); ok && i > 0 {
				d.git(t, "worktree", "remove", "--force", folder)
			}
		}
		for _, ref := range added {
			if !slices.Contains(strings.Fields(before), ref) {
				d.git(t, "update-ref", "-d", ref)
			}
		}
	}
}

// sentEntries 的 bare 表示沒有 private/，只在這台的內容都是不會同步或讀不到的檔案。
func sentEntries(r *rand.Rand, prefix string, limits map[limited]string, bare bool) []sentEntry {
	const count = 18
	list := make([]sentEntry, count)
	for i := range list {
		e := &list[i]
		e.id, e.body = fmt.Sprintf("m-%s%02d", prefix, i), fmt.Sprintf("SYNTHETIC-%s-%02d-END", prefix, i)
		e.private, e.gone = i == 4 || i == 5, i == 6 || i == 7
		e.name = fmt.Sprintf("%s/%s%02d.md", pick(r, "decisions", "topics"), prefix, i)
		if e.private && (bare || r.Intn(3) == 0) {
			e.name = strings.TrimSuffix(e.name, ".md") + pick(r, ".log", ".db", ".jsonl", unreadable+".txt", unreadable+".md", unreadable)
			e.text = e.body + "\n"
			continue
		} else if e.private {
			e.name = "private/" + e.name
			if r.Intn(2) == 0 { // 不是 Markdown，沒有識別，只能以檔案引用
				e.name = strings.TrimSuffix(e.name, ".md") + pick(r, ".txt", ".yaml", "")
				e.text = e.body + "\n"
				continue
			}
		}
		if i >= 8 && i < 12 && r.Intn(2) == 0 {
			e.aside = pick(r, e.name, "topics/"+e.id+"/aside.md")
			target := pick(r, limitable...)
			id := pick(r, target.id, target.id, target.near)
			e.asideIsolated = id == target.id && limits[target] == "isolated"
			e.asideText = sourcedEntry(e.id, "SYNTHETIC-ASIDE", []string{pick(r, scopeForms...)(target.kind, id)}, []string{"user:2026-01-05"})
		}
		switch {
		case i >= 13: // 至少四層
			e.cites = []int{i - 1}
		case i == 12:
			e.cites = []int{r.Intn(12)}
		case !e.gone && r.Intn(3) == 0: // 任意方向，包含引用自己與循環
			e.cites = []int{r.Intn(count), r.Intn(count)}[:1+r.Intn(2)]
		}
	}
	for i := range list {
		e := &list[i]
		if e.text != "" {
			continue
		}
		scope, sources := []string{pick(r, "global", "domain:synthetic")}, []string{"user:2026-01-05"}
		for range r.Intn(3) {
			if i >= 12 && r.Intn(4) > 0 { // 讓鏈的限制多半來自起點
				continue
			}
			target := pick(r, limitable...)
			id := pick(r, target.id, target.near, target.near)
			e.isolated = e.isolated || id == target.id && limits[target] == "isolated" // 判準獨立於實作：直接看用了哪個對象
			if r.Intn(3) == 0 {
				scope = slices.Insert(scope, r.Intn(len(scope)+1), pick(r, scopeForms...)(target.kind, id))
			} else {
				sources = slices.Insert(sources, r.Intn(len(sources)+1), pick(r, sourceForms...)(target.kind, id))
			}
		}
		for _, cited := range e.cites {
			to, forms := list[cited], citeForms
			if to.private && !strings.Contains(to.text, "munin") {
				forms = citeForms[2:]
			}
			sources = append(sources, pick(r, forms...)(to.id, cmp.Or(to.aside, to.name)))
		}
		if r.Intn(4) == 0 { // 從來不存在的來源沒有已知的限制
			sources = append(sources, pick(r, citeForms...)("m-never", "topics/never.md"))
		}
		e.text = sourcedEntry(e.id, e.body, scope, sources)
	}
	for i := range list {
		reached := map[int]bool{}
		var walk func(int)
		walk = func(at int) {
			if reached[at] {
				return
			}
			reached[at] = true
			list[i].hidden = list[i].hidden || list[at].isolated
			list[i].blocked = list[i].blocked || list[at].isolated || list[at].private
			for _, next := range list[at].cites {
				list[i].hidden = list[i].hidden || list[next].asideIsolated
				list[i].blocked = list[i].blocked || list[next].asideIsolated
				walk(next)
			}
		}
		walk(i)
	}
	return list
}

func TestPropertyRestrictedOriginsNeverSync(t *testing.T) {
	eachSeed(t, 25, func(t *testing.T, r *rand.Rand) {
		limits := map[limited]string{}
		bare := r.Intn(4) == 0
		for _, i := range r.Perm(len(limitable))[:r.Intn(4)] {
			if bare {
				break // 沒有任何授權設定與 private/
			}
			// 沒有任何設限時，本機限定的來源仍然有效
			limits[limitable[i]] = pick(r, "isolated", "isolated", "read-only")
		}
		limit := func() {
			for target, level := range limits {
				memoryAccess(t, exitOK, "--limit", target.kind+":"+target.id+"="+level)
			}
		}
		// 情境本身不屬於任何對象，只看內容。
		self := []string{"--project", "none", "--ai", "claude", "--account", "claude/self", "--environment", "linux"}
		place := func(d device, list []sentEntry, chosen func(e sentEntry) bool) {
			for _, e := range list {
				if !chosen(e) {
					continue
				}
				put(t, d, map[string]string{e.name: e.text})
				if strings.Contains(e.name, unreadable) {
					lock(t, d, e.name)
				}
			}
		}
		private := func(e sentEntry) bool { return e.private }
		gone := func(e sentEntry) bool { return e.gone }
		rest := func(e sentEntry) bool { return !e.private && !e.gone }
		// 先送出再刪除，之後只有較早的提交看得到。
		forget := func(d device, list []sentEntry) {
			place(d, list, gone)
			syncNow(t, exitOK, self...)
			for _, e := range list {
				if e.gone {
					remove(t, d, e.name)
				}
			}
			syncNow(t, exitOK, self...)
		}
		remote := bareRemote(t)
		onDay(t, "2026-01-05")
		free, held := newDevice(t, "agents-memory"), newDevice(t, "agents-memory")
		connectRemote(t, remote)
		mine, sent := sentEntries(r, "aa", limits, bare), sentEntries(r, "bb", limits, bare)
		forget(held, mine) // 這時還沒有設限
		limit()
		place(held, sent, private)
		forgetMine, forgetSent := commitAside(t, r, held, mine), commitAside(t, r, held, sent)
		reads := newDevice(t, "agents-memory")
		connectRemote(t, remote)
		limit()
		place(reads, sent, private)
		commitAside(t, r, reads, sent)

		// 送出：受限的設備不把內容放進 Git，也不推送。
		held.use(t)
		place(held, mine, func(e sentEntry) bool { return !e.gone })
		out := syncNow(t, exitOK, self...)
		history, local := published(t, remote), held.git(t, "log", "-p", "--all")
		for i, e := range mine {
			if !e.gone && (strings.Contains(history, e.body) == e.blocked || strings.Contains(local, e.body) == e.blocked) {
				t.Errorf("送出 %d：應擋下 %v，引用 %v\n%s", i, e.blocked, e.cites, e.text)
			}
			if e.hidden && strings.Contains(out, e.name) {
				t.Errorf("不應列出檔名 %s", e.name)
			}
		}

		// 接收：沒有設限的設備送出後，受限的設備以完整同步與讀取取得。
		free.use(t)
		connectRemote(t, remote)
		forget(free, sent)
		place(free, sent, rest)
		wantContains(t, syncNow(t, exitOK, self...), "遠端：已同步")
		for _, d := range []device{held, reads} {
			d.use(t)
			command := "memory-sync"
			if d == reads {
				command = "memory-read"
			}
			out := munin(t, exitOK, append([]string{command}, self...)...)
			for i, e := range sent {
				if _, exists := d.text(e.name); rest(e) && exists == e.blocked {
					t.Errorf("%s %d：應擋下 %v，引用 %v\n%s", command, i, e.blocked, e.cites, e.text)
				}
				if e.hidden && strings.Contains(out, e.name) {
					t.Errorf("%s：不應列出檔名 %s", command, e.name)
				}
			}
		}

		// 受限的起點全部刪除，引用它們的條目不變，之後的每一次同步仍然擋下。
		held.use(t)
		var left []sentEntry
		for _, e := range append(slices.Clone(mine), sent...) {
			switch _, exists := held.text(e.name); {
			case exists && (e.isolated || e.private):
				remove(t, held, e.name)
			case exists && e.blocked:
				left = append(left, e)
			}
		}
		forgetMine()
		forgetSent()
		unproven := map[string]bool{} // 剩下的紀錄看不出它引用了什麼
		for i, command := range [][]string{{"memory-sync", "--event", "end"}, {"memory-read"}, {"memory-sync"}, {"memory-sync"}} {
			if i > 0 {
				proven := loseLimits(t, r, held)
				for _, e := range left {
					unproven[e.id] = unproven[e.id] || !proven[e.id] && !proven[strings.ToLower(e.name)]
				}
			}
			out := munin(t, exitOK, append(command, self...)...)
			history, local := published(t, remote), held.git(t, "log", "-p", "--all")
			for _, e := range left {
				if unproven[e.id] {
					continue
				}
				if strings.Contains(local, e.body) || !strings.HasPrefix(e.id, "m-bb") && strings.Contains(history, e.body) {
					t.Errorf("來源刪除後 %v 放行，引用 %v\n%s", command, e.cites, e.text)
				}
				if e.hidden && strings.Contains(out, e.name) {
					t.Errorf("來源刪除後不應列出檔名 %s", e.name)
				}
			}
		}
		// 使用者把來源改成可以同步的依據後恢復。
		for _, e := range left {
			put(t, held, map[string]string{e.name: sourcedEntry(e.id, e.body, []string{"global"}, []string{"user:2026-01-05"})})
		}
		syncNow(t, exitOK, self...)
		syncNow(t, exitOK, self...)
		history = published(t, remote)
		var guards []map[string]any // 紀錄遺失後受保護的條目只留在這台設備，其餘的必須恢復
		if record, err := os.ReadFile(filepath.Join(held.home, ".munin", "sync-limits.json")); err == nil {
			if err := json.Unmarshal(record, &guards); err != nil {
				t.Fatal(err)
			}
		}
		for _, e := range left {
			kept := slices.ContainsFunc(guards, func(one map[string]any) bool {
				path, _ := one["path"].(string)
				return one["place"] == "guard" && (one["id"] == e.id || path != "" && strings.EqualFold(path, e.name))
			})
			if !kept && !strings.Contains(history, e.body) {
				t.Errorf("處理後仍未同步：%s", e.name)
			}
			if kept && !strings.HasPrefix(e.id, "m-bb") && strings.Contains(history, e.body) {
				t.Errorf("受保護的 %s 進入遠端", e.name)
			}
		}
	})
}

// Reviewer 的重現步驟，條目由公開命令建立。每日摘要與不含路徑的來源也一樣。
func TestContentFromIsolatedProjectIsNotSynced(t *testing.T) {
	for kind, source := range map[string]string{"decision": "project:" + isolatedProject + "/doc.md", "daily": "project:" + isolatedProject} {
		for _, receive := range []string{"memory-sync", "memory-read"} {
			t.Run(kind+"/"+receive, func(t *testing.T) {
				write := func() {
					t.Helper()
					title := "SYNTHETIC_SRC"
					if kind == "daily" {
						title = "2026-01-05"
					}
					remember(t, exitOK, "--project", "none", "--basis", "requested", "--kind", kind, "--scope", "global", "--title", title, "--source", source, "--body", "SYNTHETIC_SUMMARY")
				}
				a, b, remote := twoDevices(t, nil)
				a.use(t)
				memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
				// 隔離時不能再寫入引用它的內容，因此直接放入先前就已存在的一筆。
				put(t, a, map[string]string{map[string]string{"decision": "decisions/derived.md", "daily": "daily/2026-01-05.md"}[kind]: cites(item(0x0f01, "SYNTHETIC_SRC", kind, `"global"`, "active", "", "SYNTHETIC_SUMMARY"), source)})
				wantContains(t, syncNow(t, exitOK, "--project", "none"), "1 個檔案受授權限制")
				wantMissing(t, published(t, remote), "SYNTHETIC_SUMMARY", isolatedProject)

				newDevice(t, "agents-memory") // 沒有隔離這個專案的設備可以同步
				write()
				connectRemote(t, remote)
				wantContains(t, published(t, remote), "SYNTHETIC_SUMMARY")
				b.use(t)
				memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
				munin(t, exitOK, receive, "--project", "none")
				for name, text := range b.work(t) {
					if strings.Contains(text, "SYNTHETIC_SUMMARY") {
						t.Errorf("寫入了 %s", name)
					}
				}
			})
		}
	}
}

// 使用者自己提交了以受限條目為來源的內容，而那個條目只在這台的工作檔時，也不推送。讀不懂的註解以大寫寫出專案時不列檔名。
func TestCommittedDerivativesAreNotPushed(t *testing.T) {
	a, _, remote := twoDevices(t, nil)
	a.use(t)
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	put(t, a, map[string]string{
		"decisions/origin.md":  scopedEntry("m-0f01", "SYNTHETIC_ORIGIN"),
		"decisions/derived.md": sourcedEntry("m-0f02", "SYNTHETIC_DERIVED", []string{"global"}, []string{"memory:m-0f01"}),
		"topics/broken.md":     "# 標題\n<!-- munin {\"scope\":[\"PROJECT:" + strings.ToUpper(isolatedProject) + "\"] -->\nSYNTHETIC\n",
	})
	a.git(t, "add", "decisions/derived.md")
	a.git(t, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic")
	// 工作檔的 broken.md 註解寫壞，整個同步先停止，而且不說出它在哪裡；移走之後，已提交的衍生內容照原本的判定不推送。
	out := syncNow(t, exitFailed, "--project", "none")
	wantContains(t, out, stoppedUnsure, hiddenPlaces(1))
	wantMissing(t, out, "derived.md", "broken.md", "行起的段落")
	remove(t, a, "topics/broken.md")
	out = syncNow(t, exitNeedsConfirm, "--project", "none")
	wantContains(t, out, "授權受限的內容")
	wantMissing(t, out, "derived.md", "broken.md")
	wantMissing(t, published(t, remote), "SYNTHETIC_DERIVED")
}

func pipe(t *testing.T, d device, name string) {
	t.Helper()
	hosttrap.SkipOnWindows(t, "資料夾中不能有具名管道，mkfifo 只建立模擬的檔案")
	full := filepath.Join(d.library, filepath.FromSlash(name))
	if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), exec.Command("mkfifo", full).Run()); err != nil {
		t.Skip("無法建立具名管道：", err)
	}
}

func linkTo(t *testing.T, d device, target, name string) {
	t.Helper()
	full := filepath.Join(d.library, filepath.FromSlash(name))
	if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.Symlink(target, full)); err != nil {
		t.Skip("無法建立符號連結：", err)
	}
}

// beside 建立第二個工作樹，把 topics/origin.md 移到 topics/other.md 並改成隔離的範圍，只留在 where 指出的位置。then 不是空的時，再提交一次刪除。
func beside(t *testing.T, d device, where string, then ...string) {
	t.Helper()
	folder := filepath.Join(t.TempDir(), "beside")
	d.git(t, "worktree", "add", "-q", "--detach", folder)
	if err := os.Remove(filepath.Join(folder, "topics", "origin.md")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(folder, "topics", "other.md"), scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"))
	gitIn(t, folder, "add", "-A", "topics")
	if where == "index" {
		return
	}
	gitIn(t, folder, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic")
	if where == "HEAD" {
		gitIn(t, folder, "rm", "-q", "--cached", "topics/other.md")
		return
	}
	if len(then) > 0 {
		gitIn(t, folder, "rm", "-q", "topics/other.md")
		gitIn(t, folder, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic")
	}
	id := strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD"))
	gitIn(t, folder, "reset", "-q", "--hard", strings.TrimSpace(d.git(t, "rev-parse", "HEAD")))
	if strings.HasPrefix(where, "refs/") {
		gitIn(t, folder, "update-ref", where, id)
	} else {
		write(t, filepath.Join(strings.TrimSpace(gitIn(t, folder, "rev-parse", "--absolute-git-dir")), filepath.FromSlash(where)), id+"\n")
	}
}

// 其他工作樹中每一處現在的內容都算，不只是分支。
func TestEveryCurrentVersionCounts(t *testing.T) {
	stashedVersions(t)
	for _, where := range []string{"HEAD", "index", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD", "BISECT_HEAD", "AUTO_MERGE", "MERGE_AUTOSTASH", "rebase-merge/autostash", "rebase-apply/autostash", "refs/bisect/bad", "refs/worktree/x", "refs/rewritten/x"} {
		t.Run(where, func(t *testing.T) {
			d := newDevice(t, "agents-memory")
			put(t, d, map[string]string{"topics/origin.md": sourcedEntry("m-0c00", "SYNTHETIC_ORIGIN", []string{"global"}, []string{"user:2026-01-05"})})
			syncNow(t, exitOK)
			beside(t, d, where)
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			put(t, d, map[string]string{
				"decisions/derived.md": sourcedEntry("m-0c01", "SYNTHETIC_DERIVED", []string{"global"}, []string{"memory:m-0c00"}),
				"decisions/further.md": sourcedEntry("m-0c02", "SYNTHETIC_FURTHER", []string{"global"}, []string{"file:topics/other.md"}),
			})
			wantContains(t, syncNow(t, exitOK, "--project", "none"), "2 個檔案受授權限制")
			wantMissing(t, d.git(t, "log", "-p", "--all", "--", "decisions"), "SYNTHETIC")
		})
	}
}

// stashedVersions：stash 形式的提交有三處內容：工作檔、索引與未追蹤的檔案。每一種都由實際的 Git 操作建立，受限的版本只在其中一處。
func stashedVersions(t *testing.T) {
	const public, blocked = "topics/origin.md", "topics/other.md"
	author := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid"}
	for form, stop := range map[string][]string{
		"stash 最近一筆": nil, "stash 較早一筆": nil, "其他工作樹的 stash": nil,
		"merge":          {"merge", "--autostash", "theirs"},
		"rebase --merge": {"rebase", "--merge", "--autostash", "theirs"},
		"rebase --apply": {"rebase", "--apply", "--autostash", "theirs"},
	} {
		for _, part := range []string{"工作檔", "索引", "未追蹤的檔案"} {
			t.Run(form+"/"+part, func(t *testing.T) {
				d := newDevice(t, "agents-memory")
				put(t, d, map[string]string{"notes.txt": "one\n", public: sourcedEntry("m-0c00", "SYNTHETIC_ORIGIN", []string{"global"}, []string{"user:2026-01-05"})})
				syncNow(t, exitOK)
				folder := filepath.Join(t.TempDir(), "beside")
				d.git(t, "worktree", "add", "-q", "--detach", folder)
				if form == "stash 最近一筆" || form == "stash 較早一筆" {
					folder = d.library
				}
				git := func(args ...string) string { return gitIn(t, folder, append(slices.Clone(author), args...)...) }
				if stop != nil { // 雙方各改同一個無關的檔案，操作必定停在衝突中
					write(t, filepath.Join(folder, "notes.txt"), "theirs\n")
					git("add", "-f", "notes.txt")
					git("commit", "-qm", "theirs")
					git("branch", "theirs")
					git("reset", "-q", "--hard", "HEAD~1")
					write(t, filepath.Join(folder, "notes.txt"), "ours\n")
					git("add", "-f", "notes.txt")
					git("commit", "-qm", "ours")
				}
				secret, before := filepath.Join(folder, blocked), readFile(t, filepath.Join(folder, public))
				limited := scopedEntry("m-0c00", "SYNTHETIC_ORIGIN")
				switch part {
				case "工作檔": // 索引中仍是公開的版本
					write(t, secret, before)
					git("add", "-f", blocked)
					write(t, secret, limited)
				case "索引": // 工作檔再改回公開的版本
					write(t, secret, limited)
					git("add", "-f", blocked)
					write(t, secret, before)
				case "未追蹤的檔案":
					write(t, secret, limited)
				}
				if stop == nil || part == "未追蹤的檔案" { // Git 的 autostash 不收未追蹤的檔案，因此以一般 stash 的提交代替，見下方
					git("stash", "push", "-q", "-u")
				}
				if form == "stash 較早一筆" {
					write(t, filepath.Join(folder, "later.txt"), "later\n")
					git("stash", "push", "-q", "-u")
				}
				if stop != nil {
					id := ""
					if part == "未追蹤的檔案" {
						id = strings.TrimSpace(git("rev-parse", "stash@{0}"))
						git("stash", "drop", "-q")
						write(t, filepath.Join(folder, public), before+"\n改寫\n") // 讓操作有內容可以暫存
					}
					cmd := exec.Command("git", append(append([]string{"-C", folder}, author...), stop...)...)
					if out, err := cmd.CombinedOutput(); err == nil {
						t.Fatalf("操作沒有停在衝突中：\n%s", out)
					}
					dir := strings.TrimSpace(git("rev-parse", "--absolute-git-dir"))
					file := filepath.Join(dir, map[string]string{"merge": "MERGE_AUTOSTASH", "rebase --merge": "rebase-merge/autostash", "rebase --apply": "rebase-apply/autostash"}[form])
					if readFile(t, file) == "" {
						t.Fatal("沒有暫存的修改")
					}
					if id != "" {
						write(t, file, id+"\n")
					}
				}
				if _, err := os.Stat(secret); err == nil {
					t.Fatal("受限的版本仍在工作檔")
				}
				memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
				put(t, d, map[string]string{
					"decisions/derived.md": sourcedEntry("m-0c01", "SYNTHETIC_DERIVED", []string{"global"}, []string{"memory:m-0c00"}),
					"decisions/further.md": sourcedEntry("m-0c02", "SYNTHETIC_FURTHER", []string{"global"}, []string{"file:" + blocked}),
				})
				wantContains(t, syncNow(t, exitOK, "--project", "none"), "2 個檔案受授權限制")
				wantMissing(t, d.git(t, "log", "-p", "--branches", "--", "decisions"), "SYNTHETIC")
			})
		}
	}
}

// 限制沿著來源傳到底的固定情境。每個情境都有兩層：derived 引用起點，further 引用 derived 的檔案。
func TestLimitsFollowEverySource(t *testing.T) {
	derived := func(source string) map[string]string {
		return map[string]string{
			"decisions/derived.md": sourcedEntry("m-0c01", "SYNTHETIC_DERIVED", []string{"global"}, []string{source}),
			"decisions/further.md": sourcedEntry("m-0c02", "SYNTHETIC_FURTHER", []string{"global"}, []string{"file:decisions/derived.md"}),
		}
	}
	isolate := func(t *testing.T) { memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated") }
	open := func(id string) string {
		return sourcedEntry(id, "SYNTHETIC_ORIGIN", []string{"global"}, []string{"user:2026-01-05"})
	}
	const origin = "topics/origin.md"
	for name, c := range map[string]struct {
		source string
		before map[string]string // 設限以前兩台都有
		place  func(t *testing.T, d device)
	}{
		"本機限定且隔離": {"memory:m-0c00", nil, func(t *testing.T, d device) {
			isolate(t)
			put(t, d, map[string]string{"private/" + origin: scopedEntry("m-0c00", "SYNTHETIC_ORIGIN")})
		}},
		"只是本機限定": {"file:private/" + origin, nil, func(t *testing.T, d device) {
			put(t, d, map[string]string{"private/" + origin: open("m-0c00")})
		}},
		"改為本機限定": {"file:" + origin, map[string]string{origin: open("m-0c00")}, func(t *testing.T, d device) {
			remove(t, d, origin)
			put(t, d, map[string]string{"private/other.md": open("m-0c00")})
		}},
		"經過連結": {"file:alias/origin.md", nil, func(t *testing.T, d device) {
			isolate(t)
			put(t, d, map[string]string{origin: scopedEntry("m-0c00", "SYNTHETIC_ORIGIN")})
			if err := os.Symlink("topics", filepath.Join(d.library, "alias")); err != nil {
				t.Skip("無法建立符號連結：", err)
			}
		}},
		"與本機限定的檔案相同": {"file:topics/copy.md", nil, func(t *testing.T, d device) {
			put(t, d, map[string]string{"private/note.txt": "# 標題\nSYNTHETIC_NOTE\n", "topics/else.md": "# 一般\n"})
			if err := os.Link(filepath.Join(d.library, "private", "note.txt"), filepath.Join(d.library, "topics", "copy.md")); err != nil {
				t.Skip("無法建立硬連結：", err)
			}
		}},
		"搬到其他檔案": {"file:" + origin, map[string]string{origin: scopedEntry("m-0c00", "SYNTHETIC_ORIGIN")}, func(t *testing.T, d device) {
			remove(t, d, origin)
			put(t, d, map[string]string{"topics/moved.md": scopedEntry("m-0c00", "SYNTHETIC_ORIGIN")})
			syncNow(t, exitOK)
			isolate(t)
		}},
		"不是 Markdown": {"file:private/./note.txt", nil, func(t *testing.T, d device) {
			put(t, d, map[string]string{"private/note.txt": "SYNTHETIC_NOTE\n"})
		}},
		"不是 Markdown，經過上一層": {"file:private/other/../note.txt", nil, func(t *testing.T, d device) {
			put(t, d, map[string]string{"private/note.txt": "SYNTHETIC_NOTE\n"})
		}},
		"其他分支的版本": {"file:topics/other.md", map[string]string{origin: open("m-0c00")}, func(t *testing.T, d device) {
			branch := strings.TrimSpace(d.git(t, "branch", "--show-current"))
			d.git(t, "checkout", "-q", "-b", "other")
			remove(t, d, origin)
			put(t, d, map[string]string{"topics/other.md": scopedEntry("m-0c00", "SYNTHETIC_ORIGIN")})
			d.git(t, "add", origin, "topics/other.md")
			d.git(t, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic")
			d.git(t, "checkout", "-q", branch)
			isolate(t)
		}},
		"其他分支上本機限定檔案的複本": {"file:topics/copy.txt", nil, func(t *testing.T, d device) {
			branch := strings.TrimSpace(d.git(t, "branch", "--show-current"))
			d.git(t, "checkout", "-q", "-b", "other")
			put(t, d, map[string]string{"topics/copy.txt": "SYNTHETIC_NOTE\n"})
			d.git(t, "add", "topics/copy.txt")
			d.git(t, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic")
			d.git(t, "checkout", "-q", branch)
			put(t, d, map[string]string{"private/note.txt": "SYNTHETIC_NOTE\n"})
		}},
		"直接指向內容的 ref": {"memory:m-0c00", map[string]string{origin: open("m-0c00")}, func(t *testing.T, d device) {
			other := filepath.Join(t.TempDir(), "other.md")
			write(t, other, scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"))
			d.git(t, "update-ref", "refs/synthetic/other", strings.TrimSpace(d.git(t, "hash-object", "-w", other)))
			isolate(t)
		}},
		"不會同步的檔案": {"file:topics/./run.log", nil, func(t *testing.T, d device) {
			put(t, d, map[string]string{"topics/run.log": "SYNTHETIC_LOG\n"})
		}},
		"讀不到的檔案": {"file:topics/locked.txt", nil, func(t *testing.T, d device) {
			put(t, d, map[string]string{"topics/locked.txt": "SYNTHETIC_LOCKED\n"})
			lock(t, d, "topics/locked.txt")
		}},
		"讀不到的目錄": {"file:topics/locked/a.txt", nil, func(t *testing.T, d device) {
			put(t, d, map[string]string{"topics/locked/a.txt": "SYNTHETIC_LOCKED\n"})
			folder := filepath.Join(d.library, "topics", "locked")
			if err := os.Chmod(folder, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(folder, 0o700) })
			if _, err := os.ReadDir(folder); err == nil {
				t.Skip("這個身分不受檔案權限限制")
			}
		}},
		"具名管道": {"file:topics/events.pipe", nil, func(t *testing.T, d device) { pipe(t, d, "topics/events.pipe") }},
		"連到具名管道": {"file:topics/alias", nil, func(t *testing.T, d device) {
			pipe(t, d, "topics/events.pipe")
			linkTo(t, d, "events.pipe", "topics/alias")
		}},
		"連到記憶庫以外": {"file:alias/a.txt", nil, func(t *testing.T, d device) { linkTo(t, d, t.TempDir(), "alias") }},
		"失效的連結":   {"file:topics/alias", nil, func(t *testing.T, d device) { linkTo(t, d, "missing", "topics/alias") }},
		"只在 Git 的日誌": {"file:topics/run.log", nil, func(t *testing.T, d device) {
			put(t, d, map[string]string{"topics/run.log": "SYNTHETIC_LOG\n"})
			d.git(t, "add", "topics/run.log")
			d.git(t, "stash", "-q")
		}},
		"其他工作樹的 HEAD，引用識別": {"memory:m-0c00", map[string]string{origin: open("m-0c00")}, func(t *testing.T, d device) {
			beside(t, d, "HEAD")
			isolate(t)
		}},
		"其他工作樹的 HEAD，引用檔案": {"file:topics/other.md", map[string]string{origin: open("m-0c00")}, func(t *testing.T, d device) {
			beside(t, d, "HEAD")
			isolate(t)
		}},
		"其他工作樹的索引": {"memory:m-0c00", map[string]string{origin: open("m-0c00")}, func(t *testing.T, d device) {
			beside(t, d, "index")
			isolate(t)
		}},
		"其他工作樹進行中的合併": {"memory:m-0c00", map[string]string{origin: open("m-0c00")}, func(t *testing.T, d device) {
			beside(t, d, "MERGE_HEAD")
			isolate(t)
		}},
		"其他工作樹進行中的合併，較早的提交": {"memory:m-0c00", map[string]string{origin: open("m-0c08")}, func(t *testing.T, d device) {
			beside(t, d, "MERGE_HEAD", "rm")
			isolate(t)
		}},
		"只在索引的日誌": {"file:topics/run.log", nil, func(t *testing.T, d device) {
			put(t, d, map[string]string{"topics/run.log": "SYNTHETIC_LOG\n"})
			d.git(t, "add", "topics/run.log")
			remove(t, d, "topics/run.log")
		}},
		"只在其他分支歷史的日誌": {"file:topics/run.log", nil, func(t *testing.T, d device) {
			branch := strings.TrimSpace(d.git(t, "branch", "--show-current"))
			as := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic"}
			d.git(t, "checkout", "-q", "-b", "other")
			put(t, d, map[string]string{"topics/run.log": "SYNTHETIC_LOG\n"})
			d.git(t, "add", "topics/run.log")
			d.git(t, as...)
			d.git(t, "rm", "-q", "topics/run.log")
			d.git(t, as...)
			d.git(t, "checkout", "-q", branch)
		}},
		"其他工作樹 rebase 暫存的修改": {"memory:m-0c00", map[string]string{origin: open("m-0c00")}, func(t *testing.T, d device) {
			beside(t, d, "rebase-merge/autostash")
			isolate(t)
		}},
		"其他工作樹的 bisect": {"memory:m-0c00", map[string]string{origin: open("m-0c00")}, func(t *testing.T, d device) {
			beside(t, d, "refs/bisect/bad")
			isolate(t)
		}},
		"較早的 stash": {"memory:m-0c00", map[string]string{origin: open("m-0c00")}, func(t *testing.T, d device) {
			for _, text := range []string{scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"), open("m-0c00") + "\nSYNTHETIC_LATER\n"} {
				put(t, d, map[string]string{origin: text})
				d.git(t, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "stash", "-q")
			}
			isolate(t)
		}},
		"stash 中未追蹤的檔案": {"memory:m-0c00", map[string]string{origin: open("m-0c00")}, func(t *testing.T, d device) {
			put(t, d, map[string]string{"topics/other.md": scopedEntry("m-0c00", "SYNTHETIC_ORIGIN")})
			d.git(t, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "stash", "-q", "-u")
			isolate(t)
		}},
		"其他類型的檔案提到隔離專案": {"file:topics/note.txt", nil, func(t *testing.T, d device) {
			put(t, d, map[string]string{"topics/note.txt": "依據 " + isolatedProject + "\n"})
			isolate(t)
		}},
		"經過連結，不是 Markdown": {"file:alias/note.txt", nil, func(t *testing.T, d device) {
			put(t, d, map[string]string{"topics/note.txt": "依據 " + isolatedProject + "\n"})
			isolate(t)
			if err := os.Symlink("topics", filepath.Join(d.library, "alias")); err != nil {
				t.Skip("無法建立符號連結：", err)
			}
		}},
		"只在較早的提交": {"memory:m-0c00", map[string]string{origin: scopedEntry("m-0c00", "SYNTHETIC_ORIGIN")}, func(t *testing.T, d device) {
			remove(t, d, origin)
			syncNow(t, exitOK)
			isolate(t)
		}},
	} {
		for _, path := range []string{"送出", "已提交", "memory-sync", "memory-read"} {
			t.Run(name+"/"+path, func(t *testing.T) {
				a, b, remote := twoDevices(t, func(a device) { put(t, a, c.before) })
				b.use(t)
				c.place(t, b)
				if path == "送出" || path == "已提交" {
					put(t, b, derived(c.source))
					want := exitOK
					if path == "已提交" {
						b.git(t, "add", "decisions/further.md")
						b.git(t, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic")
						want = exitNeedsConfirm
					}
					syncNow(t, want, "--project", "none")
					wantMissing(t, published(t, remote), "SYNTHETIC_DERIVED", "SYNTHETIC_FURTHER")
					return
				}
				a.use(t)
				put(t, a, derived(c.source))
				syncNow(t, exitOK)
				wantContains(t, published(t, remote), "SYNTHETIC_FURTHER")
				b.use(t)
				munin(t, exitOK, path, "--project", "none")
				for name := range derived(c.source) { // 只讀這兩個檔案，記憶庫中可能有具名管道與讀不到的檔案
					if text, exists := b.text(name); exists {
						t.Errorf("寫入了 %s：%s", name, text)
					}
				}
				wantMissing(t, munin(t, exitOK, "memory-search", "--project", "none", "SYNTHETIC_FURTHER"), "m-0c02")
			})
		}
	}
}

// 曾經確定受限的來源消失後，引用它的內容不變就仍不同步，直到使用者處理。每個情境都有兩層，來源只在這台。
func TestKnownLimitsOutliveTheirSources(t *testing.T) {
	const origin = "topics/origin.md"
	global := []string{"global"}
	open := sourcedEntry("m-0c00", "SYNTHETIC_ORIGIN", global, []string{"user:2026-01-05"})
	isolated := scopedEntry("m-0c00", "SYNTHETIC_ORIGIN")
	drop := func(name string) func(t *testing.T, d device) {
		return func(t *testing.T, d device) { remove(t, d, name) }
	}
	for name, c := range map[string]struct {
		source string
		before map[string]string // 設限以前已送出
		place  map[string]string
		aside  string // 另一個分支的 origin
		vanish func(t *testing.T, d device)
		hidden bool
	}{
		"本機限定的條目":   {"memory:m-0c00", nil, map[string]string{"private/" + origin: open}, "", drop("private/" + origin), false},
		"本機限定的檔案":   {"file:private/./note.txt", nil, map[string]string{"private/note.txt": "SYNTHETIC_ORIGIN\n"}, "", drop("private/note.txt"), false},
		"正文提到的檔案":   {"user:private/other/../note.txt", nil, map[string]string{"private/note.txt": "SYNTHETIC_ORIGIN\n"}, "", drop("private/note.txt"), false},
		"本機限定的專案概覽": {"Project： " + isolatedProject, nil, map[string]string{"private/projects/overview.md": strings.Replace(scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"), `"decision"`, `"overview"`, 1)}, "", drop("private/projects/overview.md"), false},
		"不會同步的檔案":   {"file:topics/run.log", nil, map[string]string{"topics/run.log": "SYNTHETIC_ORIGIN\n", "private/a.md": "# 其他\n"}, "", drop("topics/run.log"), false},
		"隔離的條目":     {"memory:m-0c00", nil, map[string]string{origin: isolated}, "", drop(origin), true},
		"隔離的檔案":     {"file:" + origin, nil, map[string]string{origin: isolated}, "", drop(origin), true},
		"檔案還在":      {"file:" + origin, nil, map[string]string{origin: isolated}, "", func(t *testing.T, d device) { put(t, d, map[string]string{origin: "# 其他\n"}) }, true},
		"已送出的舊版本":   {"memory:m-0c00", map[string]string{origin: open}, map[string]string{origin: isolated}, "", drop(origin), true},
		"其他分支":      {"memory:m-0c00", map[string]string{origin: open}, nil, isolated, func(t *testing.T, d device) { d.git(t, "branch", "-qD", "other") }, true},
		"其他分支的同一檔案": {"file:" + origin, map[string]string{origin: open}, nil, isolated, func(t *testing.T, d device) { d.git(t, "branch", "-qD", "other") }, true},
		"中間一層也刪除": {"file:topics/middle.md", nil, map[string]string{origin: isolated, "topics/middle.md": sourcedEntry("m-0c09", "SYNTHETIC_MIDDLE", global, []string{"memory:m-0c00"})}, "", func(t *testing.T, d device) {
			remove(t, d, origin)
			syncNow(t, exitOK, "--project", "none")
			remove(t, d, "topics/middle.md")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			remote := bareRemote(t)
			onDay(t, "2026-01-05")
			d := newDevice(t, "agents-memory")
			put(t, d, c.before)
			put(t, d, map[string]string{"topics/base.md": "# 一般\n"})
			connectRemote(t, remote)
			as := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qam", "synthetic"}
			if c.aside != "" {
				branch := strings.TrimSpace(d.git(t, "branch", "--show-current"))
				d.git(t, "checkout", "-q", "-b", "other")
				put(t, d, map[string]string{origin: c.aside})
				d.git(t, as...)
				d.git(t, "checkout", "-q", branch)
			}
			if c.hidden {
				memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			}
			put(t, d, c.place)
			put(t, d, map[string]string{
				"decisions/derived.md": sourcedEntry("m-0c01", "SYNTHETIC_DERIVED", global, []string{c.source}),
				"decisions/further.md": sourcedEntry("m-0c02", "SYNTHETIC_FURTHER", global, []string{"file:decisions/derived.md"}),
			})
			blocked := func(command ...string) string {
				t.Helper()
				out := munin(t, exitOK, append(command, "--project", "none")...)
				wantMissing(t, published(t, remote)+d.git(t, "log", "-p", "--all", "--", "decisions"), "SYNTHETIC_DERIVED", "SYNTHETIC_FURTHER", "sync-limits")
				return out
			}
			wantMissing(t, blocked("memory-sync", "--event", "end"), "先前確認過受到限制") // 來源還在
			c.vanish(t, d)
			blocked("memory-sync", "--event", "end")
			blocked("memory-read")
			for range 2 {
				out := blocked("memory-sync")
				wantContains(t, out, "先前確認過受到限制", "下一步：", "sync-limits.json")
				if c.hidden {
					wantMissing(t, out, "derived.md", "further.md", "m-0c00", isolatedProject)
				} else {
					wantContains(t, out, "decisions/derived.md，", "decisions/further.md，")
				}
			}
			record := readFile(t, filepath.Join(d.home, ".munin", "sync-limits.json"))
			wantMissing(t, record, "SYNTHETIC")
			wantContains(t, record, `"gone": true`)

			put(t, d, map[string]string{"decisions/derived.md": sourcedEntry("m-0c01", "SYNTHETIC_DERIVED", global, []string{"user:2026-01-05"})})
			wantMissing(t, syncNow(t, exitOK, "--project", "none"), "先前確認過受到限制")
			wantContains(t, published(t, remote), "SYNTHETIC_DERIVED", "SYNTHETIC_FURTHER")
		})
	}
}

// 來源本身改為可以同步，或解除隔離，都是使用者的處理，引用它的條目不用修改。
func TestKnownLimitsEndWhenTheSourceIsAllowed(t *testing.T) {
	const origin = "topics/origin.md"
	for name, allow := range map[string]func(t *testing.T, d device){
		"改範圍": func(t *testing.T, d device) {
			put(t, d, map[string]string{origin: sourcedEntry("m-0c00", "SYNTHETIC_ORIGIN", []string{"global"}, []string{"user:2026-01-05"})})
		},
		"移到其他檔案並改範圍": func(t *testing.T, d device) {
			remove(t, d, origin)
			put(t, d, map[string]string{"topics/moved.md": sourcedEntry("m-0c00", "SYNTHETIC_ORIGIN", []string{"global"}, []string{"user:2026-01-05"})})
		},
		"刪除後解除隔離": func(t *testing.T, d device) {
			remove(t, d, origin)
			syncNow(t, exitOK, "--project", "none")
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=read-only", "--confirm")
		},
	} {
		for _, sent := range []bool{false, true} {
			if sent && name != "刪除後解除隔離" {
				continue // 這台不能取代已送出的隔離條目
			}
			t.Run(fmt.Sprint(name, "/起點已送出 ", sent), func(t *testing.T) {
				remote := bareRemote(t)
				onDay(t, "2026-01-05")
				d := newDevice(t, "agents-memory")
				put(t, d, map[string]string{"topics/base.md": "# 一般\n"})
				if sent {
					put(t, d, map[string]string{origin: scopedEntry("m-0c00", "SYNTHETIC_ORIGIN")})
				}
				connectRemote(t, remote)
				memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
				put(t, d, map[string]string{
					origin:                 scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"),
					"decisions/derived.md": sourcedEntry("m-0c01", "SYNTHETIC_DERIVED", []string{"global"}, []string{"file:" + origin}),
				})
				syncNow(t, exitOK, "--project", "none")
				wantMissing(t, published(t, remote), "SYNTHETIC_DERIVED")
				allow(t, d)
				syncNow(t, exitOK, "--project", "none")
				wantContains(t, published(t, remote), "SYNTHETIC_DERIVED")
			})
		}
	}
}

// 限制的紀錄少了幾筆，但剩下的仍看得出引用關係時，也不能當成沒有限制。
func TestPartlyLostLimitsStillHold(t *testing.T) {
	const origin = "topics/origin.md"
	for name, c := range map[string]struct {
		source, place, text string
		lose                func(one map[string]any) bool
		mention             string
	}{
		"隔離的起點":          {"memory:m-0c00", origin, scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"), func(one map[string]any) bool { return one["path"] == origin }, ""},
		"本機限定的起點":        {"memory:m-0c00", "private/origin.md", sourcedEntry("m-0c00", "SYNTHETIC_ORIGIN", []string{"global"}, []string{"user:2026-01-05"}), func(one map[string]any) bool { return one["path"] == "private/origin.md" }, ""},
		"本機限定的概覽":        {"project:" + isolatedProject, "private/overview.md", strings.Replace(scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"), `"decision"`, `"overview"`, 1), func(one map[string]any) bool { return one["path"] == "private/overview.md" }, ""},
		"本機限定的起點，只在正文提到": {"user:2026-01-05", "private/origin.md", sourcedEntry("m-0c00", "SYNTHETIC_ORIGIN", []string{"global"}, []string{"user:2026-01-05"}), func(one map[string]any) bool { return one["path"] == "private/origin.md" }, "依據 m-0c00"},
		"只剩檔案的紀錄":        {"memory:m-0c00", origin, scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"), func(one map[string]any) bool { return one["path"] == origin || one["id"] == "m-0c01" }, ""},
		"只剩第二層的紀錄":       {"memory:m-0c00", origin, scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"), func(one map[string]any) bool { return one["path"] != "decisions/further.md" }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			remote := bareRemote(t)
			onDay(t, "2026-01-05")
			d := newDevice(t, "agents-memory")
			put(t, d, map[string]string{"topics/base.md": "# 一般\n"})
			connectRemote(t, remote)
			if c.place == origin {
				memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			}
			put(t, d, map[string]string{
				c.place:                c.text,
				"decisions/derived.md": sourcedEntry("m-0c01", "SYNTHETIC_DERIVED"+c.mention, []string{"global"}, []string{"user:2026-01-04", c.source}),
				"decisions/further.md": sourcedEntry("m-0c02", "SYNTHETIC_FURTHER", []string{"global"}, []string{"file:decisions/derived.md"}),
			})
			syncNow(t, exitOK, "--project", "none")
			remove(t, d, c.place)
			var records []map[string]any
			file := filepath.Join(d.home, ".munin", "sync-limits.json")
			if err := json.Unmarshal([]byte(readFile(t, file)), &records); err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(slices.DeleteFunc(records, c.lose))
			write(t, file, string(data))
			for range 3 {
				out := syncNow(t, exitOK, "--project", "none")
				wantContains(t, out, "缺少部分來源的紀錄")
				if strings.Contains(readFile(t, file), `"gone": true`) { // 紀錄中有已經找不到的來源才提到它
					wantContains(t, out, "先前確認過受到限制")
				}
				if c.place == origin { // 原本的限制不明，不能說出位置
					wantMissing(t, out, "further.md", "m-0c0", isolatedProject)
				}
				wantMissing(t, published(t, remote), "SYNTHETIC_FURTHER", "SYNTHETIC_DERIVED")
			}
			// 改文字、換檔案、多加來源，或只移除無關的來源，都不是處理。
			remove(t, d, "decisions/derived.md")
			for _, sources := range [][]string{{"user:2026-01-04", "user:2026-01-06", c.source}, {"user:2026-01-06", c.source}} {
				put(t, d, map[string]string{"decisions/moved.md": sourcedEntry("m-0c01", "SYNTHETIC_DERIVED 改寫"+c.mention, []string{"global"}, sources)})
				syncNow(t, exitOK, "--project", "none")
				wantMissing(t, published(t, remote), "SYNTHETIC_FURTHER", "SYNTHETIC_DERIVED")
			}
			remove(t, d, "decisions/moved.md")
			put(t, d, map[string]string{
				"decisions/derived.md": sourcedEntry("m-0c01", "SYNTHETIC_DERIVED", []string{"global"}, []string{"user:2026-01-07"}),
				"decisions/further.md": sourcedEntry("m-0c02", "SYNTHETIC_FURTHER", []string{"global"}, []string{"memory:m-0c01"}),
			})
			if out := syncNow(t, exitOK, "--project", "none"); strings.Contains(out, "標為 guard") { // 被指出的條目本身只留在這台設備，引用它的改掉來源後恢復
				wantMissing(t, published(t, remote), "SYNTHETIC_FURTHER", "SYNTHETIC_DERIVED")
				put(t, d, map[string]string{"decisions/further.md": sourcedEntry("m-0c02", "SYNTHETIC_FURTHER", []string{"global"}, []string{"user:2026-01-07"})})
				for range 2 {
					wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard")
				}
				wantContains(t, published(t, remote), "SYNTHETIC_FURTHER")
				wantMissing(t, published(t, remote), "SYNTHETIC_DERIVED")
				return
			}
			wantMissing(t, syncNow(t, exitOK, "--project", "none"), "先前確認過受到限制")
			wantContains(t, published(t, remote), "SYNTHETIC_DERIVED", "SYNTHETIC_FURTHER")
		})
	}
}

// 紀錄遺失後看起來只剩本機限定，或剩下的紀錄只引用自己時，原因仍然不明：都要擋下，也不能說出檔名。
func TestLostReasonsStayHidden(t *testing.T) {
	entry := func(id, body string, sources ...string) string {
		return sourcedEntry(id, body, []string{"global"}, sources)
	}
	for name, c := range map[string]struct {
		derived, extra string
		keep           func(one map[string]any) bool
	}{
		"只剩本機限定": {entry("m-0c01", "SYNTHETIC_DERIVED", "memory:m-0c00", "file:topics/run.log"), "topics/run.log",
			func(one map[string]any) bool { return one["path"] == "decisions/further.md" }},
		"只引用自己": {entry("m-0c01", "SYNTHETIC_DERIVED", "memory:m-0c00", "file:decisions/derived.md"), "topics/base.md",
			func(one map[string]any) bool { return one["path"] == "decisions/derived.md" }},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDevice(t, "agents-memory")
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			put(t, d, map[string]string{
				c.extra:                "# 一般\n",
				"topics/origin.md":     scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"),
				"decisions/derived.md": c.derived,
				"decisions/further.md": entry("m-0c02", "SYNTHETIC_FURTHER", "memory:m-0c01"),
			})
			syncNow(t, exitOK, "--project", "none")
			remove(t, d, "topics/origin.md")
			file := filepath.Join(d.home, ".munin", "sync-limits.json")
			var records []map[string]any
			if err := json.Unmarshal([]byte(readFile(t, file)), &records); err != nil {
				t.Fatal(err)
			}
			for _, one := range records { // 只留下引用，起點 m-0c00 的線索也一併遺失
				if cites, _ := one["cites"].([]any); one["path"] == "decisions/derived.md" {
					one["cites"] = slices.DeleteFunc(cites, func(name any) bool { return name == "m-0c00" })
				}
			}
			data, _ := json.Marshal(slices.DeleteFunc(records, func(one map[string]any) bool { return !c.keep(one) }))
			write(t, file, string(data))
			for range 2 {
				wantMissing(t, syncNow(t, exitOK, "--project", "none"), "derived.md", "further.md", "m-0c0")
				wantMissing(t, d.git(t, "log", "-p", "--all"), "SYNTHETIC_DERIVED", "SYNTHETIC_FURTHER")
			}
		})
	}
}

// 記憶庫中任何位置的具名管道都不能讓同步與讀取等待，不論有沒有限制。
func TestPipesDoNotBlock(t *testing.T) {
	for _, name := range []string{"topics/events.pipe", "topics/events.md", "daily/2026-01-05.md", "private/events.pipe", "private/events.md", "alias.md", "MEMORY.md", "settings.json", "keeper.json", ".gitignore", "environment/common/requirements.yaml"} {
		for _, isolated := range []bool{false, true} {
			t.Run(fmt.Sprint(name, "/隔離 ", isolated), func(t *testing.T) {
				_, b, _ := twoDevices(t, nil)
				b.use(t)
				if isolated {
					memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
				}
				target := name
				if name == "alias.md" {
					target = "topics/events.pipe"
					linkTo(t, b, target, name)
				}
				os.Remove(filepath.Join(b.library, filepath.FromSlash(target)))
				pipe(t, b, target)
				for _, command := range []string{"memory-sync", "memory-read"} {
					done := make(chan struct{})
					go func() {
						defer close(done)
						runMunin(command)
					}()
					select {
					case <-done:
					case <-time.After(10 * time.Second):
						t.Errorf("%s 等待具名管道", command)
						if file, err := os.OpenFile(filepath.Join(b.library, filepath.FromSlash(target)), os.O_RDWR, 0); err == nil {
							file.Close() // 讓等待的讀取結束
						}
						<-done
						return
					}
				}
			})
		}
	}
}

// 沒有任何限制時不留下紀錄，也沒有新的說明。只有不會同步的檔案而沒有內容引用時也一樣。
func TestOrdinaryLibrariesKeepNoLimits(t *testing.T) {
	d := newDevice(t, "agents-memory")
	for _, extra := range []map[string]string{nil, {"topics/run.log": "SYNTHETIC_LOG\n"}} {
		put(t, d, extra)
		put(t, d, map[string]string{"topics/a.md": sourcedEntry("m-0c01", fmt.Sprint("SYNTHETIC_A", len(extra)), []string{"global"}, []string{"user:2026-01-05"})})
		wantMissing(t, syncNow(t, exitOK), "未納入", "受到限制")
		if _, err := os.Stat(filepath.Join(d.home, ".munin", "sync-limits.json")); !os.IsNotExist(err) {
			t.Error("不應建立限制的紀錄")
		}
	}
}

// 限制的紀錄讀不懂時不能當成沒有限制。
func TestDamagedLimitsStopTheSync(t *testing.T) {
	a, _, remote := twoDevices(t, nil)
	a.use(t)
	put(t, a, map[string]string{"topics/new.md": "# SYNTHETIC_NEW\n"})
	write(t, filepath.Join(a.home, ".munin", "sync-limits.json"), "{")
	_, out := runMunin("memory-sync", "--project", "none")
	wantContains(t, out, "sync-limits.json", "同步因此停止")
	wantMissing(t, published(t, remote)+a.git(t, "log", "-p", "--all"), "SYNTHETIC_NEW")
}

// 正文提到本機限定的識別時也是衍生內容，以它為來源的條目同樣不送出。
func TestMentionsOfPrivateEntriesAreFollowed(t *testing.T) {
	d := newDevice(t, "agents-memory")
	put(t, d, map[string]string{
		"private/origin.md": sourcedEntry("m-0c00", "SYNTHETIC_ORIGIN", []string{"global"}, []string{"user:2026-01-05"}),
		"topics/mention.md": sourcedEntry("m-0c01", "依據 m-0c00", []string{"global"}, []string{"user:2026-01-05"}),
		"topics/further.md": sourcedEntry("m-0c02", "SYNTHETIC_FURTHER", []string{"global"}, []string{"memory:m-0c01"}),
		"topics/path.md":    sourcedEntry("m-0c03", "依據 private/other/../origin.md", []string{"global"}, []string{"user:2026-01-05"}),
	})
	wantContains(t, syncNow(t, exitOK), "topics/further.md，來源衍生自本機限定的內容")
	wantMissing(t, d.git(t, "ls-files"), "mention.md", "further.md", "path.md")

	remove(t, d, "private/origin.md") // 正文的依據消失後也一樣
	for range 2 {
		wantContains(t, syncNow(t, exitOK), "topics/mention.md，引用本機限定的內容", "先前確認過受到限制")
		wantMissing(t, d.git(t, "ls-files"), "mention.md", "further.md", "path.md")
	}
}

// 起點受限的舊版本因其他設備的修改而更新時，不算來源消失，即使同步同時刪除了記下舊版本的 refs/munin/received。
func TestAppliedChangesAreNotMissingSources(t *testing.T) {
	const origin = "topics/origin.md"
	text := func(id, body string, sources ...string) string {
		return sourcedEntry(id, body, []string{"global"}, append(sources, "user:2026-01-05"))
	}
	a, b, remote := twoDevices(t, func(a device) { put(t, a, map[string]string{origin: text("m-0c00", "依據 m-00f1")}) })
	a.use(t)
	put(t, a, map[string]string{origin: text("m-0c00", "SYNTHETIC_CHANGED") + "\n" + text("m-0c09", "依據 m-00f2")})
	syncNow(t, exitOK)
	b.use(t)
	put(t, b, map[string]string{
		"private/a.md":      text("m-00f1", "SYNTHETIC_PRIVATE") + "\n" + text("m-00f2", "SYNTHETIC_OTHER"),
		"topics/derived.md": text("m-0c01", "SYNTHETIC_DERIVED", "memory:m-0c00"),
	})
	syncNow(t, exitOK)
	wantContains(t, b.git(t, "for-each-ref"), "refs/munin/received")
	wantMissing(t, published(t, remote), "SYNTHETIC_DERIVED")
	a.use(t)
	put(t, a, map[string]string{origin: text("m-0c00", "SYNTHETIC_CHANGED")})
	syncNow(t, exitOK)
	b.use(t)
	syncNow(t, exitOK)
	wantContains(t, b.read(t, origin), "SYNTHETIC_CHANGED")
	syncNow(t, exitOK)
	wantContains(t, published(t, remote), "SYNTHETIC_DERIVED")
}

// 其他設備把起點改到隔離的專案時，同時送來的衍生內容也不寫入，即使這台的起點仍是舊的範圍。
func TestIncomingScopeChangeLimitsItsDerivatives(t *testing.T) {
	const origin = "topics/origin.md"
	a, b, _ := twoDevices(t, func(a device) {
		put(t, a, map[string]string{origin: sourcedEntry("m-0c00", "SYNTHETIC_ORIGIN", []string{"global"}, []string{"user:2026-01-05"})})
	})
	a.use(t)
	put(t, a, map[string]string{origin: scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"), "topics/derived.md": sourcedEntry("m-0c01", "SYNTHETIC_DERIVED", []string{"global"}, []string{"memory:m-0c00"})})
	syncNow(t, exitOK)
	b.use(t)
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	wantContains(t, syncNow(t, exitOK, "--project", "none"), "2 個檔案受授權限制")
	wantMissing(t, fmt.Sprint(b.work(t)), "SYNTHETIC_DERIVED")
}

// whileWaiting 持有鎖並啟動命令，確認它已在等待後執行 change 再釋放，回傳命令的結果。
func whileWaiting(t *testing.T, lock string, waiting func() bool, change func(), args ...string) (code int, out string) {
	t.Helper()
	unlock, err := memory.TryLock(lock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		code, out = runMunin(args...)
	}()
	for deadline := time.Now().Add(time.Minute); !waiting() || !strings.Contains(allStacks(), "memory.Lock("); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			unlock()
			t.Fatal("命令沒有開始等待")
		}
	}
	time.Sleep(300 * time.Millisecond) // 判定完成，停在等鎖
	change()
	unlock()
	<-done
	return code, out
}

// editConfig 以原子替換改變 config.json，模擬持鎖的另一個程序。
func (d device) editConfig(t *testing.T, key string, value any) {
	t.Helper()
	name := filepath.Join(d.home, ".munin", "config.json")
	config := map[string]any{}
	if err := json.Unmarshal([]byte(readFile(t, name)), &config); err != nil {
		t.Fatal(err)
	}
	config[key] = value
	data, _ := json.Marshal(config)
	if err := memory.WriteFileAtomic(name, data); err != nil {
		t.Fatal(err)
	}
}

// 等待設定的鎖時授權收緊，以收緊後的授權判定，與 settings --set 相同。
func TestReceivedSettingsAreCheckedAfterTheLock(t *testing.T) {
	const incoming = `{"project_preferences":{"` + isolatedProject + `":{"write_density":"full"}}}`
	for _, receive := range []string{"memory-sync", "memory-read"} {
		t.Run(receive, func(t *testing.T) {
			a, b, _ := twoDevices(t, nil)
			a.use(t)
			put(t, a, map[string]string{"settings.json": incoming, "topics/open.md": "# 甲的新檔\n"})
			syncNow(t, exitOK)
			head := strings.TrimSpace(a.git(t, "rev-parse", "HEAD"))
			b.use(t)
			fetched := func() bool {
				return strings.TrimSpace(gitText(b.library, "for-each-ref", "--format=%(objectname)", "refs/remotes/")) == head
			}
			code, out := whileWaiting(t, filepath.Join(b.home, ".munin", "config.json.lock"), fetched, func() {
				b.editConfig(t, "access_limits", map[string]string{"project:" + isolatedProject: "isolated"})
			}, receive, "--project", "none")
			if code != exitOK {
				t.Fatalf("結束碼 %d：%s", code, out)
			}
			if text, exists := b.text("settings.json"); exists {
				t.Errorf("寫入了已隔離專案的偏好：%s", text)
			}
			wantContains(t, b.read(t, "topics/open.md"), "甲的新檔")
			if receive == "memory-sync" {
				wantContains(t, out, "1 個檔案受授權限制")
			}
		})
	}
}

// 沒有同步的檔案照原因列出；這台設有隔離的專案時只有原因與數量，名稱含不含隔離專案的識別都不說。
func TestHeldNamesDoNotRevealIsolatedProjects(t *testing.T) {
	d := newDevice(t, "agents-memory")
	const marks = "# 標題\n<<<<<<< a\n一\n=======\n二\n>>>>>>> b\n"
	put(t, d, map[string]string{"decisions/" + isolatedProject + "-n.md": marks, "decisions/open.md": marks})
	wantContains(t, syncNow(t, exitOK, "--project", "none"), "未納入同步：decisions/open.md，含未處理的 Git 衝突標記")
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	out := syncNow(t, exitOK, "--project", "none")
	wantContains(t, out, unnamedHeld(2, "含未處理的 Git 衝突標記"))
	wantMissing(t, out, isolatedProject, "open.md", "decisions")
}

// 本機限定的條目在正文提到其他專案的識別時，讀取不提供它，但同步照常執行，複製到共用位置的同一段內容仍然擋下。
func TestPrivateEntriesNamingProjectsDoNotStopSync(t *testing.T) {
	d := newDevice(t, "agents-memory")
	text := func(id string) string {
		return plainEntry(id, "私事", "SYNTHETIC_PRIVATE 見 "+isolatedProject, []string{"user:2026-01-05"})
	}
	put(t, d, map[string]string{"private/decisions/a.md": text("m-0c01"), "decisions/copy.md": text("m-0c02"), "decisions/open.md": plainEntry("m-0c03", "公開", "SYNTHETIC_OPEN", []string{"user:2026-01-05"})})
	syncNow(t, exitOK, "--project", "none")
	wantContains(t, d.git(t, "log", "-p"), "SYNTHETIC_OPEN")
	wantMissing(t, d.git(t, "log", "-p"), "SYNTHETIC_PRIVATE")
}

// 等待記憶庫的鎖時改為純本機，或改由另一個環境負責 Git，就不再提交。
func TestWaitingSyncFollowsTheLatestChoice(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, d device){
		"純本機": func(t *testing.T, d device) {
			d.editConfig(t, "preferences", map[string]string{"sync_storage": "local"})
		},
		"另一環境": func(t *testing.T, d device) {
			write(t, filepath.Join(d.library, ".git", "munin-executor"), "d-0000000000000001\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, b, _ := twoDevices(t, nil)
			b.use(t)
			put(t, b, map[string]string{"topics/new.md": "# 新內容\n"})
			before := commits(t, b)
			started := func() bool {
				unlock, err := memory.TryLock(filepath.Join(b.home, ".munin", "sync.lock"))
				if err == nil {
					unlock()
				}
				return err != nil
			}
			code, out := whileWaiting(t, filepath.Join(b.home, ".munin", "library.lock"), started, func() { change(t, b) }, "memory-sync")
			if code != exitOK || commits(t, b) != before {
				t.Errorf("結束碼 %d，仍然提交：%s", code, out)
			}
			wantContains(t, out, "本機 Git：未執行")
		})
	}
}

// waitPoints 是同步等待鎖的每一個位置。fetched 表示等待前已取得遠端的內容，由 Git 的 hook 停在該處。
// 推送前另有一次等待，它與提交使用同一個 lock，因此由 TestEverySyncLockIsRechecked 確認。
var waitPoints = map[string]struct {
	lock    func(d device) string
	fetched bool
}{
	"開始":      {func(d device) string { return filepath.Join(d.home, ".munin", "sync.lock") }, false},
	"提交前":     {func(d device) string { return filepath.Join(d.home, ".munin", "library.lock") }, false},
	"共用的鎖":    {func(d device) string { return filepath.Join(d.library, ".git", "munin-library.lock") }, false},
	"合併前":     {func(d device) string { return filepath.Join(d.home, ".munin", "library.lock") }, true},
	"合併前共用的鎖": {func(d device) string { return filepath.Join(d.library, ".git", "munin-library.lock") }, true},
	"寫入設定前":   {func(d device) string { return filepath.Join(d.home, ".munin", "config.json.lock") }, true},
}

// 每一個等鎖的位置 × 等待期間的每一種變更 × 完整同步與讀取：變更後不該做的沒有寫入，分支與遠端都沒有移動。
func TestEveryWaitFollowsTheLatestState(t *testing.T) {
	const own, open, hidden = "SYNTHETIC_OWN", "SYNTHETIC_OPEN", "SYNTHETIC_HIDDEN"
	changes := map[string]func(t *testing.T, d device, other string){
		"改為純本機": func(t *testing.T, d device, _ string) {
			d.editConfig(t, "preferences", map[string]string{"sync_storage": "local"})
		},
		"改為手動": func(t *testing.T, d device, _ string) {
			d.editConfig(t, "preferences", map[string]string{"sync_timing": "manual"})
		},
		"更換執行者": func(t *testing.T, d device, _ string) {
			write(t, filepath.Join(d.library, ".git", "munin-executor"), "d-0000000000000001\n")
		},
		"更換遠端": func(t *testing.T, d device, other string) { d.git(t, "config", "remote.origin.url", other) },
		"移除遠端": func(t *testing.T, d device, _ string) { d.git(t, "remote", "remove", "origin") },
		"隔離專案": func(t *testing.T, d device, _ string) {
			d.editConfig(t, "access_limits", map[string]string{"project:" + isolatedProject: "isolated"})
		},
		"隔離帳號": func(t *testing.T, d device, _ string) {
			d.editConfig(t, "access_limits", map[string]string{"account:claude/self": "isolated"})
		},
		"改接記憶庫": func(t *testing.T, d device, _ string) {
			write(t, filepath.Join(d.home, "另一個記憶庫", "MEMORY.md"), "# 另一個記憶庫\n")
			d.editConfig(t, "data_root", filepath.Join(d.home, "另一個記憶庫"))
		},
	}
	for point, at := range waitPoints {
		for _, command := range []string{"memory-sync", "memory-read"} {
			if point == "開始" && command == "memory-read" {
				continue // 讀取不等待 sync.lock，由進行中的同步處理
			}
			if command == "memory-read" {
				at.fetched = true // 讀取只取得內容，第一次等待就在取得之後
			}
			for change, apply := range changes {
				t.Run(point+"/"+command+"/"+change, func(t *testing.T) {
					a, b, remote := twoDevices(t, nil)
					a.use(t)
					put(t, a, map[string]string{
						"settings.json": `{"project_preferences":{"` + isolatedProject + `":{"write_density":"full"}}}`,
						"topics/a.md":   sourcedEntry("m-0e01", open, []string{"global"}, []string{"user:2026-01-05"}),
						"topics/x.md":   scopedEntry("m-0e02", hidden),
						"topics/y.md":   sourcedEntry("m-0e03", hidden, []string{"global"}, []string{"file:topics/x.md"}),
					})
					syncNow(t, exitOK)
					b.use(t)
					if !at.fetched { // 有取得內容之前的等待時，這台也有未提交的內容
						put(t, b, map[string]string{"topics/own.md": sourcedEntry("m-0e04", own, []string{"global"}, []string{"user:2026-01-05"})})
					}
					other := bareRemote(t)
					head, sent := b.git(t, "rev-parse", "HEAD"), gitIn(t, remote, "for-each-ref")
					ready, resume := filepath.Join(t.TempDir(), "ready"), filepath.Join(t.TempDir(), "resume")
					waiting := func() bool { return true }
					var unlock func()
					var err error
					if at.fetched {
						hook := filepath.Join(b.library, ".git", "hooks", "reference-transaction")
						write(t, hook, "#!/bin/sh\n[ \"$1\" = committed ] && grep -q refs/remotes/ || exit 0\ntouch '"+ready+"'\nwhile [ ! -e '"+resume+"' ]; do sleep 0.02; done\n")
						if err := os.Chmod(hook, 0o700); err != nil {
							t.Fatal(err)
						}
						waiting = func() bool {
							if _, err := os.Stat(ready); err != nil {
								return false
							}
							if unlock == nil {
								unlock, err = memory.TryLock(at.lock(b))
								write(t, resume, "")
							}
							return true
						}
					} else {
						unlock, err = memory.TryLock(at.lock(b))
					}
					var out string
					done := make(chan struct{})
					go func() {
						defer close(done)
						_, out = runMunin(command, "--project", "none", "--ai", "claude", "--account", "claude/self")
					}()
					for deadline := time.Now().Add(time.Minute); !waiting(); time.Sleep(10 * time.Millisecond) {
						if time.Now().After(deadline) {
							t.Fatal("沒有取得遠端的內容")
						}
					}
					if err != nil {
						t.Fatal(err)
					}
					for ; !strings.Contains(allStacks(), "memory.Lock("); time.Sleep(5 * time.Millisecond) {
						select {
						case <-done:
							t.Fatalf("沒有等待鎖：%s", out)
						default:
						}
					}
					apply(t, b, other)
					unlock()
					<-done

					if refs := gitIn(t, other, "for-each-ref"); refs != "" {
						t.Errorf("送到沒有確認的遠端：%s", refs)
					}
					if change == "改接記憶庫" {
						if files := snapshot(t, filepath.Join(b.home, "另一個記憶庫")); len(files) != 1 {
							t.Errorf("寫入了改接後的記憶庫：%v", files)
						}
					}
					moved, pushed := b.git(t, "rev-parse", "HEAD") != head, gitIn(t, remote, "for-each-ref") != sent
					text := fmt.Sprint(b.work(t))
					switch goesOn := change == "隔離專案" || change == "改為手動" && command == "memory-sync"; {
					case goesOn:
						if strings.Contains(text, open) != true || strings.Contains(text, hidden) != (change == "改為手動") || strings.Contains(text, isolatedProject) != (change == "改為手動") {
							t.Errorf("應只套用仍然允許的內容：%s\n%s", text, out)
						}
					case strings.HasSuffix(change, "遠端") && !at.fetched: // 保存到本機 Git 不需要遠端
						if pushed || strings.Contains(text, open) || strings.Contains(b.git(t, "log", "-p"), open) {
							t.Errorf("%s後仍然連線：%s", change, out)
						}
					case moved || pushed || strings.Contains(text, open) || strings.Contains(text, hidden):
						t.Errorf("變更後仍然繼續，分支移動 %v，推送 %v：%s", moved, pushed, out)
					}
				})
			}
		}
	}
}

// 之後新增的等鎖點也要經過 hold，否則這裡失敗。例外須寫明理由。
func TestEverySyncLockIsRechecked(t *testing.T) {
	locks := map[string]bool{"Lock": true, "TryLock": true, "lock": true, "lockLibrary": true, "lockShared": true, "openWriter": true, "UpdateConfig": true, "lockConfig": true, "HoldConfig": true}
	allowed := map[string]string{
		"SyncLibrary":  "sync.lock：等待以前設為授權不明，取得後由 execute 開頭的 renew 重新核對；取不到時就停在不明，輸出只有固定分類",
		"updateCopies": "不等待，只記錄副本，不變更記憶庫",
		"lockShared":   "lockLibrary 的一部分",
	}
	seen := map[string]int{}
	for _, pattern := range []string{"../../memory/git_*.go", "../../memory/sync_*.go", "memory_sync.go"} {
		names, _ := filepath.Glob(pattern)
		for _, name := range names {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range file.Decls {
				function, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				if function.Name.Name == "execute" {
					first, _ := function.Body.List[0].(*ast.AssignStmt)
					if first == nil || called(first.Rhs[0]) != "s.renew" {
						t.Error("execute 須先呼叫 renew")
					}
				}
				var walk func(node ast.Node) bool
				walk = func(node ast.Node) bool {
					switch used := node.(type) {
					case *ast.CallExpr:
						if called(used) == "s.hold" {
							seen["hold"]++
							return false
						}
					case *ast.SelectorExpr:
						if x, ok := used.X.(*ast.Ident); ok && x.Name == "s" && used.Sel.Name == "lock" {
							return false // 它本身經過 hold
						}
					case *ast.Ident:
						if locks[used.Name] && used.Obj == nil {
							seen[function.Name.Name]++
							if allowed[function.Name.Name] == "" {
								t.Errorf("%s 的 %s 取得鎖後沒有經過 hold", name, function.Name.Name)
							}
						}
					}
					return true
				}
				ast.Inspect(function.Body, walk)
			}
		}
	}
	if seen["hold"] != 2 || seen["SyncLibrary"] == 0 {
		t.Errorf("檢查沒有找到預期的等鎖點：%v", seen)
	}
}

func called(node ast.Expr) string {
	if call, ok := node.(*ast.CallExpr); ok {
		return types.ExprString(call.Fun)
	}
	return ""
}

// 取得內容之後、推送以前遠端位址改變時，不推送到沒有確認過的位址。
func TestChangedAddressIsNotPushedTo(t *testing.T) {
	a, b, _ := twoDevices(t, nil)
	other := bareRemote(t)
	a.use(t)
	put(t, a, map[string]string{"topics/a.md": "# 甲的內容\n"})
	syncNow(t, exitOK)
	hook := filepath.Join(b.library, ".git", "hooks", "reference-transaction")
	write(t, hook, "#!/bin/sh\nif [ \"$1\" = committed ] && grep -q refs/remotes/; then git config remote.origin.url '"+other+"'; fi\n")
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	b.use(t)
	put(t, b, map[string]string{"topics/b.md": "# 乙的內容\n"})
	wantContains(t, syncNow(t, exitNeedsConfirm), "尚未確認")
	if refs := gitIn(t, other, "for-each-ref"); refs != "" {
		t.Errorf("推送到沒有確認的遠端：%s", refs)
	}
}

// 整理歷史的期間遠端位址改變，也不推送到沒有確認過的位址。
func TestAddressChangedWhileCleaningIsNotPushedTo(t *testing.T) {
	a, _, _ := twoDevices(t, nil)
	other := bareRemote(t)
	a.use(t)
	put(t, a, map[string]string{"decisions/x.md": scopedEntry("m-0f01", "SYNTHETIC"), "topics/a.md": "# 一般\n"})
	ownGit(t, a)
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	hook := filepath.Join(a.library, ".git", "hooks", "reference-transaction")
	write(t, hook, "#!/bin/sh\nif [ \"$1\" = committed ] && grep -q refs/munin/before-clean; then git config remote.origin.url '"+other+"'; fi\n")
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	wantContains(t, syncNow(t, exitNeedsConfirm, "--clean-history", "--confirm", "--project", "none"), "尚未確認")
	if refs := gitIn(t, other, "for-each-ref"); refs != "" {
		t.Errorf("推送到沒有確認的遠端：%s", refs)
	}
}

// 第一次同步等待時改為純本機，不建立本機 Git。
func TestFirstSyncStopsBeforeCreatingTheRepository(t *testing.T) {
	d := newDevice(t, "agents-memory")
	started := func() bool { return strings.Contains(allStacks(), "memory.Lock(") }
	_, out := whileWaiting(t, filepath.Join(d.home, ".munin", "sync.lock"), started, func() {
		d.editConfig(t, "preferences", map[string]string{"sync_storage": "local"})
	}, "memory-sync")
	wantContains(t, out, "純本機")
	if memory.HasRepository(d.library) {
		t.Errorf("仍然建立了本機 Git：%s", out)
	}
}

func allStacks() string {
	stack := make([]byte, 1<<20)
	return string(stack[:runtime.Stack(stack, true)])
}

// 寫入後的同步使用命令已解析的情境，其他參數的值不會被當成情境。
func TestSyncAfterWritingUsesTheParsedContext(t *testing.T) {
	a, _, remote := twoDevices(t, nil)
	a.use(t)
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	for i, body := range []string{"--account=unconnected", "--project=" + isolatedProject, "--conversation=x"} {
		out := remember(t, exitOK, append(preference(fmt.Sprintf("SYNTHETIC_CTX_%d", i), body), "--project", "none")...)
		wantContains(t, out, "同步：本機 Git 已提交，遠端已同步")
		wantContains(t, gitIn(t, remote, "show", "main:PREFERENCES.md"), fmt.Sprintf("SYNTHETIC_CTX_%d", i))
	}
	// 真正的情境仍然有效，正文不能把它改寬。
	out := remember(t, exitFailed, append(preference("另一筆", "--project=none"), "--project", isolatedProject)...)
	wantContains(t, out, "受限")

	put(t, a, map[string]string{"decisions/pending.md": entryText("m-0f03", "decision", "推測", "合成推測", `,"status":"pending"`)})
	waiting := only(t, stored(t, a.library, "pending"))
	out = munin(t, exitOK, "memory-pending", "--project", "none", "--id", waiting.ID, "--seen", waiting.Version(), "--accept")
	wantContains(t, out, "同步：本機 Git 已提交，遠端已同步")

	project := newProject(t, filepath.Join(t.TempDir(), "甲"), "甲")
	out = munin(t, exitOK, "project-update", "--dir", project, "--progress", "--project="+isolatedProject)
	wantContains(t, out, "同步：本機 Git 已提交，遠端已同步")
	// 沒有決定時只是查看，值看起來像決定也一樣。
	wantMissing(t, munin(t, exitOK, "memory-pending", "--project", "none", "--id", "m-0", "--seen", "--accept"), "同步：")
}

// 沒有套用時說明怎麼查看對方的版本與之後的步驟，只列一次，受授權限制的不提供。
func TestUnappliedChangesExplainTheNextStep(t *testing.T) {
	const next = "git show HEAD:"
	need := func(environments, values string) string {
		return "version: 1\nitems:\n  - id: user:demo\n    name: demo\n    kind: cli\n    purpose: 合成\n    source: demo\n    category: required\n    environments: [" + environments + "]\n" + values
	}
	const name = "environment/common/requirements.yaml"
	a, b, _ := twoDevices(t, func(a device) { put(t, a, map[string]string{name: need("linux, windows", "")}) })
	a.use(t)
	put(t, a, map[string]string{name: need("linux", "")})
	syncNow(t, exitOK)
	b.use(t)
	put(t, b, map[string]string{name: need("linux, windows", "    values: {windows: x}\n")})
	out := syncNow(t, exitOK)
	wantContains(t, out, untouched+name, next, "munin memory-sync")
	if strings.Count(out, next) != 1 {
		t.Errorf("下一步應只列一次：%s", out)
	}
	wantTrimmed(t, b.git(t, "show", "HEAD:"+name), need("linux", "")) // 照著做看得到對方的版本

	put(t, b, map[string]string{name: need("linux", "")})
	wantMissing(t, syncNow(t, exitOK), next)
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	a.use(t)
	put(t, a, map[string]string{"decisions/x.md": scopedEntry("m-0f01", "SYNTHETIC")})
	syncNow(t, exitOK)
	b.use(t)
	wantMissing(t, syncNow(t, exitOK, "--project", "none"), next)
	if needed, err := keeperJobs["git-sync"].Check(context.Background()); err != nil || needed {
		t.Errorf("沒有可做的工作：%v %v", needed, err)
	}
}

// ---- 保護：紀錄遺失後被指出的條目只留在這台設備，沒有任何操作能結束 ----

var syntheticUser = []string{"global"}

func plainEntry(id, title, body string, sources []string) string {
	if sources == nil {
		sources = []string{}
	}
	meta, _ := json.Marshal(map[string]any{"id": id, "kind": "decision", "scope": syntheticUser, "sources": sources, "status": "active"})
	return "## " + title + "\n<!-- munin " + string(meta) + " -->\n" + body + "\n"
}

// trimmedLibrary 建立 A ← B ← C：A 受限，B 在 decisions/b.md，C 以 cite 引用 B。刪除 A 之後只留下 C 的紀錄，還沒有再同步。
// other 是接到同一個遠端的另一台設備。
func trimmedLibrary(t *testing.T, private bool, b, cite string) (held, other device, remote string) {
	t.Helper()
	remote = bareRemote(t)
	onDay(t, "2026-01-05")
	other = newDevice(t, "agents-memory")
	connectRemote(t, remote)
	held = newDevice(t, "agents-memory")
	connectRemote(t, remote)
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	memoryAccess(t, exitOK, "--limit", "project:"+readOnlyProject+"=read-only")
	put(t, held, map[string]string{ // 唯讀專案的條目，以及引用它的全域條目
		"topics/ro.md":  strings.Replace(plainEntry("m-0c60", "唯讀", "SYNTHETIC_READONLY", []string{"user:2026-01-05"}), `"scope":["global"]`, `"scope":["project:`+readOnlyProject+`"]`, 1),
		"topics/via.md": plainEntry("m-0c61", "間接", "SYNTHETIC_VIA", []string{"memory:m-0c60"}),
	})
	origin, text := "topics/origin.md", scopedEntry("m-0c00", "SYNTHETIC_ORIGIN")
	if private {
		origin, text = "private/origin.md", plainEntry("m-0c00", "起點", "SYNTHETIC_ORIGIN", []string{"user:2026-01-05"})
	}
	put(t, held, map[string]string{
		origin:           text,
		"topics/x.md":    plainEntry("m-0c50", "公開", "SYNTHETIC_PUBLIC", []string{"user:2026-01-05"}),
		"decisions/b.md": b,
		"decisions/c.md": plainEntry("m-0c02", "丙", "SYNTHETIC_C", []string{cite}),
	})
	syncNow(t, exitOK, "--project", "none")
	remove(t, held, origin)
	syncNow(t, exitOK, "--project", "none")
	saveLimits(t, held, slices.DeleteFunc(limitRecords(t, held), func(one map[string]any) bool { return one["id"] != "m-0c02" || one["place"] != nil }))
	return held, other, remote
}

// guardedLibrary 接著同步一次，B 因此受到保護。
func guardedLibrary(t *testing.T, private bool, b, cite string) (held, other device, remote string) {
	t.Helper()
	held, other, remote = trimmedLibrary(t, private, b, cite)
	wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard", "只留在這台設備")
	wantContains(t, published(t, remote), "SYNTHETIC_PUBLIC")
	wantMissing(t, published(t, remote), "SYNTHETIC_B", "SYNTHETIC_C")
	return held, other, remote
}

func limitRecords(t *testing.T, d device) (records []map[string]any) {
	t.Helper()
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(d.home, ".munin", "sync-limits.json"))), &records); err != nil {
		t.Fatal(err)
	}
	return records
}

func saveLimits(t *testing.T, d device, records []map[string]any) {
	t.Helper()
	data, _ := json.Marshal(records)
	write(t, filepath.Join(d.home, ".munin", "sync-limits.json"), string(data))
}

// guarded 回報紀錄中有沒有這個識別的保護。
func guarded(records []map[string]any, id string) bool {
	return slices.ContainsFunc(records, func(one map[string]any) bool { return one["place"] == "guard" && one["id"] == id })
}

// wantOnlyHere 核對受保護的內容沒有離開這台設備：遠端的全部物件與另一台同步後的工作檔都沒有這些文字。
func wantOnlyHere(t *testing.T, held, other device, remote string, markers ...string) {
	t.Helper()
	wantMissing(t, published(t, remote), markers...)
	other.use(t)
	syncNow(t, exitOK)
	for name, text := range other.work(t) {
		for _, marker := range markers {
			if strings.Contains(text, marker) {
				t.Errorf("另一台的 %s 取得了 %s：\n%s", name, marker, text)
			}
		}
	}
	held.use(t)
}

// 已經受到保護之後，沒有任何操作能結束它：內容、來源與日期怎麼改，一般的寫入與採用候選，搬移、刪除再重建、改回原文，
// 手動改寫 sync-limits.json，另一台送來同一筆的其他版本，解除隔離，或帶上已經移除的選項，都一樣。
// 每一種之後同步兩次，各核對遠端的全部物件與另一台實際取得的內容。
func TestNothingEndsAGuard(t *testing.T) {
	const mention = "SYNTHETIC_B 依據 m-0c00"
	old := "user:2026-01-05"
	b := func(sources ...string) string { return plainEntry("m-0c01", "乙", "SYNTHETIC_B", sources) }
	type act = func(t *testing.T, held, other device)
	edit := func(files map[string]string) act {
		return func(t *testing.T, held, _ device) {
			for file, text := range files {
				if text == "" {
					remove(t, held, file)
				} else {
					put(t, held, map[string]string{file: text})
				}
			}
		}
	}
	// 改寫紀錄的同時把來源改成找得到、不受限的依據：紀錄若被採信，這一筆就會送出。
	records := func(change func(list []map[string]any) []map[string]any) act {
		return func(t *testing.T, held, _ device) {
			saveLimits(t, held, change(limitRecords(t, held)))
			put(t, held, map[string]string{"decisions/b.md": b("memory:m-0c50", old)})
		}
	}
	version := func(t *testing.T, held device) string {
		return memory.ParseDocument([]byte(held.read(t, "decisions/b.md"))).Entries()[0].Version()
	}
	for name, c := range map[string]struct {
		private      bool
		before, cite string
		act          act
	}{
		"等價的路徑":             {false, b("file:topics/origin.md"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": b("file:topics/./origin.md")})},
		"加上段落":              {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": b("memory:m-0c00#section")})},
		"換成不存在的識別":          {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": b("memory:m-0c99")})},
		"清空來源":              {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": b()})},
		"紀錄指向檔案，只換識別":       {false, b("memory:m-0c00"), "file:decisions/b.md", edit(map[string]string{"decisions/b.md": plainEntry("m-0c77", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"})})},
		"沒有來源，正文多一個逗號":      {true, plainEntry("m-0c01", "乙", mention, nil), "memory:m-0c01", edit(map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", mention+"，", nil)})},
		"原本就有本人依據，正文多一個逗號":  {true, plainEntry("m-0c01", "乙", mention, []string{old}), "memory:m-0c01", edit(map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", mention+"，", []string{old})})},
		"原有的本人依據換一種寫法":      {false, b(old, "memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": b("USER:2026-01-05#again")})},
		"引用加上 user 前綴":      {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": b("user:memory:m-0c00")})},
		"加上新的本人依據，找不到的來源仍在": {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": b("memory:m-0c00", "user:2026-01-07")})},
		"只留本人依據與找得到的來源":     {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": b("memory:m-0c50", old)})},
		"只換識別":              {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": plainEntry("m-0c77", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"})})},
		"紀錄指向檔案，換識別並改正文":    {false, b("memory:m-0c00"), "file:decisions/b.md", edit(map[string]string{"decisions/b.md": plainEntry("m-0c77", "乙", "SYNTHETIC_B 改寫", []string{"memory:m-0c00"})})},
		"引用仍受限的條目":          {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": b("memory:m-0c02", "user:2026-01-07")})},
		"引用它的條目已刪除":         {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/c.md": ""})},
		"無效的日期":             {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": b("user:2026-49-99", "user:0000-00-00", "user:2026-02-29")})},
		"今天與未來的日期":          {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": b("user:2026-01-06", "user:2099-12-31", "memory:m-0c50")})},
		"搬到別的檔案":            {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": "", "decisions/moved.md": b("memory:m-0c50", old)})},
		"換識別又搬到別的檔案":        {false, b("memory:m-0c00"), "memory:m-0c01", edit(map[string]string{"decisions/b.md": "", "decisions/moved.md": plainEntry("m-0c77", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"})})},
		"更正標題": {true, plainEntry("m-0c01", "乙", mention, []string{old}), "memory:m-0c01", func(t *testing.T, held, _ device) {
			onDay(t, "2026-01-09") // 寫入命令自動加上的日期是新的
			munin(t, exitOK, "memory-write", "--basis", "requested", "--id", "m-0c01", "--seen", version(t, held), "--title", "EDITED", "--project", "none")
			wantContains(t, held.read(t, "decisions/b.md"), "EDITED", "user:2026-01-09", mention)
		}},
		"採用候選": {true, plainEntry("m-0c01", "乙", mention, []string{old}), "memory:m-0c01", func(t *testing.T, held, _ device) {
			onDay(t, "2026-01-09")
			current := version(t, held)
			munin(t, exitNeedsConfirm, "memory-write", "--basis", "requested", "--id", "m-0c01", "--seen", "舊的版本", "--title", "EDITED", "--project", "none")
			pending := only(t, stored(t, held.library, "pending"))
			munin(t, exitOK, "memory-pending", "--id", pending.ID, "--seen", pending.Version(), "--current", current, "--accept", "--project", "none")
			wantContains(t, held.read(t, "decisions/b.md"), "EDITED", mention)
		}},
		"刪除再重建": {false, b("memory:m-0c00"), "memory:m-0c01", func(t *testing.T, held, _ device) {
			remove(t, held, "decisions/b.md")
			syncNow(t, exitOK, "--project", "none")
			put(t, held, map[string]string{"decisions/b.md": b("memory:m-0c50", old)})
		}},
		"連同引用它的條目刪除再重建": {false, b("memory:m-0c00"), "memory:m-0c01", func(t *testing.T, held, _ device) {
			c := held.read(t, "decisions/c.md")
			remove(t, held, "decisions/b.md")
			remove(t, held, "decisions/c.md")
			syncNow(t, exitOK, "--project", "none")
			put(t, held, map[string]string{"decisions/b.md": b("memory:m-0c50", old), "decisions/c.md": c})
		}},
		"改寫後改回原文": {false, b("memory:m-0c00"), "memory:m-0c01", func(t *testing.T, held, _ device) {
			put(t, held, map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B 改寫", []string{"memory:m-0c50", old})})
			syncNow(t, exitOK, "--project", "none")
			put(t, held, map[string]string{"decisions/b.md": b("memory:m-0c00")})
		}},
		"手動加上 released 的紀錄": {false, b("memory:m-0c00"), "memory:m-0c01", records(func(list []map[string]any) []map[string]any {
			for _, one := range slices.Clone(list) {
				if one["place"] == "guard" {
					copied := maps.Clone(one)
					copied["place"] = "released"
					list = append(list, copied, map[string]any{"place": "released", "path": "decisions/b.md", "id": "m-0c01"},
						map[string]any{"place": "released", "path": "decisions/b.md", "id": "m-0c01", "project": isolatedProject, "local": true})
				}
			}
			return list
		})},
		"手動把保護改成上一版的格式並標記 released 與 confirmed": {false, b("memory:m-0c00"), "memory:m-0c01", records(func(list []map[string]any) []map[string]any {
			for _, one := range list {
				if one["place"] == "guard" {
					one["released"], one["confirmed"], one["vouched"], one["seen"] = true, true, []string{"2026-01-01"}, []string{"0123456789abcdef"}
					delete(one, "text") // 上一版的保護紀錄沒有這個欄位
				}
			}
			return list
		})},
		"手動把保護改成 released": {false, b("memory:m-0c00"), "memory:m-0c01", records(func(list []map[string]any) []map[string]any {
			for _, one := range list {
				if one["place"] == "guard" {
					one["place"] = "released"
				}
			}
			return list
		})},
		"刪除保護的紀錄": {false, b("memory:m-0c00"), "memory:m-0c01", records(func(list []map[string]any) []map[string]any {
			return slices.DeleteFunc(list, func(one map[string]any) bool { return one["place"] == "guard" })
		})},
		"刪除保護以外的紀錄": {false, b("memory:m-0c00"), "memory:m-0c01", records(func(list []map[string]any) []map[string]any {
			return slices.DeleteFunc(list, func(one map[string]any) bool { return one["place"] != "guard" })
		})},
		"另一台送來同一筆的另一個版本": {false, b("memory:m-0c00"), "memory:m-0c01", func(t *testing.T, held, other device) {
			other.use(t)
			put(t, other, map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_ELSEWHERE", []string{old})})
			syncNow(t, exitOK)
			held.use(t)
		}},
		"解除隔離": {false, b("memory:m-0c00"), "memory:m-0c01", func(t *testing.T, held, _ device) {
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=read-write", "--confirm")
			put(t, held, map[string]string{"decisions/b.md": b("memory:m-0c50", old)})
		}},
		"帶上已經移除的選項": {false, b("memory:m-0c00"), "memory:m-0c01", func(t *testing.T, held, _ device) {
			put(t, held, map[string]string{"decisions/b.md": b("memory:m-0c50", old)})
			unknown := munin(t, exitUsage, "memory-sync", "--project", "none", "--no-such-option")
			for _, args := range [][]string{{"--release"}, {"--release", "--code", "0000000000"}, {"--code", "0000000000"}} {
				out := munin(t, exitUsage, append([]string{"memory-sync", "--project", "none"}, args...)...)
				if want := strings.Replace(unknown, "-no-such-option", args[0][1:], 1); out != want { // 與其他未知選項相同的處理
					t.Errorf("%v 的輸出與未知選項不同：\n%s\n預期：\n%s", args, out, want)
				}
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			held, other, remote := guardedLibrary(t, c.private, c.before, c.cite)
			c.act(t, held, other)
			for range 2 {
				wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard", "只留在這台設備")
				wantOnlyHere(t, held, other, remote, "SYNTHETIC_B", "SYNTHETIC_C")
				if list := limitRecords(t, held); !slices.ContainsFunc(list, func(one map[string]any) bool { return one["place"] == "guard" }) ||
					slices.ContainsFunc(list, func(one map[string]any) bool {
						return one["place"] == "released"
					}) {
					t.Errorf("同步後的紀錄沒有保護，或留有放行的紀錄：%v", list)
				}
			}
		})
	}
}

// 使用者在這一版還能做的事，docs/git-sync.md 寫的每一種都在這裡：引用受保護條目的內容改掉來源後可以同步，
// 另寫一筆識別與正文都不同的新條目可以同步；受保護的那一筆與正文相同的複製仍只留在這台設備。
func TestWhatStillSyncsBesideAGuard(t *testing.T) {
	held, other, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
	put(t, held, map[string]string{
		"decisions/c.md":    plainEntry("m-0c02", "丙", "SYNTHETIC_C", []string{"user:2026-01-05"}),
		"decisions/new.md":  plainEntry("m-0c08", "新", "SYNTHETIC_FRESH", []string{"user:2026-01-05"}),
		"decisions/copy.md": plainEntry("m-0c09", "複製", "SYNTHETIC_B", []string{"user:2026-01-05"}),
	})
	out := syncNow(t, exitOK, "--project", "none")
	wantContains(t, out, "標為 guard", "只留在這台設備")
	wantContains(t, published(t, remote), "SYNTHETIC_C", "SYNTHETIC_FRESH")
	wantOnlyHere(t, held, other, remote, "SYNTHETIC_B")
	for _, name := range []string{"decisions/c.md", "decisions/new.md"} {
		if _, exists := other.text(name); !exists {
			t.Errorf("另一台沒有取得 %s", name)
		}
	}
}

// 沒有遺失紀錄、因此沒有保護的內容，限制照當下的授權計算：解除那個專案的隔離之後就會同步，來源已經刪除時也一樣。
func TestLiftingIsolationSyncsUnguardedContent(t *testing.T) {
	for name, gone := range map[string]bool{"來源還在": false, "來源已經刪除": true} {
		t.Run(name, func(t *testing.T) {
			remote := bareRemote(t)
			onDay(t, "2026-01-05")
			other := newDevice(t, "agents-memory")
			connectRemote(t, remote)
			held := newDevice(t, "agents-memory")
			connectRemote(t, remote)
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			put(t, held, map[string]string{
				"topics/origin.md": scopedEntry("m-0c00", "SYNTHETIC_ORIGIN"),
				"decisions/b.md":   plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}),
				"decisions/c.md":   plainEntry("m-0c02", "丙", "SYNTHETIC_C", []string{"memory:m-0c01"}),
			})
			syncNow(t, exitOK, "--project", "none")
			if gone {
				remove(t, held, "topics/origin.md")
				wantContains(t, syncNow(t, exitOK, "--project", "none"), "標有 gone")
			}
			wantOnlyHere(t, held, other, remote, "SYNTHETIC_B", "SYNTHETIC_C")
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=read-write", "--confirm")
			wantMissing(t, syncNow(t, exitOK, "--project", "none"), "標為 guard", "標有 gone")
			wantContains(t, published(t, remote), "SYNTHETIC_B", "SYNTHETIC_C")
			other.use(t)
			syncNow(t, exitOK)
			for _, name := range []string{"decisions/b.md", "decisions/c.md"} {
				if _, exists := other.text(name); !exists {
					t.Errorf("解除隔離後另一台沒有取得 %s", name)
				}
			}
		})
	}
}

// 保護在算出它的那一次同步就生效，保存下來的也是同一個集合：紀錄指出的 B 改成一般的日期來源，同時新增識別不同、正文相同的 D。
// 第一次同步就不送出兩者並記下兩者的保護，讀取觸發的同步、中途停止的同步也一樣；之後在 D 加上新的文字，也是在那一次同步就擋下。
func TestGuardsHoldInTheSyncThatFindsThem(t *testing.T) {
	for _, first := range []string{"memory-sync", "memory-read", "遠端連不上", "等鎖時加上新文字"} {
		t.Run(first, func(t *testing.T) {
			held, other, remote := trimmedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
			put(t, held, map[string]string{
				"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"user:2026-01-05"}),
				"decisions/d.md": plainEntry("m-0c05", "丁", "SYNTHETIC_B", []string{"user:2026-01-05"}),
			})
			check := func(step string, command ...string) {
				t.Helper()
				out := munin(t, exitOK, append(command, "--project", "none")...)
				if command[0] == "memory-sync" {
					wantContains(t, out, "標為 guard", "只留在這台設備")
				}
				wantOnlyHere(t, held, other, remote, "SYNTHETIC_B", "SYNTHETIC_ADDED", "SYNTHETIC_C")
				if list := limitRecords(t, held); !guarded(list, "m-0c01") || !guarded(list, "m-0c05") {
					t.Errorf("%s：紀錄沒有兩者的保護：%v", step, list)
				}
			}
			if first == "遠端連不上" { // 這一次同步中途停止，只算了一次
				if err := os.Rename(remote, remote+".away"); err != nil {
					t.Fatal(err)
				}
				runMunin("memory-sync", "--project", "none")
				if err := os.Rename(remote+".away", remote); err != nil {
					t.Fatal(err)
				}
				if list := limitRecords(t, held); !guarded(list, "m-0c01") || !guarded(list, "m-0c05") {
					t.Errorf("中途停止的同步沒有記下兩者的保護：%v", list)
				}
			} else if first != "等鎖時加上新文字" {
				check("第一次同步", first)
			}
			added := map[string]string{"decisions/d.md": plainEntry("m-0c05", "丁", "SYNTHETIC_B\n\nSYNTHETIC_ADDED", []string{"user:2026-01-05"})}
			if first == "等鎖時加上新文字" { // 第一次計算之後、提交之前就改了：第一次計算保存的保護必須已經包含 D
				whileWaiting(t, filepath.Join(held.home, ".munin", "library.lock"), func() bool { return true }, func() { put(t, held, added) }, "memory-sync", "--project", "none")
				wantOnlyHere(t, held, other, remote, "SYNTHETIC_B", "SYNTHETIC_ADDED", "SYNTHETIC_C")
			}
			put(t, held, added)
			check("加上新文字後第一次同步", "memory-sync")
			check("再同步一次", "memory-sync")
		})
	}
}

// 訊息只說實際存在的事：受保護的 B 在另一個分支留有版本，工作檔的 B 已刪除，引用它的內容有修改。
// 這時紀錄中沒有標為 gone 的來源，輸出就不說來源已不在這台電腦；說到的 guard 在紀錄中確實存在。
func TestNotesNameOnlyRecordsThatExist(t *testing.T) {
	held, other, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
	aside(t, held, "分支:other", "decisions/b.md", plainEntry("m-0c01", "乙", "SYNTHETIC_B SECOND", []string{"memory:m-0c50"}))
	remove(t, held, "decisions/b.md")
	put(t, held, map[string]string{
		"decisions/c.md": plainEntry("m-0c02", "丙", "SYNTHETIC_C NEWER", []string{"memory:m-0c01"}),
		"decisions/d.md": plainEntry("m-0c05", "丁", "SYNTHETIC_D", []string{"memory:m-0c02"}),
	})
	for range 2 {
		out := syncNow(t, exitOK, "--project", "none") // syncNow 核對提到的 gone 與 guard 都在紀錄中
		wantContains(t, out, "另有 2 個檔案受授權限制", "標為 guard", "只留在這台設備")
		record := readFile(t, filepath.Join(held.home, ".munin", "sync-limits.json"))
		wantContains(t, record, `"place": "guard"`)
		if said := strings.Contains(out, "已不在這台電腦"); said != strings.Contains(record, `"gone": true`) {
			t.Errorf("輸出提到來源已不在：%v，與紀錄不符：\n%s\n%s", said, out, record)
		}
		wantOnlyHere(t, held, other, remote, "SYNTHETIC_B", "SYNTHETIC_C", "SYNTHETIC_D")
	}
}

// 受保護對象在 Git 其他位置的版本，正文也受保護：把那個版本複製成只換識別的條目，再新增引用它的條目，兩者都只留在這台設備。
// 每一種位置 × 複製到新檔或維持原檔名 × 保護已經記下或與那個版本在同一次同步才算出，各一格。對照組先讓那個版本出現在工作檔。
// 保護在看到那個版本的那一次同步就記下。
func TestCopiesOfGuardedVersionsElsewhereStayHere(t *testing.T) {
	first := plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"})
	second := plainEntry("m-0c01", "乙", "SYNTHETIC_SECOND", []string{"user:2026-01-05"})
	for _, place := range []string{"索引", "分支:other", "stash", "工作樹", "合併", "對照：工作檔"} {
		for _, name := range []string{"decisions/d.md", "decisions/b.md", "首次/decisions/d.md", "首次/decisions/b.md"} { // 複製到新檔，或維持原檔名
			t.Run(place+"/"+name, func(t *testing.T) {
				library := guardedLibrary
				if rest, fresh := strings.CutPrefix(name, "首次/"); fresh { // 這時還沒有任何保護的紀錄
					library, name = trimmedLibrary, rest
				}
				held, other, remote := library(t, false, first, "memory:m-0c01")
				if place == "對照：工作檔" {
					put(t, held, map[string]string{"decisions/b.md": second})
				} else {
					aside(t, held, place, "decisions/b.md", second)
				}
				syncNow(t, exitOK, "--project", "none")
				texts := map[any]bool{} // 同一個識別的保護各記下甲版與乙版的正文
				for _, one := range limitRecords(t, held) {
					if one["place"] == "guard" && one["id"] == "m-0c01" {
						texts[one["text"]] = true
					}
				}
				if len(texts) < 2 && held.read(t, "decisions/b.md") == first {
					t.Errorf("第一次同步沒有記下另一個版本正文的保護：%v", limitRecords(t, held))
				}
				put(t, held, map[string]string{
					name:             strings.Replace(second, "m-0c01", "m-0c05", 1),
					"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"memory:m-0c05"}),
				})
				for range 2 {
					wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard")
					wantOnlyHere(t, held, other, remote, "SYNTHETIC_SECOND", "SYNTHETIC_E", "SYNTHETIC_B", "SYNTHETIC_C")
					if list := limitRecords(t, held); !guarded(list, "m-0c05") {
						t.Errorf("紀錄沒有複製那一筆的保護：%v", list)
					}
				}
			})
		}
	}
}

// buried 把一個檔案的版本放進可達的歷史：提交它，再提交一次刪除，之後只有較早的提交有這個版本，沒有任何 ref 直接指向它。
// how 是「分支」（other 的父提交）「深處」（other 的第 4 個祖先）「tag」（只有 tag 到得了）
// 「主線」（目前分支尚未送出的歷史）或「合併」（已經合併進目前分支的歷史）。不動這個工作樹的檔案。
func buried(t *testing.T, d device, how, name, text string) {
	t.Helper()
	author := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid"}
	base, branch := strings.TrimSpace(d.git(t, "rev-parse", "HEAD")), strings.TrimSpace(d.git(t, "branch", "--show-current"))
	folder := filepath.Join(t.TempDir(), "side")
	d.git(t, "worktree", "add", "-q", "--detach", folder, "HEAD")
	full := filepath.Join(folder, filepath.FromSlash(name))
	if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.WriteFile(full, []byte(text), 0o600)); err != nil {
		t.Fatal(err)
	}
	gitIn(t, folder, "add", "-f", name)
	gitIn(t, folder, append(slices.Clone(author), "commit", "-qm", "synthetic")...)
	gitIn(t, folder, "rm", "-q", name)
	gitIn(t, folder, append(slices.Clone(author), "commit", "-qm", "synthetic")...)
	if how == "深處" {
		for range 3 {
			gitIn(t, folder, append(slices.Clone(author), "commit", "-q", "--allow-empty", "-m", "synthetic")...)
		}
	}
	id := strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD"))
	switch how {
	case "tag":
		d.git(t, "update-ref", "refs/tags/old", id)
	case "主線": // 兩個提交之後的內容與原來相同，這個工作樹的索引與檔案不必更動
		d.git(t, "update-ref", "refs/heads/"+branch, id)
	case "合併":
		gitIn(t, folder, "checkout", "-q", "--detach", base)
		gitIn(t, folder, append(slices.Clone(author), "merge", "-q", "--no-ff", "-m", "synthetic", id)...)
		d.git(t, "update-ref", "refs/heads/"+branch, strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD")))
	default:
		d.git(t, "update-ref", "refs/heads/other", id)
	}
	d.git(t, "worktree", "remove", "--force", folder)
}

// 受保護對象在可達歷史中的版本，正文也受保護：那個版本已被後續的提交刪除，只能由較早的提交取得。
// 把它複製成只換識別的條目，再新增引用它的條目，兩者都只留在這台設備，整理歷史之後也一樣。
// 每一種位置 × 複製到新檔或維持原檔名各一格。對照組是無關的一般條目在歷史中的舊版本，複製後照常同步。
func TestCopiesOfGuardedVersionsInHistoryStayHere(t *testing.T) {
	first := plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"})
	second := plainEntry("m-0c01", "乙", "SYNTHETIC_SECOND", []string{"user:2026-01-05"})
	plain := plainEntry("m-0c70", "一般", "SYNTHETIC_PLAIN", []string{"user:2026-01-05"})
	for _, how := range []string{"分支", "深處", "tag", "主線", "合併"} {
		for _, name := range []string{"decisions/d.md", "decisions/b.md", "對照"} {
			t.Run(how+"/"+name, func(t *testing.T) {
				held, other, remote := guardedLibrary(t, false, first, "memory:m-0c01")
				control := name == "對照"
				was, old, id := "decisions/b.md", second, "m-0c01"
				if control {
					was, old, id, name = "decisions/plain.md", plain, "m-0c70", "decisions/d.md"
				}
				buried(t, held, how, was, old)
				// 推送前的歷史檢查拒絕時，依輸出整理歷史。
				if code, out := runMunin("memory-sync", "--project", "none"); code == exitNeedsConfirm {
					wantContains(t, out, "--clean-history")
					munin(t, exitOK, "memory-sync", "--clean-history", "--confirm")
				} else if code != exitOK {
					t.Fatalf("結束碼 %d：\n%s", code, out)
				}
				texts := map[any]bool{} // 同一個識別的保護各記下甲版與歷史中那個版本的正文
				for _, one := range limitRecords(t, held) {
					if one["place"] == "guard" && one["id"] == "m-0c01" {
						texts[one["text"]] = true
					}
				}
				if !control && len(texts) < 2 {
					t.Errorf("第一次同步沒有記下歷史中那個版本正文的保護：%v", limitRecords(t, held))
				}
				put(t, held, map[string]string{
					name:             strings.Replace(old, id, "m-0c05", 1),
					"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"memory:m-0c05"}),
				})
				for range 2 {
					out := syncNow(t, exitOK, "--project", "none")
					if control {
						wantContains(t, published(t, remote), "SYNTHETIC_PLAIN", "SYNTHETIC_E")
						wantOnlyHere(t, held, other, remote, "SYNTHETIC_B", "SYNTHETIC_C")
						for _, file := range []string{"decisions/d.md", "decisions/e.md"} {
							if _, exists := other.text(file); !exists {
								t.Errorf("另一台沒有取得一般內容 %s", file)
							}
						}
						continue
					}
					wantContains(t, out, "標為 guard")
					wantOnlyHere(t, held, other, remote, "SYNTHETIC_SECOND", "SYNTHETIC_E", "SYNTHETIC_B", "SYNTHETIC_C")
					if list := limitRecords(t, held); !guarded(list, "m-0c05") {
						t.Errorf("紀錄沒有複製那一筆的保護：%v", list)
					}
				}
			})
		}
	}
}

// 剩下的紀錄指出的對象只剩歷史中的版本時（工作檔已刪除），那個版本同樣受保護：複製成只換識別的條目不會送出。
func TestRecordsPointingIntoHistoryGuardIt(t *testing.T) {
	second := plainEntry("m-0c01", "乙", "SYNTHETIC_SECOND", []string{"user:2026-01-05"})
	for _, how := range []string{"分支", "tag"} {
		t.Run(how, func(t *testing.T) {
			held, other, remote := trimmedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
			buried(t, held, how, "decisions/b.md", second)
			remove(t, held, "decisions/b.md")
			syncNow(t, exitOK, "--project", "none")
			put(t, held, map[string]string{
				"decisions/d.md": strings.Replace(second, "m-0c01", "m-0c05", 1),
				"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"memory:m-0c05"}),
			})
			for range 2 {
				wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard")
				wantOnlyHere(t, held, other, remote, "SYNTHETIC_SECOND", "SYNTHETIC_E", "SYNTHETIC_B", "SYNTHETIC_C")
				if list := limitRecords(t, held); !guarded(list, "m-0c05") {
					t.Errorf("紀錄沒有複製那一筆的保護：%v", list)
				}
			}
		})
	}
}

// guardTexts 是 sync-limits.json 中這個識別的保護記下的各個正文摘要。
func guardTexts(t *testing.T, d device, id string) (texts []string) {
	t.Helper()
	for _, one := range limitRecords(t, d) {
		if text, _ := one["text"].(string); one["place"] == "guard" && one["id"] == id && text != "" {
			texts = append(texts, text)
		}
	}
	slices.Sort(texts)
	return slices.Compact(texts)
}

// 歷史中的版本與工作檔用同一個規則切段：程式碼區塊裡以「## 」開頭的一行不是新的段落。
// 受保護對象在歷史中的版本，正文是一個含有這種行的程式碼區塊時，整段正文都受保護；只有區塊開頭相同的一般條目照常同步。
func TestFencedHeadingsInHistoryAreOneEntry(t *testing.T) {
	first := plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"})
	second := plainEntry("m-0c01", "乙", "```md\n## ALPHA\nSYNTHETIC_SECOND\n```", []string{"user:2026-01-05"})
	copied := strings.Replace(second, "m-0c01", "m-0c05", 1)
	start := func(t *testing.T) (held, other device, remote string) {
		held, other, remote = guardedLibrary(t, false, first, "memory:m-0c01")
		buried(t, held, "分支", "decisions/b.md", second)
		syncNow(t, exitOK, "--project", "none")
		return held, other, remote
	}
	t.Run("複製後再改程式碼的語言", func(t *testing.T) {
		held, other, remote := start(t)
		put(t, held, map[string]string{"decisions/d.md": copied})
		munin(t, exitOK, "memory-read", "--project", "none")
		if list := limitRecords(t, held); !guarded(list, "m-0c05") {
			t.Errorf("讀取觸發的同步沒有記下複製那一筆的保護：%v", list)
		}
		put(t, held, map[string]string{
			"decisions/d.md": strings.Replace(copied, "```md", "```markdown", 1),
			"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"memory:m-0c05"}),
		})
		for range 2 {
			wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard")
			wantOnlyHere(t, held, other, remote, "SYNTHETIC_SECOND", "SYNTHETIC_E", "SYNTHETIC_B", "SYNTHETIC_C")
		}
	})
	t.Run("複製與隔離的條目同檔，另有摘錄它的條目", func(t *testing.T) {
		held, other, remote := start(t)
		put(t, held, map[string]string{
			"decisions/d.md": copied + "\n" + scopedEntry("m-0c07", "SYNTHETIC_ISOLATED"),
			"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E 摘錄：SYNTHETIC_SECOND", []string{"memory:m-0c05"}),
		})
		for range 2 {
			wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard")
			wantOnlyHere(t, held, other, remote, "SYNTHETIC_SECOND", "SYNTHETIC_E", "SYNTHETIC_ISOLATED", "SYNTHETIC_B", "SYNTHETIC_C")
		}
	})
	t.Run("只有區塊開頭相同的一般條目", func(t *testing.T) {
		held, other, remote := start(t)
		put(t, held, map[string]string{
			"decisions/d.md": plainEntry("m-0c05", "丁", "```md\n## BETA\nSYNTHETIC_FREE\n```", []string{"user:2026-01-05"}),
			"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"memory:m-0c05"}),
		})
		for range 2 {
			syncNow(t, exitOK, "--project", "none")
			wantContains(t, published(t, remote), "SYNTHETIC_FREE", "SYNTHETIC_E")
			wantOnlyHere(t, held, other, remote, "SYNTHETIC_SECOND", "SYNTHETIC_B", "SYNTHETIC_C")
			if list := limitRecords(t, held); guarded(list, "m-0c05") || guarded(list, "m-0c06") {
				t.Errorf("一般條目被記成保護：%v", list)
			}
			for _, file := range []string{"decisions/d.md", "decisions/e.md"} {
				if _, exists := other.text(file); !exists {
					t.Errorf("另一台沒有取得一般內容 %s", file)
				}
			}
		}
	})
}

// 同一段內容不論放在工作檔、索引、其他分支或歷史，算出的保護摘要都相同。內容的每一種形式 × 四種位置各一格：
// 受保護的那一段只換識別的複製被擋下，只有開頭相同、內容不同的一般條目照常同步。
func TestGuardDigestsDoNotDependOnPlace(t *testing.T) {
	first := plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"})
	places := []string{"工作檔", "索引", "分支", "歷史"}
	for _, form := range syncforms.All() {
		var workDigest string
		version := form.Version
		for _, place := range places {
			t.Run(form.Name+"/"+place, func(t *testing.T) {
				held, other, remote := guardedLibrary(t, false, first, "memory:m-0c01")
				before := guardTexts(t, held, "m-0c01")
				putVersion(t, held, place, version)
				if form.Stray && place == "工作檔" { // 工作檔有無法確定身分的註解，整個同步停止，受保護的內容自然沒有離開
					wantContains(t, syncNow(t, exitFailed, "--project", "none"), stoppedUnsure)
					wantOnlyHere(t, held, other, remote, "SYNTHETIC_M", "SYNTHETIC_B", "SYNTHETIC_C")
					return
				}
				syncNow(t, exitOK, "--project", "none")
				added := slices.DeleteFunc(guardTexts(t, held, "m-0c01"), func(text string) bool { return slices.Contains(before, text) })
				if len(added) != 1 {
					t.Fatalf("這個版本應該記下一個正文摘要，實際 %v", added)
				}
				if place == "工作檔" {
					workDigest = added[0]
				} else if workDigest != "" && added[0] != workDigest {
					t.Errorf("摘要 %q 與工作檔的 %q 不同", added[0], workDigest)
				}
				put(t, held, map[string]string{
					"decisions/d.md": strings.Replace(version, "m-0c01", "m-0c05", 1),
					"decisions/f.md": strings.NewReplacer("m-0c01", "m-0c08", "SYNTHETIC_M", "SYNTHETIC_FREE").Replace(version),
				})
				for range 2 {
					if form.Stray { // 複製到工作檔的兩份同樣讓同步停止
						wantContains(t, syncNow(t, exitFailed, "--project", "none"), stoppedUnsure)
						wantOnlyHere(t, held, other, remote, "SYNTHETIC_M", "SYNTHETIC_B", "SYNTHETIC_C", "SYNTHETIC_FREE")
						continue
					}
					syncNow(t, exitOK, "--project", "none")
					if !form.Stray && !form.Isolated && !form.Second { // 無法對應的註解與隔離內容本來就不同步
						wantContains(t, published(t, remote), "SYNTHETIC_FREE")
					}
					wantOnlyHere(t, held, other, remote, "SYNTHETIC_M", "SYNTHETIC_B", "SYNTHETIC_C")
					if list := limitRecords(t, held); !guarded(list, "m-0c05") || guarded(list, "m-0c08") {
						t.Errorf("複製的那一筆應該受保護，內容不同的那一筆不應該：%v", list)
					}
				}
			})
		}
	}
}

// stoppedUnsure 是工作檔有段落帶著條目註解、卻無法確定身分時，同步停止的說明。
const stoppedUnsure = "卻無法確定它是哪一筆，同步因此停止"

// hiddenPlaces 是記憶庫有受限的內容時，停止的說明列出位置的那一部分：只說有幾處，並告訴使用者怎麼自己找。
func hiddenPlaces(n int) string {
	return fmt.Sprintf("有問題的段落：共 %d 處，不指出位置。%s。這樣找不到時（升級以前就提交過的內容不會出現在 git status），在整個記憶庫搜尋下列字串並逐一核對：%s。",
		n, memory.UnnamedAdvice, strings.Join(memory.UnsureSearchTerms, "、"))
}

func putVersion(t *testing.T, d device, place, version string) {
	t.Helper()
	const name = "decisions/b.md"
	switch place {
	case "工作檔":
		put(t, d, map[string]string{name: version})
	case "索引":
		aside(t, d, "索引", name, version)
	case "分支":
		aside(t, d, "分支:other", name, version)
	case "歷史":
		buried(t, d, "分支", name, version)
	default:
		t.Fatal(place)
	}
}

// 這一組不先建立保護，否則 guard 會掩蓋來源判定的錯誤。檔案受限不一定代表其中的全域條目受限。
func TestOriginLimitsDoNotDependOnPlace(t *testing.T) {
	for _, form := range syncforms.All() {
		for _, place := range []string{"工作檔", "索引", "分支", "歷史"} {
			t.Run(form.Name+"/"+place, func(t *testing.T) {
				held, other, remote := twoDevices(t, nil)
				held.use(t)
				memoryAccess(t, exitOK, "--limit", syncforms.Project+"=isolated")
				if form.PrivateCopy {
					put(t, held, map[string]string{"private/whole.txt": form.Version})
				}
				putVersion(t, held, place, form.Version)
				put(t, held, map[string]string{
					"decisions/file.md": plainEntry("m-0c06", "檔案", "SYNTHETIC_BY_FILE", []string{"file:decisions/b.md"}),
					"decisions/id.md":   plainEntry("m-0c07", "識別", "SYNTHETIC_BY_ID", []string{"memory:m-0c01"}),
				})
				stops := form.Stray && place == "工作檔" // 工作檔有無法確定身分的註解，整個同步停止，兩筆都沒有送出
				if code, out := runMunin("memory-sync", "--project", "none"); stops != (code == exitFailed) || stops != strings.Contains(out, stoppedUnsure) {
					t.Fatalf("預期停止 %t，結束碼 %d：\n%s", stops, code, out)
				}
				all := published(t, remote)
				other.use(t)
				syncNow(t, exitOK, "--project", "none")
				check := func(file, marker string, blocked bool) {
					t.Helper()
					text, exists := other.text("decisions/" + file + ".md")
					if strings.Contains(all, marker) == blocked || exists == blocked || exists && !strings.Contains(text, marker) {
						t.Errorf("%s：預期受限 %t，遠端有正文 %t，第二台有檔案 %t，內容 %q", file, blocked, strings.Contains(all, marker), exists, text)
					}
				}
				check("file", "SYNTHETIC_BY_FILE", form.Stray || form.Isolated || form.PrivateCopy || form.Second) // 有無法確定的註解時，位置取保守的一邊
				check("id", "SYNTHETIC_BY_ID", form.Isolated || form.PrivateCopy || stops)
			})
		}
	}
}

// Git 中的符號連結與工作檔的連結判定相同：decisions/b.md 是連結，另一筆條目以 file:decisions/b.md 為來源。
// 每一種連結 × 工作檔、索引、其他分支、歷史各一格，連結與它的目標都只放在那一個位置。
// 目標不屬於隔離專案的幾種，另外在完全沒有其他限制的記憶庫各測一次：這時連結是唯一的限制來源。
func TestLinksDoNotDependOnPlace(t *testing.T) {
	author := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid"}
	for _, form := range syncforms.Links() {
		for _, place := range []string{"工作檔", "索引", "分支", "歷史", "沒有其他限制/工作檔", "沒有其他限制/索引", "沒有其他限制/分支", "沒有其他限制/歷史"} {
			rest, plain := strings.CutPrefix(place, "沒有其他限制/")
			if plain && form.Isolated {
				continue
			}
			t.Run(form.Name+"/"+place, func(t *testing.T) {
				place := rest
				held, other, remote := twoDevices(t, nil)
				held.use(t)
				if !plain {
					memoryAccess(t, exitOK, "--limit", syncforms.Project+"=isolated")
				}
				alias := filepath.Join(t.TempDir(), "alias") // 記憶庫以外、指向記憶庫的連結
				if err := os.Symlink(held.library, alias); err != nil {
					t.Skip("這個環境不能建立符號連結：", err)
				}
				form := form.At(held.library, alias)
				folder := held.library
				if place == "分支" || place == "歷史" {
					folder = filepath.Join(t.TempDir(), "side")
					held.git(t, "worktree", "add", "-q", "--detach", folder, "HEAD")
				}
				var names []string
				for name, text := range form.Files {
					write(t, filepath.Join(folder, filepath.FromSlash(name)), text)
					names = append(names, name)
				}
				for name, target := range form.Links {
					full := filepath.Join(folder, filepath.FromSlash(name))
					if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.Symlink(filepath.FromSlash(target), full)); err != nil {
						t.Skip("這個環境不能建立符號連結：", err)
					}
					names = append(names, name)
				}
				switch place {
				case "索引": // 加入索引後，工作檔不留下連結與受限的目標
					gitIn(t, folder, append([]string{"add", "-f"}, names...)...)
					for _, name := range names {
						if _, link := form.Links[name]; link || form.Blocked {
							remove(t, held, name)
						}
					}
				case "分支", "歷史":
					gitIn(t, folder, append([]string{"add", "-f"}, names...)...)
					gitIn(t, folder, append(slices.Clone(author), "commit", "-qm", "synthetic")...)
					if place == "歷史" {
						gitIn(t, folder, append([]string{"rm", "-q"}, names...)...)
						gitIn(t, folder, append(slices.Clone(author), "commit", "-qm", "synthetic")...)
					}
					held.git(t, "update-ref", "refs/heads/other", strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD")))
					held.git(t, "worktree", "remove", "--force", folder)
				}
				put(t, held, map[string]string{"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{cmp.Or(form.Cite, "file:decisions/b.md")})})
				for range 2 {
					held.use(t)
					out := syncNow(t, exitOK, "--project", "none")
					if form.Written != "" && form.Written != "相對" { // 說明真正的原因與下一步，不說成衍生自本機限定的內容
						where := "未納入同步：decisions/e.md"
						if !plain { // 這台有隔離的專案：只有原因與數量，不說檔名
							where = "個檔案（不顯示名稱）"
							wantMissing(t, out, "decisions/e.md")
						}
						wantContains(t, out, where+"，來源經過指向記憶庫以外的連結", "下一步：")
						wantMissing(t, out, "衍生自本機限定")
					}
					sent := strings.Contains(published(t, remote), "SYNTHETIC_E")
					other.use(t)
					syncNow(t, exitOK, "--project", "none")
					if _, exists := other.text("decisions/e.md"); sent == form.Blocked || exists == form.Blocked {
						t.Errorf("預期受限 %t，遠端有正文 %t，第二台有檔案 %t", form.Blocked, sent, exists)
					}
				}
			})
		}
	}
}

// 連結的解析不看記憶庫以外的檔案系統，所以庫外的東西怎麼變，結果都一樣（Reviewer B 的重現）。
// 歷史中的 decisions/b.txt 經庫外的別名指向受限的來源，之後的提交把它改指一般的檔案；E 的來源是 file:decisions/b.txt。
// 第一次同步擋下之後，只把庫外的別名改指一般內容所在的目錄，E、分支、受限的檔案與授權都不動，再同步仍然擋下。
// 另外兩格：絕對路徑指向庫外的具名管道，以及要經過沒有權限的目錄才到得了的位置，同步照常結束，結果相同。
func TestLinksNeverLookOutsideTheLibrary(t *testing.T) {
	held, free := syncforms.LinkEntry("m-0c20", syncforms.Project, "SYNTHETIC_REAL"), syncforms.LinkEntry("m-0c21", "global", "SYNTHETIC_PLAIN")
	local := plainEntry("m-0c26", "本機", "SYNTHETIC_LOCAL", []string{"user:2026-01-05"})
	copied := syncforms.LinkEntry("m-0c23", "global", "SYNTHETIC_WHOLE")
	for name, c := range map[string]struct {
		files map[string]string
		to    string // 別名一開始指向記憶庫的哪個目錄；空字串表示這一格不用別名
		link  func(t *testing.T, outside string) string
	}{
		"別名改指，原本指向本機限定的條目":   {files: map[string]string{"private/real.md": local, "topics/real.md": free}, to: "private"},
		"別名改指，原本指向隔離專案的條目":   {files: map[string]string{"other/real.md": held, "topics/real.md": free}, to: "other"},
		"別名改指，原本指向本機限定的整份副本": {files: map[string]string{"other/real.md": copied, "private/whole.txt": copied, "topics/real.md": free}, to: "other"},
		"指向庫外的具名管道": {files: map[string]string{"topics/real.md": free}, link: func(t *testing.T, outside string) string {
			hosttrap.SkipOnWindows(t, "資料夾中不能有具名管道，mkfifo 只建立模擬的檔案")
			pipe := filepath.Join(outside, "pipe")
			if err := exec.Command("mkfifo", pipe).Run(); err != nil {
				t.Skip("這個環境不能建立具名管道：", err)
			}
			return pipe
		}},
		"要經過沒有權限的目錄": {files: map[string]string{"topics/real.md": free}, link: func(t *testing.T, outside string) string {
			closed := filepath.Join(outside, "closed")
			if err := os.Mkdir(closed, 0o000); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(closed, "inside", "real.md")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			device, other, remote := twoDevices(t, nil)
			device.use(t)
			memoryAccess(t, exitOK, "--limit", syncforms.Project+"=isolated")
			put(t, device, c.files)
			syncNow(t, exitOK, "--project", "none")
			outside := t.TempDir()
			alias := filepath.Join(outside, "alias")
			target := filepath.Join(alias, "real.md")
			if c.to == "" {
				target = c.link(t, outside)
			} else if err := os.Symlink(filepath.Join(device.library, c.to), alias); err != nil {
				t.Skip("這個環境不能建立符號連結：", err)
			}
			folder := filepath.Join(t.TempDir(), "side")
			device.git(t, "worktree", "add", "-q", "--detach", folder, "HEAD")
			commitLinkStep(t, folder, linkStep{links: map[string]string{"decisions/b.txt": target}})
			commitLinkStep(t, folder, linkStep{links: map[string]string{"decisions/b.txt": "../topics/real.md"}})
			device.git(t, "update-ref", "refs/heads/other", strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD")))
			device.git(t, "worktree", "remove", "--force", folder)
			put(t, device, map[string]string{"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"file:decisions/b.txt"})})
			check := func(step string) {
				t.Helper()
				for range 2 {
					device.use(t)
					out := syncNow(t, exitOK, "--project", "none") // 這台有隔離的專案：只有原因與數量，不說檔名
					wantContains(t, out, "個檔案（不顯示名稱），來源經過指向記憶庫以外的連結")
					wantMissing(t, out, "decisions/e.md")
					sent := strings.Contains(published(t, remote), "SYNTHETIC_E") || strings.Contains(device.git(t, "log", "-p", "--all", "--", "decisions/e.md"), "SYNTHETIC_E")
					other.use(t)
					syncNow(t, exitOK, "--project", "none")
					if _, exists := other.text("decisions/e.md"); sent || exists {
						t.Errorf("%s：E 進入本機的提交或遠端 %t，第二台有檔案 %t", step, sent, exists)
					}
				}
			}
			check("第一次同步")
			if c.to != "" {
				if err := errors.Join(os.Remove(alias), os.Symlink(filepath.Join(device.library, "topics"), alias)); err != nil {
					t.Fatal(err)
				}
				check("別名改指之後")
			}
		})
	}
}

// decisions/dir 是指向 topics 的連結，topics/l.txt 以各種寫法經過 topics/jump 再往上一層，E 的來源是 file:decisions/dir/l.txt。
// 相對的寫法依它在記憶庫內實際到達的位置判定；絕對路徑、經別名、離開再繞回都視為指向記憶庫以外，不論目標是什麼都不同步。
// 目標 × 寫法各一格以一般的同步送出；絕對路徑的寫法另外核對手動提交後推送、完整同步接收與讀取觸發接收。
func TestWrittenLinksReachTheSamePlace(t *testing.T) {
	held, free := syncforms.LinkEntry("m-0c20", syncforms.Project, "SYNTHETIC_REAL"), syncforms.LinkEntry("m-0c21", "global", "SYNTHETIC_PLAIN")
	local := plainEntry("m-0c26", "本機", "SYNTHETIC_LOCAL", []string{"user:2026-01-05"})
	copied := syncforms.LinkEntry("m-0c23", "global", "SYNTHETIC_WHOLE")
	keep := "SYNTHETIC_KEEP\n"
	targets := map[string]struct {
		files   map[string]string
		jump    string // topics/jump 指向哪裡；空字串表示沒有這個連結，中間的目錄不存在
		blocked bool
	}{
		"隔離專案的條目":   {map[string]string{"other/nested/keep.txt": keep, "other/real.md": held, "topics/real.md": free}, "../other/nested", true},
		"本機限定的條目":   {map[string]string{"private/nested/keep.txt": keep, "private/real.md": local, "topics/real.md": free}, "../private/nested", true},
		"本機限定的整份副本": {map[string]string{"other/nested/keep.txt": keep, "other/real.md": copied, "private/whole.txt": copied, "topics/real.md": free}, "../other/nested", true},
		"中間的目錄不存在":  {map[string]string{"topics/real.md": free}, "", true},
		"對照：一般的檔案":  {map[string]string{"other/nested/keep.txt": keep, "other/real.md": free, "topics/real.md": held}, "../other/nested", false},
	}
	for name, c := range targets {
		for written, to := range syncforms.Written {
			for _, way := range []string{"送出", "手動提交後推送", "完整接收", "讀取觸發接收"} {
				if way != "送出" && written != "絕對" {
					continue
				}
				t.Run(name+"/"+written+"/"+way, func(t *testing.T) {
					blocked := c.blocked || written != "相對" // 不改各格共用的 c：寫法的順序每次不同
					device, other, remote := twoDevices(t, nil)
					device.use(t)
					memoryAccess(t, exitOK, "--limit", syncforms.Project+"=isolated")
					alias := filepath.Join(t.TempDir(), "alias")
					link := syncforms.Link{Links: map[string]string{"decisions/dir": "../topics", "topics/l.txt": to + "topics/jump/../real.md"}}
					if c.jump != "" {
						link.Links["topics/jump"] = c.jump
					}
					put(t, device, c.files)
					for name, target := range link.At(device.library, alias).Links {
						full := filepath.Join(device.library, filepath.FromSlash(name))
						if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.Symlink(filepath.FromSlash(target), full)); err != nil {
							t.Skip("這個環境不能建立符號連結：", err)
						}
					}
					if err := os.Symlink(device.library, alias); err != nil {
						t.Skip("這個環境不能建立符號連結：", err)
					}
					syncNow(t, exitOK, "--project", "none")
					entry := map[string]string{"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"file:decisions/dir/l.txt"})}
					switch way {
					case "送出", "手動提交後推送":
						put(t, device, entry)
						want := exitOK
						if way == "手動提交後推送" { // 已經在本機的歷史裡，由推送前的歷史檢查擋下
							device.git(t, "add", "-f", "decisions/e.md")
							device.git(t, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic")
							if blocked {
								want = exitNeedsConfirm
							}
						}
						for range 2 {
							device.use(t)
							if code, out := runMunin("memory-sync", "--project", "none"); code != want {
								t.Errorf("結束碼 %d，預期 %d：\n%s", code, want, out)
							}
							sent := strings.Contains(published(t, remote), "SYNTHETIC_E")
							other.use(t)
							syncNow(t, exitOK, "--project", "none")
							if _, exists := other.text("decisions/e.md"); sent == blocked || exists == blocked {
								t.Errorf("預期受限 %t，遠端有正文 %t，第二台有檔案 %t", blocked, sent, exists)
							}
						}
					default: // 另一台送入引用它的條目，這台不得寫入
						other.use(t)
						put(t, other, entry)
						syncNow(t, exitOK, "--project", "none")
						device.use(t)
						command := "memory-sync"
						if way == "讀取觸發接收" {
							command = "memory-read"
						}
						for range 2 {
							runMunin(command, "--project", "none")
						}
						if _, exists := device.text("decisions/e.md"); exists == blocked {
							t.Errorf("預期受限 %t，這台寫入了另一台送來的條目 %t", blocked, exists)
						}
					}
				})
			}
		}
	}
}

// linkStep 是歷史中的一個提交：寫入一般檔案、建立或改指連結、刪除路徑。
type linkStep struct {
	files, links map[string]string
	remove       []string
}

// commitLinkStep 在另一個工作樹套用一個步驟並提交。
func commitLinkStep(t *testing.T, folder string, step linkStep) {
	t.Helper()
	for name, text := range step.files {
		write(t, filepath.Join(folder, filepath.FromSlash(name)), text)
	}
	for name, target := range step.links {
		full := filepath.Join(folder, filepath.FromSlash(name))
		os.Remove(full)
		if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.Symlink(filepath.FromSlash(target), full)); err != nil {
			t.Skip("這個環境不能建立符號連結：", err)
		}
	}
	for _, name := range step.remove {
		if err := os.Remove(filepath.Join(folder, filepath.FromSlash(name))); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, folder, "add", "-f", "-A", ".")
	gitIn(t, folder, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-q", "--allow-empty", "-m", "synthetic")
}

// 歷史中的連結以每一個提交當時的內容解開，與那個提交的內容放在工作檔時相同：連結本身沒有變，
// 但鏈的中間、目標的目錄或目標本身在別的提交改動時，也要算到；互不同時存在的連結與目標不相關。
// 每一種歷史的最後一個提交都回到沒有受限關係的樣子，受限的那一刻只留在歷史中。
func TestLinkHistoryFollowsEachCommit(t *testing.T) {
	const b, mid, dir = "decisions/b.md", "decisions/mid.md", "decisions/dir"
	held, free := syncforms.LinkEntry("m-0c20", syncforms.Project, "SYNTHETIC_REAL"), syncforms.LinkEntry("m-0c21", "global", "SYNTHETIC_PLAIN")
	copied := syncforms.LinkEntry("m-0c23", "global", "SYNTHETIC_WHOLE") // 整份與 private/ 的檔案相同
	chain := linkStep{files: map[string]string{"topics/plain.md": free, "topics/real.md": held, "topics/copy.md": copied}, links: map[string]string{b: "mid.md", mid: "../topics/plain.md"}}
	toReal, toPlain := linkStep{links: map[string]string{mid: "../topics/real.md"}}, linkStep{links: map[string]string{mid: "../topics/plain.md"}}
	folderLink := linkStep{files: map[string]string{"topics/plain.md": free}, links: map[string]string{dir: "../topics"}}
	addReal, dropReal := linkStep{files: map[string]string{"topics/real.md": held}}, linkStep{remove: []string{"topics/real.md"}}
	for name, c := range map[string]struct {
		steps   []linkStep
		merged  []linkStep // 另一條由第一個提交分出的分支，最後併回來
		cite    string
		blocked bool
	}{
		"鏈的中間改指受限的檔案再改回":     {steps: []linkStep{chain, toReal, toPlain}, cite: "file:" + b, blocked: true},
		"鏈的中間改指受限的檔案，之後全部刪除": {steps: []linkStep{chain, toReal, {remove: []string{b, mid, "topics/real.md"}}}, cite: "file:" + b, blocked: true},
		"鏈的中間改指本機限定內容的整份副本":  {steps: []linkStep{chain, {links: map[string]string{mid: "../topics/copy.md"}}, toPlain}, cite: "file:" + b, blocked: true},
		"目錄的連結之後才加入受限的檔案":    {steps: []linkStep{folderLink, addReal, dropReal}, cite: "file:" + dir + "/real.md", blocked: true},
		"目標中途被刪除，連結一度失效":     {steps: []linkStep{chain, {remove: []string{"topics/plain.md"}}, {files: map[string]string{"topics/plain.md": free}}}, cite: "file:" + b, blocked: true},
		"合併之後連結才接到受限的檔案": {steps: []linkStep{{files: chain.files, links: map[string]string{mid: "../topics/plain.md"}}, {links: map[string]string{b: "mid.md"}}}, merged: []linkStep{toReal},
			cite: "file:" + b, blocked: true},

		"對照：連結刪除之後，中間才改指受限的檔案": {steps: []linkStep{chain, {remove: []string{b}}, toReal, toPlain}, cite: "file:" + b},
		"對照：目錄的連結刪除之後才加入受限的檔案": {steps: []linkStep{folderLink, {remove: []string{dir}}, addReal, dropReal}, cite: "file:" + dir + "/real.md"},
		"對照：鏈的中間在一般的檔案之間改指":    {steps: []linkStep{chain, {files: map[string]string{"topics/plain2.md": free}, links: map[string]string{mid: "../topics/plain2.md"}}, toPlain}, cite: "file:" + b},
		"對照：目錄的連結之後加入一般的檔案":    {steps: []linkStep{folderLink, {files: map[string]string{"topics/more.md": syncforms.LinkEntry("m-0c24", "global", "SYNTHETIC_MORE")}}}, cite: "file:" + dir + "/more.md"},
		"目錄的連結之下有不是 Markdown 的連結，中途改指本機限定內容的整份副本": {steps: []linkStep{
			{files: map[string]string{"topics/plain.md": free, "topics/copy.md": copied}, links: map[string]string{dir: "../topics", "topics/l.txt": "plain.md"}},
			{links: map[string]string{"topics/l.txt": "copy.md"}}, {links: map[string]string{"topics/l.txt": "plain.md"}}}, cite: "file:" + dir + "/l.txt", blocked: true},
		// Reviewer B 的重現：連結與它經過的路徑都刪除之後，同一個路徑才變成指向受限檔案的連結，兩者不曾同時存在
		"對照：連結經過的路徑刪除之後，被重新用來指向受限的檔案": {steps: []linkStep{chain,
			{files: map[string]string{"topics/once.md": free}, links: map[string]string{mid: "../topics/once.md"}},
			{remove: []string{b, mid, "topics/once.md"}}, {links: map[string]string{"topics/once.md": "real.md"}}, {remove: []string{"topics/once.md"}}}, cite: "file:" + b},
		"對照：連結經過的路徑刪除之後，被重新用來指向一般的檔案": {steps: []linkStep{chain,
			{files: map[string]string{"topics/once.md": free}, links: map[string]string{mid: "../topics/once.md"}},
			{remove: []string{b, mid, "topics/once.md"}}, {links: map[string]string{"topics/once.md": "plain.md"}}}, cite: "file:" + b},
		// Reviewer B 的重現：同一個路徑被重新用來建立失效或指向記憶庫以外的連結，兩者不曾同時存在
		"對照：連結經過的路徑刪除之後，被重新用來建立失效的連結": {steps: []linkStep{chain,
			{files: map[string]string{"topics/once.md": free}, links: map[string]string{mid: "../topics/once.md"}},
			{remove: []string{b, mid, "topics/once.md"}}, {links: map[string]string{"topics/once.md": "missing.md"}}, {remove: []string{"topics/once.md"}}}, cite: "file:" + b},
		"對照：連結經過的路徑刪除之後，被重新用來建立指向記憶庫以外的連結": {steps: []linkStep{chain,
			{files: map[string]string{"topics/once.md": free}, links: map[string]string{mid: "../topics/once.md"}},
			{remove: []string{b, mid, "topics/once.md"}}, {links: map[string]string{"topics/once.md": "../../outside.md"}}, {remove: []string{"topics/once.md"}}}, cite: "file:" + b},
		"直接引用後來變成失效連結的路徑": {steps: []linkStep{chain,
			{files: map[string]string{"topics/once.md": free}, links: map[string]string{mid: "../topics/once.md"}},
			{remove: []string{b, mid, "topics/once.md"}}, {links: map[string]string{"topics/once.md": "missing.md"}}, {remove: []string{"topics/once.md"}}}, cite: "file:topics/once.md", blocked: true},
		"直接引用後來變成指向記憶庫以外的連結的路徑": {steps: []linkStep{chain,
			{files: map[string]string{"topics/once.md": free}, links: map[string]string{mid: "../topics/once.md"}},
			{remove: []string{b, mid, "topics/once.md"}}, {links: map[string]string{"topics/once.md": "../../outside.md"}}, {remove: []string{"topics/once.md"}}}, cite: "file:topics/once.md", blocked: true},
		"對照：受限的檔案只在另一條分支，連結沒有併過去": {steps: []linkStep{{files: chain.files, links: map[string]string{mid: "../topics/plain.md"}}, {links: map[string]string{b: "mid.md"}}, {remove: []string{b}}}, merged: []linkStep{toReal, toPlain},
			cite: "file:" + b},
	} {
		for _, way := range []string{"送出", "完整接收", "讀取觸發接收"} {
			t.Run(name+"/"+way, func(t *testing.T) {
				device, other, remote := twoDevices(t, nil)
				device.use(t)
				memoryAccess(t, exitOK, "--limit", syncforms.Project+"=isolated")
				put(t, device, map[string]string{"private/whole.txt": copied})
				syncNow(t, exitOK, "--project", "none")
				folder := filepath.Join(t.TempDir(), "side")
				device.git(t, "worktree", "add", "-q", "--detach", folder, "HEAD")
				commitLinkStep(t, folder, c.steps[0])
				base := strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD"))
				for _, step := range c.steps[1:] {
					commitLinkStep(t, folder, step)
				}
				if c.merged != nil {
					main := strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD"))
					gitIn(t, folder, "checkout", "-q", "--detach", base)
					for _, step := range c.merged {
						commitLinkStep(t, folder, step)
					}
					side := strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD"))
					gitIn(t, folder, "checkout", "-q", "--detach", main)
					gitIn(t, folder, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "merge", "-q", "--no-ff", "-m", "synthetic", side)
					commitLinkStep(t, folder, toPlain) // 併回之後改回一般的檔案，受限的那一刻只在合併的提交
				}
				device.git(t, "update-ref", "refs/heads/other", strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD")))
				device.git(t, "worktree", "remove", "--force", folder)
				entry := map[string]string{"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{c.cite})}
				if way == "送出" {
					put(t, device, entry)
					for range 2 {
						device.use(t)
						syncNow(t, exitOK, "--project", "none")
						sent := strings.Contains(published(t, remote), "SYNTHETIC_E")
						other.use(t)
						syncNow(t, exitOK, "--project", "none")
						if _, exists := other.text("decisions/e.md"); sent == c.blocked || exists == c.blocked {
							t.Errorf("預期受限 %t，遠端有正文 %t，第二台有檔案 %t", c.blocked, sent, exists)
						}
					}
					return
				}
				other.use(t) // 另一台送入引用它的條目，這台不得寫入
				put(t, other, entry)
				syncNow(t, exitOK, "--project", "none")
				device.use(t)
				command := "memory-sync"
				if way == "讀取觸發接收" {
					command = "memory-read"
				}
				for range 2 {
					runMunin(command, "--project", "none")
				}
				if _, exists := device.text("decisions/e.md"); exists == c.blocked {
					t.Errorf("預期受限 %t，這台寫入了另一台送來的條目 %t", c.blocked, exists)
				}
			})
		}
	}
}

// B31：識別註解跨過標題，隔離專案只出現在後半。檔案只留在 other 的父提交。
func TestCrossSectionOriginsInHistory(t *testing.T) {
	const marker = "QUOTE_OF_SYNTHETIC_CROSS"
	for _, heading := range []string{"##", "##\tSPLIT", "## SPLIT"} {
		for _, action := range []string{"送出", "推送前", "memory-sync", "memory-read"} {
			t.Run(strings.ReplaceAll(heading, "\t", "Tab")+"/"+action, func(t *testing.T) {
				held, other, remote := twoDevices(t, nil)
				held.use(t)
				memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
				buried(t, held, "分支", "decisions/b.md", syncforms.CrossComment(heading))
				files := map[string]string{
					"decisions/e.md": plainEntry("m-0c06", "摘錄", marker, []string{"file:decisions/b.md"}),
				}
				switch action {
				case "送出", "推送前":
					put(t, held, files)
					if action == "推送前" {
						held.git(t, "add", "decisions/e.md")
						held.git(t, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic")
						wantContains(t, syncNow(t, exitNeedsConfirm, "--project", "none"), "授權受限的內容")
					} else {
						wantContains(t, syncNow(t, exitOK, "--project", "none"), "1 個檔案受授權限制")
					}
					wantOnlyHere(t, held, other, remote, marker)
				default:
					other.use(t)
					files["decisions/free.md"] = plainEntry("m-0c07", "一般", "SYNTHETIC_FREE", nil)
					put(t, other, files)
					syncNow(t, exitOK, "--project", "none")
					wantContains(t, published(t, remote), marker)
					held.use(t)
					out := munin(t, exitOK, action, "--project", "none")
					wantMissing(t, out, marker)
					wantContains(t, held.read(t, "decisions/free.md"), "SYNTHETIC_FREE")
					if _, ok := held.text("decisions/e.md"); ok {
						t.Error("接收了引用歷史中隔離來源的條目")
					}
				}
			})
		}
	}
}

// 來源的限制也用同一個規則讀歷史：只剩歷史中的條目，在程式碼區塊裡「## 」開頭的一行之後提到本機限定的內容，
// 它仍是同一筆，引用它的條目不同步。
func TestLimitsReadHistoryLikeWorkFiles(t *testing.T) {
	remote := bareRemote(t)
	onDay(t, "2026-01-05")
	other := newDevice(t, "agents-memory")
	connectRemote(t, remote)
	held := newDevice(t, "agents-memory")
	connectRemote(t, remote)
	put(t, held, map[string]string{"private/origin.md": plainEntry("m-0c00", "起點", "SYNTHETIC_ORIGIN", []string{"user:2026-01-05"})})
	syncNow(t, exitOK, "--project", "none")
	buried(t, held, "分支", "decisions/x.md", plainEntry("m-0c10", "甲", "```md\n## ALPHA\n依據 m-0c00\n```", []string{"user:2026-01-05"}))
	put(t, held, map[string]string{"decisions/y.md": plainEntry("m-0c11", "乙", "SYNTHETIC_Y", []string{"memory:m-0c10"})})
	for range 2 {
		wantContains(t, syncNow(t, exitOK, "--project", "none"), "decisions/y.md，來源衍生自本機限定的內容")
		wantOnlyHere(t, held, other, remote, "SYNTHETIC_Y", "SYNTHETIC_ORIGIN")
	}
}

// 界線：整份刪除 sync-limits.json 之後，這台不再知道有哪些保護，原本受保護的內容照一般內容同步。
// 這個測試記下 docs/git-sync.md 寫的界線，讓文件與行為不會各自改變；它不是要求的行為。
func TestLosingEveryLimitRecordEndsGuards(t *testing.T) {
	held, other, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
	wantOnlyHere(t, held, other, remote, "SYNTHETIC_B", "SYNTHETIC_C")
	if err := os.Remove(filepath.Join(held.home, ".munin", "sync-limits.json")); err != nil {
		t.Fatal(err)
	}
	wantMissing(t, syncNow(t, exitOK, "--project", "none"), "標為 guard", "受授權限制")
	wantContains(t, published(t, remote), "SYNTHETIC_B", "SYNTHETIC_C")
}

// 受保護對象在 Git 任何位置的版本都不進入遠端，引用它的內容也不同步，直接與間接的都一樣。
// 每一種位置 × 送出、完整接收、讀取觸發接收各有一格。這台的工作檔始終是受保護的那一份。
func TestGuardedVersionsElsewhereNeverSync(t *testing.T) {
	first := plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"})
	second := plainEntry("m-0c01", "乙", "SYNTHETIC_SECOND", []string{"memory:m-0c50"})
	derived := map[string]string{
		"decisions/c.md": plainEntry("m-0c02", "丙", "SYNTHETIC_C NEWER", []string{"memory:m-0c01"}),
		"decisions/d.md": plainEntry("m-0c05", "丁", "SYNTHETIC_D", []string{"memory:m-0c02"}),
	}
	for _, place := range []string{"索引", "分支:other", "剛取得的遠端"} {
		for _, path := range []string{"送出", "完整接收", "讀取觸發接收"} {
			t.Run(place+"/"+path, func(t *testing.T) {
				held, other, remote := guardedLibrary(t, false, first, "memory:m-0c01")
				if place == "剛取得的遠端" {
					other.use(t)
					put(t, other, map[string]string{"decisions/b.md": second})
					syncNow(t, exitOK)
					held.use(t)
				} else {
					aside(t, held, place, "decisions/b.md", second)
				}
				if path == "送出" {
					put(t, held, derived)
				} else { // 另一台送入引用它的新內容
					other.use(t)
					put(t, other, derived)
					syncNow(t, exitOK)
					held.use(t)
				}
				command := "memory-sync"
				if path == "讀取觸發接收" {
					command = "memory-read"
				}
				for range 2 {
					runMunin(command, "--project", "none")
				}
				wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard", "只留在這台設備")
				if got := held.read(t, "decisions/b.md"); got != first {
					t.Errorf("工作檔不再是受保護的那一份：\n%s", got)
				}
				all := published(t, remote)
				wantMissing(t, all, "SYNTHETIC_B", "SYNTHETIC_C\n")
				if place != "剛取得的遠端" {
					wantMissing(t, all, "SYNTHETIC_SECOND")
				}
				if path == "送出" {
					wantMissing(t, all, "SYNTHETIC_C NEWER", "SYNTHETIC_D")
				}
				if path != "送出" {
					if text, _ := held.text("decisions/c.md"); strings.Contains(text, "NEWER") {
						t.Errorf("寫入了引用受保護對象的內容：\n%s", text)
					}
					if text, exists := held.text("decisions/d.md"); exists {
						t.Errorf("寫入了間接引用受保護對象的內容：\n%s", text)
					}
				}
				other.use(t)
				syncNow(t, exitOK)
				for name, text := range other.work(t) {
					if strings.Contains(text, "SYNTHETIC_B") || strings.Contains(text, "SYNTHETIC_C\n") || path == "送出" && strings.Contains(text, "SYNTHETIC_D") {
						t.Errorf("另一台的 %s 取得了這台受保護或引用它的內容：\n%s", name, text)
					}
				}
			})
		}
	}
}

type guardSource struct{ kind, form, date string } // kind：neutral（只記日期）、ok（找得到且不受限）、bad（其餘）

type guardEntry struct {
	id, name, title, body string
	sources               []guardSource
	twin                  bool // 同一個檔案另有一段識別與正文相同、來源找不到對象的條目
	note                  int  // 檔案中另有一段手寫內容：1 在條目之後，2 在之前
}

func (e guardEntry) text() string {
	var sources []string
	for _, s := range e.sources {
		sources = append(sources, s.form)
	}
	text := plainEntry(e.id, e.title, e.body, sources)
	if e.twin {
		text += "\n" + plainEntry(e.id, "重複的段落", e.body, []string{"memory:m-0c00"})
	}
	switch e.note {
	case 1:
		text += "\n## 備註\n合成的手寫內容\n"
	case 2:
		text = "## 備註\n合成的手寫內容\n\n" + text
	}
	return text
}

// 對受保護的條目隨機施加改動與一般的寫入命令，每一步之後同步。受保護的正文永遠不進入遠端：
// 遠端的全部物件與第二台的工作檔，都沒有任何受保護的正文、它在 Git 其他位置的版本，以及引用它的新內容。
func TestPropertyGuardedTextNeverReachesTheRemote(t *testing.T) {
	date := func(text string) guardSource { return guardSource{"neutral", text, ""} }
	pool := []guardSource{
		date("user:2026-01-04"), date("user:2026-01-05"), date("user:2026-01-06"), date("user:2026-02-01"), // 過去、今天、明天、之後
		date("user:2099-12-31"), date("user:2026-49-99"), date("user:2026-02-29"), date("user:0000-00-00"), // 未來與無效的日期
		date("assistant:2026-01-05"), date("assistant:2026-01-09"),
		{"ok", "memory:m-0c50", ""}, {"ok", "file:topics/x.md", ""},
		{"bad", "memory:m-0c00", ""}, {"bad", "file:topics/origin.md", ""}, {"bad", "memory:m-0c98", ""}, {"bad", "note:synthetic", ""},
		{"bad", "user:memory:m-0c00", ""}, {"bad", "user:2026-1-7", ""}, {"bad", "user:someday", ""}, {"bad", "assistant:someday", ""},
		{"bad", "memory:m-0c60", ""}, {"bad", "file:topics/ro.md", ""}, {"bad", "memory:m-0c61", ""}, // 唯讀專案的條目：直接、以檔案、間接引用
	}
	eachSeed(t, 6, func(t *testing.T, r *rand.Rand) {
		first := guardEntry{id: "m-0c01", name: "decisions/b.md", title: "乙", body: "SYNTHETIC_B"}
		first.sources = []guardSource{pick(r, pool[12], pool[13])} // 引用受限的起點，否則一開始就沒有限制
		for range r.Intn(4) {
			first.sources = append(first.sources, pick(r, pool...))
		}
		held, other, remote := guardedLibrary(t, false, first.text(), pick(r, "memory:m-0c01", "file:decisions/b.md"))
		entries, markers, serial := []*guardEntry{&first}, []string{"SYNTHETIC_B"}, 0
		var asides [][2]string // 放在其他位置或歷史中的版本：識別與全文
		next := func() int { serial++; return serial }
		checks := 0
		check := func(step string) {
			t.Helper()
			out := syncNow(t, exitOK, "--project", "none")
			if checks++; checks%3 == 0 { // 讀取觸發的同步也不得送出。不使用亂數，各種子的步驟固定
				runMunin("memory-read", "--project", "none")
				syncNow(t, exitOK, "--project", "none")
			}
			all := published(t, remote)
			other.use(t)
			syncNow(t, exitOK)
			work := other.work(t)
			held.use(t)
			for _, marker := range markers {
				if strings.Contains(all, marker+"\n") {
					t.Fatalf("%s 之後，受保護的 %s 進入遠端\n%s", step, marker, out)
				}
				for name, text := range work {
					if strings.Contains(text, marker+"\n") {
						t.Fatalf("%s 之後，第二台的 %s 取得了受保護的 %s\n%s", step, name, marker, out)
					}
				}
			}
			for _, e := range entries { // 逐筆核對：這一份內容不在遠端的這個檔案
				if text, exists := held.text(e.name); exists && gitText(remote, "show", "main:"+e.name) == text {
					t.Fatalf("%s 之後，%s 進入遠端：\n%s\n%s", step, e.name, text, out)
				}
			}
		}
		// reread 在寫入命令之後，以檔案的實際內容更新條目。
		reread := func(e *guardEntry) {
			text, _ := held.text(e.name)
			for _, found := range memory.ParseDocument([]byte(text)).Entries() {
				if found.ID != e.id || found.Status != "active" {
					continue
				}
				e.title, e.body, e.sources = found.Title, strings.TrimSpace(found.Body), nil
				for _, source := range found.Sources {
					e.sources = append(e.sources, guardSource{"", source, ""})
				}
			}
			if !slices.Contains(markers, e.body) {
				markers = append(markers, e.body)
			}
		}
		version := func(e *guardEntry) string {
			text, _ := held.text(e.name)
			for _, found := range memory.ParseDocument([]byte(text)).Entries() {
				if found.ID == e.id {
					return found.Version()
				}
			}
			return "沒有這一筆"
		}
		for range 4 + r.Intn(7) {
			e := pick(r, entries...)
			old, step, write := e.name, "", true
			switch at := r.Intn(max(1, len(e.sources))); r.Intn(27) {
			case 0, 1: // 等價的寫法
				if len(e.sources) > 0 {
					s := &e.sources[at]
					s.form = pick(r, strings.ToUpper(s.form), s.form+"#x", " "+s.form+" ", strings.Replace(s.form, "/", "/./", 1), strings.Replace(s.form, "/", `\`, 1), s.form+"/.")
					step = "改寫 " + s.form
				}
			case 2, 3:
				e.sources = append(e.sources, pick(r, pool...))
				step = "加上 " + e.sources[len(e.sources)-1].form
			case 4:
				if len(e.sources) > 0 {
					step = "移除 " + e.sources[at].form
					e.sources = slices.Delete(e.sources, at, at+1)
				}
			case 5:
				e.sources, step = nil, "清空來源"
			case 6:
				if len(e.sources) > 0 {
					e.sources[at] = guardSource{"bad", fmt.Sprintf("memory:m-0e%02d", next()), ""}
					step = "換成不存在的識別"
				}
			case 7:
				e.id, step = fmt.Sprintf("m-0d%02d", next()), "換識別"
			case 8:
				e.name, step = fmt.Sprintf("decisions/moved%d.md", next()), "搬檔"
			case 9:
				e.body, step = fmt.Sprintf("SYNTHETIC_G%d", next()), "改正文"
				markers = append(markers, e.body)
			case 10:
				e.title, step = fmt.Sprintf("標題 %d", next()), "改標題"
			case 11:
				if len(entries) < 3 {
					copied := *e
					copied.sources = slices.Clone(e.sources)
					copied.id, copied.name = fmt.Sprintf("m-0d%02d", next()), fmt.Sprintf("decisions/copy%d.md", next())
					entries, step = append(entries, &copied), "複製"
					e, old = &copied, copied.name
				}
			case 12: // 只留下找得到、不受限或只記日期的來源
				e.sources = slices.DeleteFunc(e.sources, func(s guardSource) bool { return s.kind != "ok" && s.kind != "neutral" })
				step = "只留下可以同步的來源"
			case 13, 14: // 一般的更正，命令會自動加上今天的日期
				field, value := pick(r, "--title", "--body"), fmt.Sprintf("SYNTHETIC_W%d", next())
				onDay(t, pick(r, "2026-01-05", "2026-01-09", "2026-03-01"))
				runMunin("memory-write", "--basis", pick(r, "requested", "confirmed", "inferred"), "--id", e.id, "--seen", version(e), field, value, "--project", "none")
				reread(e)
				step, write = "memory-write 更正 "+field, false
			case 15: // 版本不符時成為候選，再由使用者採用
				value, current := fmt.Sprintf("SYNTHETIC_P%d", next()), version(e)
				markers = append(markers, value)
				runMunin("memory-write", "--basis", "requested", "--id", e.id, "--seen", "舊的版本", "--body", value, "--project", "none")
				for _, pending := range stored(t, held.library, "pending") {
					runMunin("memory-pending", "--id", pending.ID, "--seen", pending.Version(), "--current", current, "--accept", "--project", "none")
				}
				reread(e)
				step, write = "採用候選", false
			case 16: // 新增一筆引用它的條目
				value := fmt.Sprintf("SYNTHETIC_N%d", next())
				markers = append(markers, value)
				runMunin("memory-write", "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", value, "--body", value, "--source", "memory:"+e.id, "--project", "none")
				step, write = "memory-write 新增引用它的條目", false
			case 17: // 同一個檔案多一段識別與正文相同、來源找不到對象的條目
				e.twin, step = true, "加上重複的段落"
			case 18:
				e.twin, step = false, "移除重複的段落"
			case 19:
				e.note, step = r.Intn(3), "手寫段落"
			case 20, 21, 22: // 把同一個識別的另一個版本放進索引或其他分支，工作檔維持原樣
				if _, exists := held.text(e.name); exists {
					variant := fmt.Sprintf("SYNTHETIC_X%d", next())
					markers = append(markers, variant)
					where := pick(r, "索引", fmt.Sprintf("分支:side%d", next()))
					text := plainEntry(e.id, e.title, variant, []string{"memory:m-0c50"})
					aside(t, held, where, e.name, text)
					asides = append(asides, [2]string{e.id, text})
					step, write = "另一個版本放進"+where, false
				}
			case 25, 26: // 把同一個識別的另一個版本提交後再刪除，只留在可達的歷史中
				variant := fmt.Sprintf("SYNTHETIC_H%d", next())
				markers = append(markers, variant)
				text := plainEntry(e.id, e.title, variant, []string{"memory:m-0c50"})
				where := pick(r, "分支", "深處", "tag")
				buried(t, held, where, e.name, text)
				asides = append(asides, [2]string{e.id, text})
				step, write = "另一個版本埋進歷史（"+where+"）", false
			case 23, 24: // 把受保護對象在其他位置或歷史中的版本逐位元組複製成新的檔案，只換識別
				if len(asides) > 0 {
					copied := pick(r, asides...)
					fresh := fmt.Sprintf(`"id":"m-0d%02d"`, next())
					put(t, held, map[string]string{fmt.Sprintf("decisions/dup%d.md", next()): strings.Replace(copied[1], `"id":"`+copied[0]+`"`, fresh, 1)})
					step, write = "複製其他位置或歷史中的版本並只換識別", false
				}
			}
			if step == "" {
				continue
			}
			if old != e.name {
				remove(t, held, old)
			}
			if write {
				put(t, held, map[string]string{e.name: e.text()})
			}
			check(step + "：" + e.text())
		}
		// 最後每一筆都只留下可以同步的來源，仍然只留在這台設備。
		for _, e := range entries {
			e.twin, e.sources = false, slices.DeleteFunc(e.sources, func(s guardSource) bool { return s.kind != "ok" && s.kind != "neutral" })
			put(t, held, map[string]string{e.name: e.text()})
		}
		check("全部只留下可以同步的來源")
		wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard", "只留在這台設備")
	})
}

const readOnlyProject = "p-00000000000000bb"

// aside 把一個檔案的另一個版本放進 Git 的某個位置，不動這個工作樹的檔案。
// where 是「索引」「stash」「分支:<名稱>」「工作樹」（另一個工作樹的 HEAD）或「合併」（另一個工作樹進行中的合併）。
func aside(t *testing.T, d device, where, name, text string) {
	t.Helper()
	author := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid"}
	if where == "索引" {
		before, existed := d.text(name)
		put(t, d, map[string]string{name: text})
		d.git(t, "add", "-f", name)
		if remove(t, d, name); existed {
			put(t, d, map[string]string{name: before})
		}
		return
	}
	folder := filepath.Join(t.TempDir(), "side")
	d.git(t, "worktree", "add", "-q", "--detach", folder, "HEAD")
	full := filepath.Join(folder, filepath.FromSlash(name))
	if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.WriteFile(full, []byte(text), 0o600)); err != nil {
		t.Fatal(err)
	}
	gitIn(t, folder, "add", "-f", name)
	if where == "stash" {
		gitIn(t, folder, append(slices.Clone(author), "stash", "push", "-q")...)
	} else {
		gitIn(t, folder, append(slices.Clone(author), "commit", "-qm", "synthetic")...)
		id := strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD"))
		switch where {
		case "工作樹":
			return
		case "合併":
			gitIn(t, folder, "reset", "-q", "--hard", strings.TrimSpace(d.git(t, "rev-parse", "HEAD")))
			write(t, filepath.Join(strings.TrimSpace(gitIn(t, folder, "rev-parse", "--absolute-git-dir")), "MERGE_HEAD"), id+"\n")
			return
		}
		d.git(t, "update-ref", "refs/heads/"+strings.TrimPrefix(where, "分支:"), id)
	}
	d.git(t, "worktree", "remove", "--force", folder)
}

// ---- 只改記憶庫以外的東西，同步的結果不變 ----

// outsideChanges 只改變記憶庫以外的東西。alias 是庫外指向記憶庫的連結，spare 是另一個庫內目錄，note 是庫外的檔案。
var outsideChanges = map[string]func(alias, spare, note string) error{
	"別名改指到另一個庫內目錄": func(alias, spare, _ string) error { return errors.Join(os.Remove(alias), os.Symlink(spare, alias)) },
	"別名改指到不存在的位置": func(alias, spare, _ string) error {
		return errors.Join(os.Remove(alias), os.Symlink(spare+"-none", alias))
	},
	"刪除別名":     func(alias, _, _ string) error { return os.Remove(alias) },
	"改庫外檔案的內容": func(_, _, note string) error { return os.WriteFile(note, []byte("# 改過的庫外內容\n"), 0o600) },
}

// synced 是一次同步的結果：結束碼、遠端的全部物件，以及第二台同步後的檔案。
func synced(t *testing.T, device, other device, remote string) (result string) {
	t.Helper()
	device.use(t)
	code, _ := runMunin("memory-sync", "--project", "none")
	other.use(t)
	syncNow(t, exitOK, "--project", "none")
	files := other.work(t)
	names := slices.Sorted(maps.Keys(files))
	for _, name := range names {
		result += name + "\n" + files[name] + "\n"
	}
	return fmt.Sprintf("結束碼 %d\n遠端：\n%s第二台：\n%s", code, gitIn(t, remote, "rev-list", "--all", "--objects"), result)
}

// devicesAt 與 twoDevices 相同。linked 為真時，甲機的 agents-memory 在初始化以前就是指向另一個實體目錄的符號連結，之後不改指：
// 它是同一個記憶庫，只是位置多了一個名稱，同步的每一項判定都必須與一般的位置相同。
func devicesAt(t *testing.T, linked bool, prepare func(a device)) (a, b device, remote string) {
	t.Helper()
	if !linked {
		return twoDevices(t, prepare)
	}
	remote = bareRemote(t)
	onDay(t, "2026-01-05")
	a = device{home: newUser(t)}
	a.library = filepath.Join(a.home, "agents-memory")
	real := filepath.Join(a.home, "disk", "memory")
	if err := errors.Join(os.MkdirAll(real, 0o700), os.Symlink(real, a.library)); err != nil {
		t.Skip("這個環境不能建立符號連結：", err)
	}
	a.use(t)
	memoryInit(t, exitOK, "--data-root", a.library, "--confirm")
	if prepare != nil {
		prepare(a)
	}
	connectRemote(t, remote)
	b = newDevice(t, "somewhere/else/memory")
	wantContains(t, connectRemote(t, remote), "遠端：已同步")
	return a, b, remote
}

var rootKinds = map[bool]string{false: "一般的根目錄", true: "根目錄是連結"}

// 性質：以整張表的每一種連結（寫法 × 目標）建立記憶庫，另加 private/ 的實際檔案、與它內容相同的共用副本、引用它的條目，以及兩個被排除的連結
// （topics/via.md 經庫外的別名連回庫內，topics/out.md 指向庫外的檔案），並從 alpha 移除一筆條目，那筆條目的原文就在這一格要改的那個連結的目標裡。
// 同步一次，只改記憶庫以外的東西，再同步一次：遠端的物件與第二台的檔案完全相同，受限來源的衍生條目兩次都不在其中。
// 記憶庫的根目錄本身是符號連結時，以每種寫法的兩種目標（直接指向受限的與一般的檔案）再做一次。
func TestOnlyOutsideChangesKeepTheSyncResult(t *testing.T) {
	first, moved := entryText("m-0c40", "decision", "甲題", "SYNTHETIC_ALPHA", active), entryText("m-0c41", "decision", "乙題", "SYNTHETIC_MOVED", active)
	twin := syncforms.LinkEntry("m-0c30", "global", "SYNTHETIC_TWIN")
	for _, linked := range []bool{false, true} {
		for _, form := range syncforms.Links() {
			if form.Written == "" || linked && !strings.Contains(form.Name, "：直接指向") {
				continue
			}
			for change, apply := range outsideChanges {
				t.Run(rootKinds[linked]+"/"+form.Name+"/"+change, func(t *testing.T) {
					device, other, remote := devicesAt(t, linked, func(a device) { put(t, a, map[string]string{"topics/alpha.md": first + "\n" + moved}) })
					device.use(t)
					memoryAccess(t, exitOK, "--limit", syncforms.Project+"=isolated")
					outside := t.TempDir()
					alias, note, spare := filepath.Join(outside, "alias"), filepath.Join(outside, "note.md"), filepath.Join(device.library, "spare")
					if err := os.Symlink(device.library, alias); err != nil {
						t.Skip("這個環境不能建立符號連結：", err)
					}
					stash, away := moved, "# 別的內容\n"
					if change == "改庫外檔案的內容" {
						stash, away = away, stash
					}
					write(t, note, away)
					form := form.At(device.library, alias)
					put(t, device, form.Files)
					put(t, device, map[string]string{
						"topics/alpha.md": first, ".stash/moved.md": stash, "spare/.stash/moved.md": "# 另一個目錄的內容\n",
						"private/twin.md": twin, "notes/twin.md": twin,
						"decisions/f.md": plainEntry("m-0c31", "己", "SYNTHETIC_F", []string{"memory:m-0c30"}),
						"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{form.Cite}),
					})
					form.Links["topics/via.md"], form.Links["topics/out.md"] = filepath.ToSlash(alias)+"/.stash/moved.md", filepath.ToSlash(note)
					for name, target := range form.Links {
						linkTo(t, device, filepath.FromSlash(target), name)
					}
					before := synced(t, device, other, remote)
					if err := apply(alias, spare, note); err != nil {
						t.Fatal(err)
					}
					after := synced(t, device, other, remote)
					if before != after {
						t.Errorf("只改了記憶庫以外的東西，同步的結果不同。\n之前：\n%s\n之後：\n%s", before, after)
					}
					all := published(t, remote)
					wantMissing(t, all, "SYNTHETIC_F", "SYNTHETIC_TWIN", "SYNTHETIC_REAL")
					if sent := strings.Contains(all, "SYNTHETIC_E"); sent == form.Blocked {
						t.Errorf("預期受限 %t，遠端有 E 的正文 %t", form.Blocked, sent)
					}
					wantContains(t, gitText(remote, "show", "main:topics/alpha.md"), "m-0c41") // 移除可能是搬到連結的目標，先保留
				})
			}
		}
	}
}

// Reviewer B 的重現：agents-memory 本身是指向另一個實體目錄的符號連結，全程不改指。private/ 的條目、與它內容相同的共用副本、
// 引用它的 E 都留在這台，一般的對照檔送出，與一般的根目錄完全相同。
func TestLinkedLibraryRootIsTheSameLibrary(t *testing.T) {
	local := syncforms.LinkEntry("m-0c21", "global", "SYNTHETIC_LOCAL")
	var results []string
	for _, linked := range []bool{false, true} {
		t.Run(rootKinds[linked], func(t *testing.T) {
			device, other, remote := devicesAt(t, linked, nil)
			device.use(t)
			put(t, device, map[string]string{
				"private/local.md": local, "topics/copy.md": local, "topics/plain.md": syncforms.LinkEntry("m-0c22", "global", "SYNTHETIC_KEEP"),
				"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"memory:m-0c21"}),
			})
			for range 2 {
				results = append(results, synced(t, device, other, remote))
			}
			all := published(t, remote)
			wantMissing(t, all, "SYNTHETIC_LOCAL", "SYNTHETIC_E")
			wantContains(t, all, "SYNTHETIC_KEEP")
			if _, exists := other.text("decisions/e.md"); exists {
				t.Error("第二台取得了引用本機限定條目的 E")
			}
		})
	}
	if len(results) == 4 {
		wantTrimmed(t, results[3][strings.Index(results[3], "第二台："):], results[1][strings.Index(results[1], "第二台："):])
	}
}

// private/ 只放實際的檔案與資料夾。private 之下任何深度、任何名稱的項目是符號連結時，不論指向哪裡，同步都停止，
// 並列出每一個連結與做法；庫外怎麼改都一樣。換成實際的檔案後，與它內容相同的共用檔案、引用其中條目的 E 都留在這台。
func TestLinksUnderPrivateStopTheSync(t *testing.T) {
	real := syncforms.LinkEntry("m-0c21", "global", "SYNTHETIC_PLAIN")
	for name, target := range map[string]string{
		"private/shortcut.md": "../topics/real.md", "private/shortcut.txt": "../topics/real.md", "private/.shortcut.md": "../topics/real.md",
		"private/.hidden/shortcut.md": "<別名>/topics/real.md", "private/deep/dir": "../../topics", "private/out.md": "<庫外>", "private/gone.md": "nowhere.md",
	} {
		for _, linked := range []bool{false, true} {
			t.Run(rootKinds[linked]+"/"+name, func(t *testing.T) {
				device, other, remote := devicesAt(t, linked, nil)
				device.use(t)
				outside := t.TempDir()
				alias, note := filepath.Join(outside, "alias"), filepath.Join(outside, "note.md")
				if err := os.Symlink(device.library, alias); err != nil {
					t.Skip("這個環境不能建立符號連結：", err)
				}
				write(t, note, "# 庫外\n")
				put(t, device, map[string]string{
					"topics/real.md": real, "spare/topics/real.md": syncforms.LinkEntry("m-0c22", "global", "SYNTHETIC_KEEP"),
					"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"memory:m-0c21"}),
				})
				linkTo(t, device, filepath.FromSlash(strings.NewReplacer("<別名>", filepath.ToSlash(alias), "<庫外>", filepath.ToSlash(note)).Replace(target)), name)
				linkTo(t, device, "../../topics/real.md", "private/zz/second.txt")
				before := synced(t, device, other, remote)
				for _, change := range []string{"改庫外檔案的內容", "別名改指到另一個庫內目錄", "別名改指到不存在的位置", "刪除別名"} {
					if err := outsideChanges[change](alias, filepath.Join(device.library, "spare"), note); err != nil {
						t.Fatal(err)
					}
					if after := synced(t, device, other, remote); before != after {
						t.Errorf("%s：只改了記憶庫以外的東西，同步的結果不同。\n之前：\n%s\n之後：\n%s", change, before, after)
					}
				}
				device.use(t)
				wantContains(t, syncNow(t, exitFailed, "--project", "none"), "其中有符號連結："+strings.Join(slices.Sorted(slices.Values([]string{name, "private/zz/second.txt"})), "、")+"。",
					"把連結換成實際的檔案，或移出 private/")
				wantMissing(t, published(t, remote), "SYNTHETIC_PLAIN", "SYNTHETIC_E")

				remove(t, device, name)
				remove(t, device, "private/zz/second.txt")
				put(t, device, map[string]string{"private/kept.md": real})
				for range 2 {
					synced(t, device, other, remote)
				}
				all := published(t, remote)
				wantMissing(t, all, "SYNTHETIC_PLAIN", "SYNTHETIC_E")
				wantContains(t, all, "SYNTHETIC_KEEP")
			})
		}
	}
}

// private 本身是符號連結時也一樣停止，並列出它與做法，不論它指向記憶庫內的目錄、記憶庫的根目錄、經庫外的別名指回記憶庫、
// 記憶庫內的一個檔案，或記憶庫以外；庫外的目錄裡有什麼、之後怎麼改都不影響。
func TestPrivateFolderLinks(t *testing.T) {
	secret, plain := syncforms.LinkEntry("m-0c26", "global", "SYNTHETIC_LOCAL"), syncforms.LinkEntry("m-0c21", "global", "SYNTHETIC_PLAIN")
	for _, to := range []string{"stash", ".", "<別名>", ".gitignore", "<庫外>"} {
		t.Run("指向 "+to, func(t *testing.T) {
			device, other, remote := twoDevices(t, nil)
			device.use(t)
			outside := filepath.Join(t.TempDir(), "kept")
			alias := filepath.Join(t.TempDir(), "alias")
			write(t, filepath.Join(outside, "x.md"), secret)
			if err := os.Symlink(device.library, alias); err != nil {
				t.Skip("這個環境不能建立符號連結：", err)
			}
			put(t, device, map[string]string{"stash/x.md": secret, "topics/copy.md": secret, "topics/plain.md": plain})
			if err := os.RemoveAll(filepath.Join(device.library, "private")); err != nil {
				t.Fatal(err)
			}
			linkTo(t, device, strings.NewReplacer("<別名>", alias, "<庫外>", outside).Replace(to), "private")
			before := synced(t, device, other, remote)
			write(t, filepath.Join(outside, "x.md"), "# 改過的庫外內容\n")
			if after := synced(t, device, other, remote); before != after {
				t.Errorf("只改了記憶庫以外的東西，同步的結果不同。\n之前：\n%s\n之後：\n%s", before, after)
			}
			device.use(t)
			// 這項檢查在第一次核對授權以前：授權還不明，所以不說是哪一個連結，照說明做找得到。
			out := syncNow(t, exitFailed, "--project", "none")
			wantContains(t, out, "其中有符號連結：共 1 個，不顯示名稱。請使用者在記憶庫執行 find ",
				"把連結換成實際的檔案，或移出 private/", "連結指向的檔案會照一般內容同步", "請把實際的檔案放進 private/")
			if found := asAdvised(t, device, out, "find "); found != "./private\n" {
				t.Errorf("照說明做找到的是 %q，預期 private", found)
			}
			wantMissing(t, published(t, remote), "SYNTHETIC_LOCAL", "SYNTHETIC_PLAIN")
		})
	}
}

// asAdvised 從輸出取出以 command 開頭、寫給使用者的那一行命令，在記憶庫實際執行並回傳它印出的內容。
func asAdvised(t *testing.T, d device, out, command string) string {
	t.Helper()
	_, rest, found := strings.Cut(out, "執行 "+command)
	line, _, ended := strings.Cut(rest, " 列出")
	if !found || !ended {
		t.Fatalf("輸出沒有以 %q 開頭的做法：\n%s", command, out)
	}
	shell := exec.Command("sh", "-c", command+line)
	shell.Dir = d.library
	list, err := shell.CombinedOutput()
	if err != nil {
		t.Fatalf("執行 %s%s：%v\n%s", command, line, err, list)
	}
	return string(list)
}

// private 的判定不分大小寫，也不看結尾的句點與空白。照說明做找到的連結與輸出說的數量相同，只是以 private 開頭的名稱與其他位置的 private 不算。
// 連結自己的名稱沒有限制，含換行或不是 UTF-8 的也要找得到。
func TestPrivateLinksInAnySpellingAreFoundByTheAdvice(t *testing.T) {
	for _, names := range [][]string{{"Private"}, {"PRIVATE/筆記/.x.md", "private./b.md"}, {"Private/a\nb.md"}, {"Private/\xff.md"}} {
		t.Run(fmt.Sprintf("%+q", names[0]), func(t *testing.T) {
			if len(names[0]) > len("Private") {
				hosttrap.SkipOnWindows(t, "檔名不能這樣寫，或與 private 是同一個資料夾")
			}
			t.Setenv("LC_ALL", "C.UTF-8") // find 在 UTF-8 的環境才會拒絕不是 UTF-8 的名稱
			device, _, _ := twoDevices(t, nil)
			device.use(t)
			if err := os.RemoveAll(filepath.Join(device.library, "private")); err != nil {
				t.Fatal(err)
			}
			for _, name := range slices.Concat(names, []string{"private-notes/a.md", "Privately", "topics/private/c.md"}) {
				linkTo(t, device, "RULES.md", name)
			}
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			out := syncNow(t, exitFailed, "--project", "none")
			wantContains(t, out, fmt.Sprintf("其中有符號連結：共 %d 個，不顯示名稱。", len(names)))
			wantMissing(t, out, names...)
			found := strings.Split(strings.TrimSuffix("\n"+asAdvised(t, device, out, "find "), "\n"), "\n./")[1:]
			if slices.Sort(found); !slices.Equal(found, names) {
				t.Errorf("照說明做找到 %q，預期 %q", found, names)
			}
		})
	}
}

// 先前已同步、之後沒有再修改的檔案現在才受限時，git status 不會列出它。照說明實際執行找得到，輸出仍不說出名稱。
func TestUnchangedFilesHeldLaterAreFoundByTheAdvice(t *testing.T) {
	const name = "decisions/SYNTH_NAME＆&.md"
	const limits, tracked = "grep ", "git -c "
	const recorded = `"path": "decisions/synth_name\u0026\u0026.md"` // 紀錄中的寫法，與說明寫的相同
	scoped := func(kind string) string {
		return strings.NewReplacer(`"decision"`, `"`+kind+`"`).Replace(rawEntry("m-0c00", "甲", `"scope":["project:`+isolatedProject+`"]`, "SYNTHETIC_ORIGIN"))
	}
	cites := func(source string) string { return plainEntry("m-0c01", "乙", "SYNTHETIC_CITING", []string{source}) }
	move := func(t *testing.T, d device) {
		put(t, d, map[string]string{"private/origin.md": d.read(t, "topics/origin.md")})
		remove(t, d, "topics/origin.md")
	}
	isolate := func(t *testing.T, d device) {
		memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	}
	for label, c := range map[string]struct {
		files  map[string]string
		later  func(t *testing.T, d device)
		says   string // 輸出中的原因
		advice string // 找得到它的那一行命令
	}{
		"引用的條目移到 private/": {map[string]string{"topics/origin.md": plainEntry("m-0c00", "甲", "SYNTHETIC_ORIGIN", nil), name: cites("memory:m-0c00")}, move,
			unnamedHeld(1, "已提交的版本引用本機限定的內容"), limits},
		"間接引用移到 private/ 的條目": {map[string]string{"topics/origin.md": plainEntry("m-0c00", "甲", "SYNTHETIC_ORIGIN", nil),
			"topics/between.md": plainEntry("m-0c02", "丙", "SYNTHETIC_BETWEEN", []string{"memory:m-0c00"}), name: cites("memory:m-0c02")}, move,
			unnamedHeld(1, "已提交的版本來源衍生自本機限定的內容"), limits},
		"專案的概覽移到 private/": {map[string]string{"topics/origin.md": scoped("overview"), name: strings.NewReplacer("m-0c00", "m-0c01", "SYNTHETIC_ORIGIN", "SYNTHETIC_DAILY").Replace(scoped("daily"))}, move,
			unnamedHeld(1, "已提交的版本衍生自本機限定的專案概覽"), limits},
		"所屬的專案改為隔離": {map[string]string{name: scoped("decision")}, isolate, "未納入同步：另有 1 個檔案受授權限制", limits},
		"引用的專案改為隔離": {map[string]string{name: cites("project:" + isolatedProject)}, isolate, "未納入同步：另有 1 個檔案受授權限制", limits},
		"內容含後來登記的專案位置": {map[string]string{name: plainEntry("m-0c01", "乙", "位於 /synthetic/place/app", nil)}, func(t *testing.T, d device) {
			d.editConfig(t, "project_locations", []map[string]string{{"project": "p-00000000000000cc", "root": "/synthetic/place/app"}})
		}, unnamedHeld(1, "已提交的版本含這台電腦或使用者目錄的路徑"), tracked},
	} {
		t.Run(label, func(t *testing.T) {
			device, _, remote := twoDevices(t, nil)
			device.use(t)
			memoryAccess(t, exitOK, "--limit", "project:p-00000000000000dd=isolated") // 與這些檔案無關的專案，輸出因此不說名稱
			put(t, device, c.files)
			wantMissing(t, syncNow(t, exitOK, "--project", "none"), "未納入同步")
			wantContains(t, gitIn(t, remote, "-c", "core.quotepath=false", "ls-tree", "-r", "--name-only", "main"), name)
			c.later(t, device)
			for range 2 {
				out := syncNow(t, exitOK, "--project", "none")
				wantContains(t, out, c.says, "下一步："+memory.UnnamedAdvice)
				wantMissing(t, out, "SYNTH", "m-0c0")
				if status := device.git(t, "status", "--porcelain", "--untracked-files=all"); status != "" {
					t.Errorf("這個檔案沒有改過，git status 應該沒有內容：\n%s", status)
				}
				if c.advice == limits {
					found := asAdvised(t, device, out, limits)
					wantContains(t, found, recorded)
					wantMissing(t, found, "rules.md", "memory.md") // 不受限的不列出
					wantContains(t, out, "小寫與半形", `\u0026`)
				}
				wantContains(t, asAdvised(t, device, out, tracked), name) // 實際的名稱
			}
		})
	}
}

// settings.json 是指向庫外檔案的連結時，要同步哪些內容會由庫外的檔案決定。同步在讀到那份設定以前就停止：
// 它寫的是只同步記憶、標準內容、純本機，或根本不是設定，結束碼、輸出與結果都一樣。換回記憶庫內的檔案後照常同步。
func TestSyncSettingsComeFromTheLibrary(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(rootKinds[linked], func(t *testing.T) {
			device, other, remote := devicesAt(t, linked, nil)
			device.use(t)
			outside := filepath.Join(t.TempDir(), "settings.json")
			put(t, device, map[string]string{"daily/2026-01-05.md": entryText("m-0d01", "daily", "2026-01-05", "- SYNTHETIC_DAILY", active)})
			os.Remove(filepath.Join(device.library, "settings.json"))
			linkTo(t, device, outside, "settings.json")
			var first, said string
			for _, text := range []string{`{"preferences":{"sync_content":"memory-only"}}`, `{"preferences":{"sync_content":"standard"}}`, `{"preferences":{"sync_storage":"local"}}`, `{`} {
				write(t, outside, text)
				result := synced(t, device, other, remote)
				device.use(t)
				out := syncNow(t, exitFailed, "--project", "none")
				wantContains(t, out, "settings.json 是指向記憶庫以外的連結", "換成記憶庫內的檔案")
				if first == "" {
					first, said = result, out
				}
				if result != first || out != said {
					t.Errorf("庫外的設定是 %s 時，同步的結果或輸出不同。\n%s\n%s\n原本：\n%s\n%s", text, result, out, first, said)
				}
			}
			wantMissing(t, published(t, remote), "SYNTHETIC_DAILY")

			remove(t, device, "settings.json")
			put(t, device, map[string]string{"settings.json": `{"preferences":{"sync_content":"standard"}}`})
			syncNow(t, exitOK, "--project", "none")
			wantContains(t, published(t, remote), "SYNTHETIC_DAILY")
		})
	}
}

// Reviewer B 的重現：alpha 移除了乙，topics/out.md 是指向庫外檔案的連結。那個檔案裡有沒有乙、之後怎麼改，
// 另一台都保留乙，並指出是哪個連結、怎麼處理；移走連結後移除才送出。
func TestMovesNeverReadOutsideLinks(t *testing.T) {
	first, second := entryText("m-0001", "decision", "甲題", "原文一", active), entryText("m-0002", "decision", "乙題", "原文二", active)
	for name, texts := range map[string][2]string{"庫外的檔案先有乙，之後沒有": {second, "# 別的內容\n"}, "庫外的檔案先沒有乙，之後有": {"# 別的內容\n", second}} {
		t.Run(name, func(t *testing.T) {
			a, b, remote := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/alpha.md": first + "\n" + second}) })
			note := filepath.Join(t.TempDir(), "note.md")
			a.use(t)
			put(t, a, map[string]string{"topics/alpha.md": first})
			linkTo(t, a, note, "topics/out.md")
			linkTo(t, a, note, "decisions/also.md")
			for _, text := range texts {
				write(t, note, text)
				for range 2 {
					a.use(t)
					wantContains(t, syncNow(t, exitOK), "topics/alpha.md，有連結指向記憶庫以外（decisions/also.md、topics/out.md）", "把連結改成記憶庫內的相對路徑或移走它")
					b.use(t)
					syncNow(t, exitOK)
					wantContains(t, gitText(remote, "show", "main:topics/alpha.md"), "m-0002")
					wantContains(t, b.read(t, "topics/alpha.md"), "m-0002")
				}
			}
			remove(t, a, "topics/out.md")
			remove(t, a, "decisions/also.md")
			a.use(t)
			wantMissing(t, syncNow(t, exitOK), "topics/alpha.md")
			b.use(t)
			syncNow(t, exitOK)
			wantMissing(t, b.read(t, "topics/alpha.md"), "m-0002")
		})
	}
}

// Reviewer B 的重現：topics/sub/x.md 同步過之後，共用位置的 sub 換成指向庫外目錄的連結，新的版本放在 private/topics/sub/x.md。
// 庫外的目錄裡有沒有同名的檔案，都告知這一項已改為本機限定，輸出相同。
func TestCopyNoticesDoNotFollowOutsideLinks(t *testing.T) {
	var outputs []string
	for _, there := range []bool{true, false} {
		t.Run(fmt.Sprint("庫外有同名的檔案 ", there), func(t *testing.T) {
			device, _, _ := twoDevices(t, func(a device) {
				put(t, a, map[string]string{"topics/sub/x.md": "# 筆記\nSYNTHETIC_COPY\n"})
			})
			device.use(t)
			outside := t.TempDir()
			if there {
				write(t, filepath.Join(outside, "x.md"), "# 庫外\n")
			}
			if err := os.RemoveAll(filepath.Join(device.library, "topics", "sub")); err != nil {
				t.Fatal(err)
			}
			linkTo(t, device, outside, "topics/sub")
			put(t, device, map[string]string{"private/topics/sub/x.md": "# 筆記\n新的版本\n"}) // 沒有識別、文字也不同，只能由位置認出
			out := syncNow(t, exitOK)
			wantContains(t, out, "1 項已改為本機限定")
			outputs = append(outputs, out)
		})
	}
	if len(outputs) == 2 {
		wantTrimmed(t, outputs[1], outputs[0])
	}
}

// 接收時，是連結的位置不讀也不寫，原因與它通到哪裡無關：指向庫外的檔案、庫外不存在的位置，或庫內的檔案，輸出與結果都相同。
// 概覽的整檔保護由共用的寫入檢查沿著連結列舉其他名稱（project-overviews/zz.md 經庫外的別名連到含起始標記的 topics/pem.md 時不套用）；
// 記憶庫內有指向庫外的連結時，概覽的變更一律先不套用並列出這些連結，別名怎麼改都一樣，其他檔案照常。移走連結後才套用。
func TestReceivingDoesNotFollowOutsideLinks(t *testing.T) {
	const project = "p-00000000000000bb"
	overview := func(body string) string {
		return strings.Replace(entryText("m-0c01", "overview", "合成專案", "- 簡介："+body, active), `["global"]`, `["project:`+project+`"]`, 1)
	}
	name := "project-overviews/" + project + ".md"
	var outputs []string
	for _, to := range []string{"別名指向記憶庫", "別名指向別處", "別名不存在"} {
		t.Run(to, func(t *testing.T) {
			a, b, _ := twoDevices(t, func(a device) {
				put(t, a, map[string]string{name: overview("原文"), "topics/taken.md": "# 原文\n"})
			})
			outside := t.TempDir()
			alias := filepath.Join(outside, "alias")
			switch to {
			case "別名指向記憶庫":
				if err := os.Symlink(b.library, alias); err != nil {
					t.Skip("這個環境不能建立符號連結：", err)
				}
			case "別名指向別處":
				write(t, filepath.Join(outside, "else", "topics", "taken.md"), "# 庫外\n")
				if err := os.Symlink(filepath.Join(outside, "else"), alias); err != nil {
					t.Skip("這個環境不能建立符號連結：", err)
				}
			}
			put(t, b, map[string]string{"topics/pem.md": "# 私事\n" + maskedKey})
			linkTo(t, b, filepath.Join(alias, "topics", "pem.md"), "project-overviews/zz.md")
			remove(t, b, "topics/taken.md")
			linkTo(t, b, filepath.Join(alias, "topics", "pem.md"), "topics/taken.md")
			a.use(t)
			put(t, a, map[string]string{name: overview("新文"), "topics/taken.md": "# 新文\n", "topics/open.md": "# 甲的新檔\n"})
			syncNow(t, exitOK)
			b.use(t)
			out := syncNow(t, exitOK)
			wantContains(t, out, untouched+name+"，記憶庫內有指向記憶庫以外的連結（project-overviews/zz.md、topics/taken.md）", "topics/taken.md，這台電腦的這個位置是連結")
			wantTrimmed(t, b.read(t, name), overview("原文"))
			wantContains(t, b.read(t, "topics/open.md"), "甲的新檔")
			outputs = append(outputs, strings.ReplaceAll(out, outside, ""))

			remove(t, b, "project-overviews/zz.md")
			remove(t, b, "topics/taken.md")
			syncNow(t, exitOK)
			wantTrimmed(t, b.read(t, name), overview("新文"))
		})
	}
	if len(outputs) == 3 && (outputs[0] != outputs[1] || outputs[0] != outputs[2]) {
		t.Errorf("輸出隨記憶庫以外的東西改變：\n%s", strings.Join(outputs, "\n----\n"))
	}
}

// 來源直接寫到指向記憶庫以外的連結時，訊息的下一步照著做要有用，而且不說與事實不符的話。
// 連結只在工作檔：改成相對路徑就能同步。也在暫存區：還要以 git add 更新暫存區。在另一個分支的頂端，或只在它的歷史裡：
// 那個版本改不掉，訊息只說改來源，照做之後能同步。
func TestOutsideLinkAdviceWorks(t *testing.T) {
	plain := syncforms.LinkEntry("m-0c21", "global", "SYNTHETIC_PLAIN")
	entry := func(source string) map[string]string {
		return map[string]string{"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{source})}
	}
	for _, where := range []string{"只在工作檔", "暫存區", "分支", "歷史"} {
		t.Run(where, func(t *testing.T) {
			device, _, remote := twoDevices(t, nil)
			device.use(t)
			put(t, device, map[string]string{"topics/plain.md": plain})
			put(t, device, entry("file:decisions/b.txt"))
			away := filepath.Join(device.library, "topics", "plain.md")
			linkTo(t, device, away, "decisions/b.txt")
			switch where {
			case "暫存區":
				device.git(t, "add", "-f", "decisions/b.txt")
			case "分支", "歷史": // 在另一個分支，主線的提交仍可推送
				folder := filepath.Join(t.TempDir(), "side")
				device.git(t, "worktree", "add", "-q", "--detach", folder, "HEAD")
				commitLinkStep(t, folder, linkStep{links: map[string]string{"decisions/b.txt": away}})
				if where == "歷史" {
					commitLinkStep(t, folder, linkStep{remove: []string{"decisions/b.txt"}})
				}
				device.git(t, "update-ref", "refs/heads/other", strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD")))
				device.git(t, "worktree", "remove", "--force", folder)
			}
			sent := func() bool { return strings.Contains(published(t, remote), "SYNTHETIC_E") }
			out := syncNow(t, exitOK)
			wantContains(t, out, "decisions/e.md，來源經過指向記憶庫以外的連結", "把來源改成實際檔案在記憶庫內的路徑")
			said := map[string]bool{}
			for _, text := range []string{"或把連結改成記憶庫內的相對路徑", "以 git add 更新暫存區", "舊的版本仍然算數，只改連結沒有用"} {
				said[text] = strings.Contains(out, text)
			}
			want := map[string]map[string]bool{
				"只在工作檔": {"或把連結改成記憶庫內的相對路徑": true}, "暫存區": {"或把連結改成記憶庫內的相對路徑": true, "以 git add 更新暫存區": true},
				"分支": {"舊的版本仍然算數，只改連結沒有用": true}, "歷史": {"舊的版本仍然算數，只改連結沒有用": true},
			}[where]
			for text, has := range said {
				if has != want[text] {
					t.Errorf("%s：訊息有「%s」%t，預期 %t\n%s", where, text, has, want[text], out)
				}
			}
			remove(t, device, "decisions/b.txt")
			linkTo(t, device, "../topics/plain.md", "decisions/b.txt")
			out = syncNow(t, exitOK)
			if got := sent(); got != (where == "只在工作檔") {
				t.Fatalf("%s：只改工作檔的連結後 E 送出 %t\n%s", where, got, out)
			}
			switch where {
			case "暫存區":
				device.git(t, "add", "-f", "decisions/b.txt")
			case "分支", "歷史":
				put(t, device, entry("file:topics/plain.md"))
			}
			if out = syncNow(t, exitOK); !sent() {
				t.Errorf("%s：照訊息做了之後 E 仍然沒有送出\n%s", where, out)
			}
		})
	}
}

// 同步的訊息不會說出含隔離專案識別的檔案與連結名稱；識別前後是橫線、空白、全形空白或定位字元都一樣。
// 這台設有隔離的專案，而連結、被擋下的檔案與停止追蹤的檔案都沒有核對過授權，所以名稱沒有識別的那幾個也不說，只有數量。
// 涵蓋搬移與概覽的連結清單、private/ 的連結清單、停止追蹤的檔案，以及推送前列出的提交內容。
func TestLinkNamesDoNotRevealIsolatedProjects(t *testing.T) {
	first, second := entryText("m-0001", "decision", "甲題", "原文一", active), entryText("m-0002", "decision", "乙題", "原文二", active)
	const project = "p-00000000000000bb"
	overview := func(body string) string {
		return strings.Replace(entryText("m-0c01", "overview", "合成專案", "- 簡介："+body, active), `["global"]`, `["project:`+project+`"]`, 1)
	}
	for name, gap := range map[string]string{"橫線": "-", "空白": " ", "全形空白": "\u3000", "定位字元": "\t"} {
		t.Run(name, func(t *testing.T) {
			a, b, _ := twoDevices(t, func(a device) {
				put(t, a, map[string]string{"topics/alpha.md": first + "\n" + second, "project-overviews/" + project + ".md": overview("原文")})
			})
			note := filepath.Join(t.TempDir(), "note.md")
			write(t, note, "# 庫外\n")
			a.use(t)
			put(t, a, map[string]string{"project-overviews/" + project + ".md": overview("新文")})
			syncNow(t, exitOK)

			b.use(t)
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			put(t, b, map[string]string{"topics/alpha.md": first})
			linkTo(t, b, note, "topics/x"+gap+isolatedProject+gap+"out.md")
			linkTo(t, b, note, "topics/open.md")
			// 這台有隔離的專案：連結與被它們擋下的檔案都沒有核對過授權，一律只計數量，名稱沒有隔離專案識別的那一個也不說
			out := syncNow(t, exitOK, "--project", "none")
			wantContains(t, out, "個檔案（不顯示名稱），有連結指向記憶庫以外（2 個，不顯示名稱）", "下一步："+memory.UnnamedAdvice)
			wantMissing(t, out, isolatedProject, "open.md", "alpha.md")

			// 已追蹤、不該同步的檔案：停止追蹤的說明與推送前的確認都不說名稱
			logged := "topics/x" + gap + isolatedProject + ".log"
			put(t, b, map[string]string{logged: "SYNTHETIC_LOG\n", "topics/open.log": "SYNTHETIC_LOG\n"})
			b.git(t, "add", "-f", logged, "topics/open.log")
			b.git(t, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic")
			_, out = runMunin("memory-sync", "--project", "none")
			wantContains(t, out, "2 個不應同步的檔案原本被 Git 追蹤（2 個，不顯示名稱），已停止追蹤", "不顯示名稱的檔案（")
			wantMissing(t, out, isolatedProject, "open.log")
			_, out = runMunin("memory-sync", "--project", "none", "--clean-history", "--confirm")
			wantMissing(t, out, isolatedProject, "open.log")

			linkTo(t, b, note, "private/x"+gap+isolatedProject+".txt")
			linkTo(t, b, note, "private/open.txt")
			out = syncNow(t, exitFailed, "--project", "none")
			wantContains(t, out, "其中有符號連結：共 2 個，不顯示名稱。")
			wantMissing(t, out, isolatedProject, "open.txt")
		})
	}
}

// 記憶庫的位置是符號連結，同步等鎖的期間它被改指到另一個目錄：設定的路徑沒有變，但已經是另一個記憶庫。
// 與改接記憶庫一樣停止，原本的與換上來的目錄都沒有新的提交，也沒有寫入。
func TestWaitingSyncNoticesTheLibraryLinkMoved(t *testing.T) {
	a, _, _ := devicesAt(t, true, nil)
	a.use(t)
	real, err := filepath.EvalSymlinks(a.library)
	if err != nil {
		t.Fatal(err)
	}
	put(t, a, map[string]string{"topics/new.md": "# 新內容\n"})
	before := gitIn(t, real, "rev-list", "--count", "HEAD")
	elsewhere := filepath.Join(a.home, "disk", "elsewhere")
	write(t, filepath.Join(elsewhere, "MEMORY.md"), "# 另一個記憶庫\n")
	started := func() bool {
		unlock, err := memory.TryLock(filepath.Join(a.home, ".munin", "sync.lock"))
		if err == nil {
			unlock()
		}
		return err != nil
	}
	code, out := whileWaiting(t, filepath.Join(a.home, ".munin", "library.lock"), started, func() {
		if err := errors.Join(os.Remove(a.library), os.Symlink(elsewhere, a.library)); err != nil {
			t.Error(err)
		}
	}, "memory-sync")
	if code != exitFailed || gitIn(t, real, "rev-list", "--count", "HEAD") != before {
		t.Errorf("結束碼 %d，原本的記憶庫有新的提交 %t：%s", code, gitIn(t, real, "rev-list", "--count", "HEAD") != before, out)
	}
	wantContains(t, out, "接入的記憶庫已改變")
	if entries, err := os.ReadDir(elsewhere); err != nil || len(entries) != 1 {
		t.Errorf("換上來的目錄被寫入：%v %v", entries, err)
	}
}

// 乙由 alpha 搬到 beta，搬過去的正文多寫了另一個專案的識別。主線因此不把它當成條目，beta 不送出；
// 但乙仍然在 beta 裡，alpha 的移除要一起等待，否則另一台只收到移除，乙就不見了。拿掉那個識別後兩個檔案一起送出。
func TestMovesIntoEntriesThatAreNotOfferedWaitTogether(t *testing.T) {
	first, second := entryText("m-0001", "decision", "甲題", "原文一", active), entryText("m-0002", "decision", "乙題", "原文二", active)
	a, b, remote := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/alpha.md": first + "\n" + second}) })
	a.use(t)
	put(t, a, map[string]string{"topics/alpha.md": first, "topics/beta.md": strings.Replace(second, "原文二", "原文二 見 project:p-00000000000000cc", 1)})
	for range 2 {
		a.use(t)
		wantContains(t, syncNow(t, exitOK), "topics/beta.md，條目註解無法解析", "topics/alpha.md，有條目與未納入的檔案相同，需一併處理")
		b.use(t)
		syncNow(t, exitOK)
		wantOnce(t, remote)
		wantContains(t, gitText(remote, "show", "main:topics/alpha.md"), "m-0002")
		wantContains(t, b.read(t, "topics/alpha.md"), "m-0002")
	}
	a.use(t)
	put(t, a, map[string]string{"topics/beta.md": second})
	wantMissing(t, syncNow(t, exitOK), "未納入同步")
	b.use(t)
	syncNow(t, exitOK)
	wantOnce(t, remote)
	wantContains(t, b.read(t, "topics/beta.md"), "m-0002")
	wantMissing(t, b.read(t, "topics/alpha.md"), "m-0002")
}

// ---- 不提供內容的條目在同步裡仍然是同一筆（Codex 的四組重現：guard、moved、receive、pair）----

// rawEntry 讓測試照字面寫出註解的欄位，例如把 scope 寫兩次。
func rawEntry(id, title, fields, body string) string {
	return "## " + title + "\n<!-- munin {\"id\":\"" + id + "\",\"kind\":\"decision\"," + fields + ",\"sources\":[\"user:2026-01-05\"],\"status\":\"active\"} -->\n" + body + "\n"
}

// notOffered 是主線不提供內容、但確定它是哪一筆的寫法：註解正確，正文寫著自己範圍以外的專案正式識別。
var notOffered = map[string]struct{ fields, body string }{
	"正文寫著另一個專案的正式識別": {`"scope":["global"]`, " 見 project:p-00000000000000cc"},
}

// brokenComments 是條目註解寫壞的各種寫法。識別都還看得出來，但主線不能確定它是哪一筆；同步不猜，整個停止。
// 每一種把一筆寫法正常的條目改壞一處。
var brokenComments = map[string]func(entry string) string{
	"status 是數字": func(e string) string { return strings.Replace(e, `"status":"active"`, `"status":1`, 1) },
	"level 是數字": func(e string) string {
		return strings.Replace(e, `"status":"active"`, `"status":"active","level":3`, 1)
	},
	"scope 是文字": func(e string) string { return scopeField.ReplaceAllString(e, `"scope":$1`) },
	"sources 是文字": func(e string) string {
		return strings.Replace(e, `"sources":["user:2026-01-05"]`, `"sources":"user:2026-01-05"`, 1)
	},
	"結尾少一個空白":      func(e string) string { return strings.Replace(e, "} -->", "}-->", 1) },
	"開頭多一個空白":      func(e string) string { return strings.Replace(e, "<!-- munin ", "<!--  munin ", 1) },
	"JSON 多一個逗號":   func(e string) string { return strings.Replace(e, `"status":"active"}`, `"status":"active",}`, 1) },
	"標題與註解之間多一行文字": func(e string) string { return strings.Replace(e, "\n<!-- munin ", "\n說明\n<!-- munin ", 1) },
	"scope 寫了兩次":   func(e string) string { return scopeField.ReplaceAllString(e, `"scope":[$1],"scope":[$1]`) },
	"自訂欄位寫著另一個專案": func(e string) string {
		return scopeField.ReplaceAllString(e, `"scope":[$1],"note":"project:p-00000000000000cc"`)
	},
	// 同一欄位寫兩次：讀取以最後一個為準，前一個寫的就被略過
	"id 寫了兩次": func(e string) string { return strings.Replace(e, `{"id":`, `{"id":"m-0f98","id":`, 1) },
	"kind 寫了兩次": func(e string) string {
		return strings.Replace(e, `"kind":"decision"`, `"kind":"rule","kind":"decision"`, 1)
	},
	"status 寫了兩次": func(e string) string {
		return strings.Replace(e, `"status":"active"`, `"status":"archived","status":"active"`, 1)
	},
	"sources 寫了兩次": func(e string) string {
		return strings.Replace(e, `"sources":[`, `"sources":["user:2026-01-04"],"sources":[`, 1)
	},
	// 前面另有一筆正常的條目，這一筆的標題寫壞，它的註解因此併進前一段
	"前面有一筆，這一筆的標題寫成三級": func(e string) string { return fillerEntry + "\n" + strings.Replace(e, "## ", "### ", 1) },
	"前面有一筆，這一筆的標題少了空白": func(e string) string { return fillerEntry + "\n" + strings.Replace(e, "## ", "##", 1) },
	"前面有一筆，這一筆的標題行不見":  func(e string) string { return fillerEntry + "\n" + e[strings.Index(e, "\n")+1:] },
	"正文另有一個條目註解": func(e string) string {
		return e + "<!-- munin {\"id\":\"m-0f99\",\"kind\":\"decision\",\"scope\":[\"global\"]} -->\n"
	},
	// 第二個註解連 munin 都漏了：主線仍認得它是條目註解
	"正文另有一個少了 munin 的條目註解": func(e string) string {
		return e + "<!-- {\"id\":\"m-0000000000000f99\",\"kind\":\"decision\",\"scope\":[\"global\"]} -->\n"
	},
	"正文另有以 munin 開頭的一般註解": func(e string) string { return e + "<!-- munin 之後再整理 -->\n" },
}

var fillerEntry = rawEntry("m-0f77", "前一筆", `"scope":["global"]`, "SYNTHETIC_FILLER")

var scopeField = regexp.MustCompile(`"scope":\[("[^"]*")\]`)

// wantStopped 同步兩次，每次都因為 file 的註解而停止並說明怎麼修；遠端的物件與另一台同步後的檔案都與停止以前相同。
// file 是空字串表示記憶庫有受限的內容，說明只列數量，不說出位置。
func wantStopped(t *testing.T, device, other device, remote, file string) {
	t.Helper()
	state := func() string {
		other.use(t)
		syncNow(t, exitOK, "--project", "none")
		files := other.work(t)
		text := gitIn(t, remote, "rev-list", "--all", "--objects")
		for _, name := range slices.Sorted(maps.Keys(files)) {
			text += name + "\n" + files[name] + "\n"
		}
		device.use(t)
		return text
	}
	before := state()
	for range 2 {
		device.use(t)
		where := file + " 第 "
		if file == "" {
			where = hiddenPlaces(1)
		}
		out := syncNow(t, exitFailed, "--project", "none")
		if wantContains(t, out, stoppedUnsure, where, "請使用者開啟檔案修正後重新執行 munin memory-sync"); file == "" {
			wantMissing(t, out, "行起的段落")
		}
		if after := state(); after != before {
			t.Errorf("同步停止時遠端或另一台仍有變動。\n之前：\n%s\n之後：\n%s", before, after)
		}
	}
}

// countIn 是遠端目前的版本中，註解的識別是 id 的段落數。
func countIn(remote, id string) (count int) {
	for _, name := range strings.Fields(gitText(remote, "ls-tree", "-r", "--name-only", "main")) {
		count += strings.Count(gitText(remote, "show", "main:"+name), `"id":"`+id+`"`)
	}
	return count
}

// guard：受保護的 B 改寫了正文，同時註解變成主線不接受的寫法。新的正文在當次同步就記進保護：
// 之後把它複製成一筆註解正常的新條目，遠端的全部物件與另一台的工作檔都沒有這段文字。
func TestGuardsFollowEntriesThatAreNotOffered(t *testing.T) {
	for name, c := range notOffered {
		t.Run(name, func(t *testing.T) {
			held, other, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
			put(t, held, map[string]string{"decisions/b.md": rawEntry("m-0c01", "乙", c.fields, "SYNTHETIC_NEW_GUARDED"+c.body)})
			syncNow(t, exitOK, "--project", "none")
			put(t, held, map[string]string{"topics/copy.md": plainEntry("m-0c99", "副本", "SYNTHETIC_NEW_GUARDED"+c.body, []string{"user:2026-01-05"})})
			for range 2 {
				syncNow(t, exitOK, "--project", "none")
				wantOnlyHere(t, held, other, remote, "SYNTHETIC_NEW_GUARDED")
			}
		})
	}
}

// moved：乙由 alpha 搬到 beta，搬過去之後主線不把它當成條目。不論什麼時候，遠端與另一台都找得到乙，而且只有一筆；
// 改回正常的寫法之後，乙在 beta。
func TestMovedEntriesThatAreNotOfferedNeverDisappear(t *testing.T) {
	first, second := entryText("m-0001", "decision", "甲題", "原文一", active), rawEntry("m-0002", "乙題", `"scope":["global"]`, "原文二")
	for name, c := range notOffered {
		t.Run(name, func(t *testing.T) {
			a, b, remote := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/alpha.md": first + "\n" + second}) })
			check := func(step string) {
				t.Helper()
				a.use(t)
				syncNow(t, exitOK)
				b.use(t)
				syncNow(t, exitOK)
				held := 0
				for _, text := range b.work(t) {
					held += strings.Count(text, `"id":"m-0002"`)
				}
				if on := countIn(remote, "m-0002"); on != 1 || held != 1 {
					t.Errorf("%s：遠端有 %d 筆乙，另一台有 %d 筆，都應該恰好一筆", step, on, held)
				}
			}
			a.use(t)
			put(t, a, map[string]string{"topics/alpha.md": first, "topics/beta.md": rawEntry("m-0002", "乙題", c.fields, "原文二"+c.body)})
			check("搬移後第一次同步")
			check("第二次同步")
			a.use(t)
			put(t, a, map[string]string{"topics/beta.md": second})
			check("改回正常的寫法")
			wantContains(t, gitText(remote, "show", "main:topics/beta.md"), "m-0002")
		})
	}
}

// receive 與 pair：兩台各自在不同的檔案新增同一個識別。甲先送出正常的一筆（現值或已封存），乙的那一筆主線不當成條目。
// 乙同步兩次，再改回正常的寫法並同步：不論什麼時候，乙的工作檔與遠端都不會有兩筆相同識別的條目；
// 最後照衝突的規則留下原識別的一筆，另一方以不同的識別保留，兩台一致。
func TestSameIdentifierAddedTwiceNeverStaysTwice(t *testing.T) {
	for name, c := range notOffered {
		for _, status := range []string{"active", "archived"} {
			t.Run(name+"/甲的那一筆是 "+status, func(t *testing.T) {
				a, b, remote := twoDevices(t, nil)
				a.use(t)
				put(t, a, map[string]string{"topics/from-a.md": strings.Replace(rawEntry("m-0002", "乙題", `"scope":["global"]`, "SYNTHETIC_FROM_A"), `"status":"active"`, `"status":"`+status+`"`, 1)})
				syncNow(t, exitOK)
				check := func(step string) {
					t.Helper()
					b.use(t)
					syncNow(t, exitOK)
					mine := 0
					for _, text := range b.work(t) {
						mine += strings.Count(text, `"id":"m-0002"`)
					}
					if on := countIn(remote, "m-0002"); on > 1 || mine > 1 {
						t.Errorf("%s：遠端有 %d 筆 m-0002，乙的工作檔有 %d 筆，都不該超過一筆", step, on, mine)
					}
				}
				b.use(t)
				put(t, b, map[string]string{"topics/from-b.md": rawEntry("m-0002", "乙題", c.fields, "SYNTHETIC_FROM_B"+c.body)})
				check("乙第一次同步")
				check("乙第二次同步")
				text, _ := b.text("topics/from-b.md") // 就地拿掉造成拒絕的寫法；這一筆已另存為待確認時，那些寫法可能已經不在
				put(t, b, map[string]string{"topics/from-b.md": strings.ReplaceAll(text, " 見 project:p-00000000000000cc", "")})
				check("乙改回正常的寫法")
				check("再同步一次")
				a.use(t)
				syncNow(t, exitOK)
				if on := countIn(remote, "m-0002"); on != 1 {
					t.Errorf("最後遠端有 %d 筆 m-0002，應該恰好一筆", on)
				}
				all := published(t, remote)
				wantContains(t, all, "SYNTHETIC_FROM_A", "SYNTHETIC_FROM_B", "sync:conflict")
				for _, name := range []string{"topics/from-a.md", "topics/from-b.md"} {
					mine, _ := a.text(name)
					theirs, _ := b.text(name)
					if mine != theirs {
						t.Errorf("兩台的 %s 不同：\n%s\n----\n%s", name, mine, theirs)
					}
				}
			})
		}
	}
}

// 遠端位址含隔離專案的識別時不顯示，也不把替代的文字放進要使用者執行的命令：訊息改請使用者自己查出實際位址再確認。
// 照訊息做（查出位址，以它加上 --confirm）之後可以接上遠端。
func TestRemoteAddressesNamingIsolatedProjectsStayConfirmable(t *testing.T) {
	d := newDevice(t, "agents-memory")
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	remote := filepath.Join(t.TempDir(), isolatedProject, "private.git")
	if err := os.MkdirAll(filepath.Dir(remote), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, filepath.Dir(remote), "init", "-q", "--bare", remote)
	syncNow(t, exitOK, "--project", "none") // 先建立本機 Git
	d.git(t, "remote", "add", "origin", remote)
	for _, args := range [][]string{{"--remote", "origin"}, {}, {"--remote", remote}} {
		out := syncNow(t, exitNeedsConfirm, append([]string{"--project", "none"}, args...)...)
		wantContains(t, out, "位址含受限專案的名稱，不在這裡顯示", "git ls-remote --get-url", "munin memory-sync --remote <實際位址> --confirm")
		wantMissing(t, out, isolatedProject, "--remote 記憶庫內的檔案", `--remote "記憶庫內的檔案`)
	}
	actual := strings.TrimSpace(d.git(t, "ls-remote", "--get-url", "origin"))
	wantContains(t, syncNow(t, exitOK, "--project", "none", "--remote", actual, "--confirm"), "遠端：已同步")
}

// private/ 之下每一個一般檔案，不分名稱與深度，都取出段落與識別來比對：其中一段被複製到共用位置，
// 或共用的條目以 memory: 引用其中的識別時，都留在這台電腦。不是文字的檔案只比對整份，不因此停止同步。
func TestEveryPrivateFileIsCompared(t *testing.T) {
	note := "# 筆記\nSYNTHETIC_HEAD\n\n## 段落\nSYNTHETIC_SEGMENT\n\n" + plainEntry("m-0c21", "私事", "SYNTHETIC_ENTRY", []string{"user:2026-01-05"})
	for _, name := range []string{"n.md", "n.txt", "n.markdown", "note", ".a.md", ".hidden/n.md", "deep/.x/y.txt"} {
		t.Run(name, func(t *testing.T) {
			device, other, remote := twoDevices(t, nil)
			device.use(t)
			put(t, device, map[string]string{
				"private/" + name: note, "private/plain.txt": "## 不是條目\n<!-- 之後再整理 -->\n",
				"topics/seg.md": "# 共用\n\n## 段落\nSYNTHETIC_SEGMENT\n", "topics/same.md": "## 換了標題\n<!-- munin {\"id\":\"m-0c30\",\"kind\":\"decision\",\"scope\":[\"global\"],\"sources\":[\"user:2026-01-05\"],\"status\":\"active\"} -->\nSYNTHETIC_ENTRY\n",
				"decisions/e.md":  plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"memory:m-0c21"}),
				"topics/plain.md": plainEntry("m-0c22", "一般", "SYNTHETIC_KEEP", []string{"user:2026-01-05"}),
			})
			if err := os.WriteFile(filepath.Join(device.library, "private", "blob.bin"), []byte{0xff, 0xfe, 0x00, 0x80}, 0o600); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				device.use(t)
				syncNow(t, exitOK)
				other.use(t)
				syncNow(t, exitOK)
			}
			all := published(t, remote)
			wantMissing(t, all, "SYNTHETIC_SEGMENT", "SYNTHETIC_ENTRY", "SYNTHETIC_E", "SYNTHETIC_HEAD")
			wantContains(t, all, "SYNTHETIC_KEEP")
		})
	}
}

// 搬移的說明列出真正離開記憶庫的那個連結，不是它之下的檔案：topics/sub 換成指向庫外目錄的連結後，
// 原本在其中的兩個檔案都只讓 topics/sub 出現一次。
func TestMoveNoticesNameTheLinkItself(t *testing.T) {
	first, second := entryText("m-0001", "decision", "甲題", "原文一", active), entryText("m-0002", "decision", "乙題", "原文二", active)
	a, _, remote := twoDevices(t, func(a device) {
		put(t, a, map[string]string{"topics/alpha.md": first + "\n" + second, "topics/sub/x.md": "# 一\n", "topics/sub/y.md": "# 二\n"})
	})
	a.use(t)
	if err := os.RemoveAll(filepath.Join(a.library, "topics", "sub")); err != nil {
		t.Fatal(err)
	}
	linkTo(t, a, t.TempDir(), "topics/sub")
	put(t, a, map[string]string{"topics/alpha.md": first})
	out := syncNow(t, exitOK)
	wantContains(t, out, "有連結指向記憶庫以外（topics/sub），")
	wantMissing(t, out, "topics/sub/x.md，有連結", "（topics/sub/x.md")
	wantContains(t, gitText(remote, "show", "main:topics/alpha.md"), "m-0002")
}

// 其他設備送來的條目與這台不提供內容的一筆識別相同時，兩方無法合併：對方的檔案先不套用並說明原因，這台的檔案不變。
func TestIncomingEntriesPairedWithOnesNotOfferedWait(t *testing.T) {
	for name, c := range notOffered {
		t.Run(name, func(t *testing.T) {
			a, b, _ := twoDevices(t, nil)
			a.use(t)
			put(t, a, map[string]string{"topics/from-a.md": rawEntry("m-0002", "乙題", `"scope":["global"]`, "SYNTHETIC_FROM_A")})
			syncNow(t, exitOK)
			b.use(t)
			mine := rawEntry("m-0002", "乙題", c.fields, "SYNTHETIC_FROM_B"+c.body)
			put(t, b, map[string]string{"topics/from-b.md": mine})
			for range 2 {
				wantContains(t, syncNow(t, exitOK), untouched+"topics/from-a.md，其中一筆條目與這台另一筆識別相同", "修正那一筆之後重新同步")
				if _, exists := b.text("topics/from-a.md"); exists {
					t.Error("對方的檔案在無法合併時仍然寫入")
				}
				wantTrimmed(t, b.read(t, "topics/from-b.md"), mine)
			}
		})
	}
}

// ---- 條目註解寫壞時不猜它是哪一筆，整個同步停止（Codex 的 guard、moved、pair、source 與 Claude 的各種寫法）----

// guard：受保護的 B 改寫了正文，同時註解寫壞。同步停止，新的正文沒有離開；修好註解後，新的正文記進保護，複製成另一筆也不同步。
func TestBrokenCommentsStopBeforeGuardsAreLost(t *testing.T) {
	for name, broken := range brokenComments {
		t.Run(name, func(t *testing.T) {
			held, other, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
			rewritten := rawEntry("m-0c01", "乙", `"scope":["global"]`, "SYNTHETIC_NEW_GUARDED")
			put(t, held, map[string]string{"decisions/b.md": broken(rewritten),
				"topics/copy.md": plainEntry("m-0c99", "副本", "SYNTHETIC_NEW_GUARDED", []string{"user:2026-01-05"})})
			wantStopped(t, held, other, remote, "") // 受保護的內容在正常同步時只列數量，停止的說明也不指出它在哪個檔案
			wantOnlyHere(t, held, other, remote, "SYNTHETIC_NEW_GUARDED")
			put(t, held, map[string]string{"decisions/b.md": rewritten})
			for range 2 {
				syncNow(t, exitOK, "--project", "none")
				wantOnlyHere(t, held, other, remote, "SYNTHETIC_NEW_GUARDED")
			}
		})
	}
}

// moved：乙由 alpha 搬到 beta，搬過去的註解寫壞。同步停止，遠端與另一台仍是搬移以前的樣子；修好後乙在 beta，恰好一筆。
func TestBrokenCommentsStopBeforeMovesAreSplit(t *testing.T) {
	first, second := entryText("m-0001", "decision", "甲題", "原文一", active), rawEntry("m-0002", "乙題", `"scope":["global"]`, "原文二")
	for name, broken := range brokenComments {
		t.Run(name, func(t *testing.T) {
			a, b, remote := twoDevices(t, func(a device) { put(t, a, map[string]string{"topics/alpha.md": first + "\n" + second}) })
			a.use(t)
			put(t, a, map[string]string{"topics/alpha.md": first, "topics/beta.md": broken(second)})
			wantStopped(t, a, b, remote, "topics/beta.md")
			wantContains(t, gitText(remote, "show", "main:topics/alpha.md"), "m-0002")
			put(t, a, map[string]string{"topics/beta.md": second})
			for range 2 {
				a.use(t)
				syncNow(t, exitOK)
				b.use(t)
				syncNow(t, exitOK)
			}
			if on := countIn(remote, "m-0002"); on != 1 {
				t.Errorf("修好後遠端有 %d 筆乙，應該恰好一筆", on)
			}
			wantContains(t, b.read(t, "topics/beta.md"), "m-0002")
			wantMissing(t, b.read(t, "topics/alpha.md"), "m-0002")
		})
	}
}

// pair：兩台各自在不同的檔案新增同一個識別，乙的那一筆註解寫壞。乙的同步停止，沒有取得甲的檔案，工作檔與遠端都只有一筆；
// 修好後照衝突的規則留下原識別的一筆，另一方以不同的識別成為待確認，兩台一致。
func TestBrokenCommentsStopBeforeIdentifiersDouble(t *testing.T) {
	for name, broken := range brokenComments {
		t.Run(name, func(t *testing.T) {
			a, b, remote := twoDevices(t, nil)
			a.use(t)
			put(t, a, map[string]string{"topics/from-a.md": rawEntry("m-0002", "乙題", `"scope":["global"]`, "SYNTHETIC_FROM_A")})
			syncNow(t, exitOK)
			mine := rawEntry("m-0002", "乙題", `"scope":["global"]`, "SYNTHETIC_FROM_B")
			b.use(t)
			put(t, b, map[string]string{"topics/from-b.md": broken(mine)})
			for range 2 {
				wantContains(t, syncNow(t, exitFailed), stoppedUnsure, "topics/from-b.md 第 ")
				if _, exists := b.text("topics/from-a.md"); exists || countIn(remote, "m-0002") != 1 {
					t.Errorf("同步停止時仍然套用了甲的檔案 %t，遠端有 %d 筆 m-0002", exists, countIn(remote, "m-0002"))
				}
			}
			put(t, b, map[string]string{"topics/from-b.md": mine})
			for range 2 {
				b.use(t)
				syncNow(t, exitOK)
				a.use(t)
				syncNow(t, exitOK)
			}
			if on := countIn(remote, "m-0002"); on != 1 {
				t.Errorf("修好後遠端有 %d 筆 m-0002，應該恰好一筆", on)
			}
			wantContains(t, published(t, remote), "SYNTHETIC_FROM_A", "SYNTHETIC_FROM_B", "sync:conflict")
			for _, name := range []string{"topics/from-a.md", "topics/from-b.md"} {
				left, _ := a.text(name)
				right, _ := b.text(name)
				if left != right {
					t.Errorf("兩台的 %s 不同：\n%s\n----\n%s", name, left, right)
				}
			}
		})
	}
}

// source：X 屬於隔離的專案，註解寫壞；E 以 memory: 引用它。同步停止，E 沒有送出；修好後 X 與 E 照授權受限，一般的對照檔送出。
func TestBrokenCommentsStopBeforeLimitsAreLost(t *testing.T) {
	const id = "m-0000000000000f01"
	x := rawEntry(id, "受限", `"scope":["project:`+isolatedProject+`"]`, "SYNTHETIC_X")
	for name, broken := range brokenComments {
		t.Run(name, func(t *testing.T) {
			device, other, remote := twoDevices(t, nil)
			device.use(t)
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			put(t, device, map[string]string{"topics/x.md": broken(x), "decisions/e.md": plainEntry("m-0f02", "戊", "SYNTHETIC_E", []string{"memory:" + id}),
				"topics/plain.md": plainEntry("m-0f03", "一般", "SYNTHETIC_KEEP", []string{"user:2026-01-05"})})
			wantStopped(t, device, other, remote, "") // X 寫著隔離的專案，說明不說出它在哪個檔案
			wantMissing(t, syncNow(t, exitFailed, "--project", "none"), "topics/x.md")
			wantMissing(t, published(t, remote), "SYNTHETIC_X", "SYNTHETIC_E", "SYNTHETIC_KEEP")
			put(t, device, map[string]string{"topics/x.md": x})
			for range 2 {
				device.use(t)
				syncNow(t, exitOK, "--project", "none")
				other.use(t)
				syncNow(t, exitOK, "--project", "none")
			}
			all := published(t, remote)
			wantMissing(t, all, "SYNTHETIC_X", "SYNTHETIC_E")
			wantContains(t, all, "SYNTHETIC_KEEP")
			if _, exists := other.text("decisions/e.md"); exists {
				t.Error("修好後第二台仍取得引用隔離來源的 E")
			}
		})
	}
}

// private/ 之下的檔案也一樣，不分名稱：註解寫壞時同步停止並指出檔案。一般的 HTML 註解不受影響。
func TestBrokenCommentsUnderPrivateStopTheSync(t *testing.T) {
	entry := rawEntry("m-0c21", "私事", `"scope":["global"]`, "SYNTHETIC_ENTRY")
	for _, name := range []string{"private/n.md", "private/n.txt", "private/.hidden/n.md", "private/deep/.x/note"} {
		t.Run(name, func(t *testing.T) {
			device, other, remote := twoDevices(t, nil)
			device.use(t)
			put(t, device, map[string]string{name: brokenComments["status 是數字"](entry), "private/plain.txt": "## 不是條目\n<!-- 之後再整理 -->\n",
				"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"memory:m-0c21"})})
			wantStopped(t, device, other, remote, name)
			put(t, device, map[string]string{name: entry})
			syncNow(t, exitOK, "--project", "none")
			wantMissing(t, published(t, remote), "SYNTHETIC_E", "SYNTHETIC_ENTRY")
		})
	}
}

// 停止的說明不引用段落的標題與正文（它的範圍無從得知），以行數指出是哪一段。記憶庫一有隔離的對象，就只說有幾處：
// 兩個檔案都不指出，包含沒有寫著任何識別的那一個。
func TestBrokenCommentNoticesDoNotQuoteContent(t *testing.T) {
	device, _, _ := twoDevices(t, nil)
	device.use(t)
	broken := brokenComments["scope 是文字"](rawEntry("m-0c21", "SYNTHETIC_TITLE", `"scope":["global"]`, "SYNTHETIC_BODY"))
	put(t, device, map[string]string{"topics/open.md": "# 開頭\n\n說明\n\n" + broken, "decisions/x " + isolatedProject + ".md": broken})
	out := syncNow(t, exitFailed, "--project", "none")
	wantContains(t, out, stoppedUnsure, "topics/open.md 第 5 行起的段落（註解無法解析）", "decisions/x "+isolatedProject+".md 第 1 行起的段落（註解無法解析）")
	wantMissing(t, out, "SYNTHETIC_TITLE", "SYNTHETIC_BODY", "不指出位置")
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	out = syncNow(t, exitFailed, "--project", "none")
	wantContains(t, out, stoppedUnsure, hiddenPlaces(2))
	wantMissing(t, out, "SYNTHETIC_TITLE", "SYNTHETIC_BODY", isolatedProject, "open.md", "行起的段落")
}

// 匯入時只記在這台電腦的限制，同步與讀取用同一個判斷：歷史索引與以 memory: 引用它的條目都不送出。
// 沿用主線的 newHereOnly：索引檔上只有乙，匯入紀錄另外記著隔離的甲。三格：限制只在本機紀錄、
// 把索引檔的範圍手動改成全域、匯入紀錄損壞（同步停止並說明要修復哪個檔案）。
func TestSyncAppliesImportLimitsRecordedHere(t *testing.T) {
	for _, name := range []string{"限制只在本機紀錄", "索引檔的範圍手動改成全域", "匯入紀錄損壞"} {
		t.Run(name, func(t *testing.T) {
			h := newHereOnly(t, "isolated", name == "索引檔的範圍手動改成全域", false)
			library := h.path("agents-memory")
			index := filepath.Join(library, "history", "2026-02.md")
			if name == "索引檔的範圍手動改成全域" {
				text := readFile(t, index)
				from := strings.Index(text, `"scope":[`)
				to := from + strings.Index(text[from:], "]") + 1
				write(t, index, text[:from]+`"scope":["global"]`+text[to:])
			}
			write(t, filepath.Join(library, "decisions", "e.md"), plainEntry("m-00000000000c0e06", "戊", "SYNTHETIC_E", []string{"memory:" + h.index.ID}))
			write(t, filepath.Join(library, "topics", "plain.md"), plainEntry("m-00000000000c0e07", "一般", "SYNTHETIC_KEEP", []string{"user:2026-01-05"}))
			remote := filepath.Join(t.TempDir(), "private.git")
			gitIn(t, filepath.Dir(remote), "init", "-q", "--bare", remote)
			h.ok(exitOK, "memory-sync", "--remote", remote, "--confirm")
			sent := func() string {
				return gitText(remote, "ls-tree", "-r", "--name-only", "main") + gitText(remote, "log", "-p", "--all")
			}
			wantMissing(t, sent(), "history/2026-02.md", "claude-chat:", "SYNTHETIC_E")
			wantContains(t, sent(), "SYNTHETIC_KEEP")
			if name != "匯入紀錄損壞" {
				return
			}
			h.relax() // 即使之後解除限制，紀錄讀不出來時仍不能照不完整的授權送出
			write(t, h.record, "{")
			before := gitText(remote, "rev-list", "--all")
			_, out := h.run("memory-sync")
			wantContains(t, out, "匯入紀錄 import-record.json 無法讀取", "同步因此停止", "修復本機狀態目錄")
			if gitText(remote, "rev-list", "--all") != before {
				t.Error("匯入紀錄損壞時仍然推送")
			}
			wantMissing(t, sent(), "history/2026-02.md", "claude-chat:", "SYNTHETIC_E")
		})
	}
}

// 無法合併的一對裡，對方的檔案屬於這台隔離的專案時，照授權的規則只列數量，不說出它的名稱。
func TestUnmergeablePairsDoNotNameRestrictedFiles(t *testing.T) {
	a, b, _ := twoDevices(t, nil)
	a.use(t)
	put(t, a, map[string]string{"topics/synthetic-sensitive.md": rawEntry("m-0002", "乙題", `"scope":["project:`+isolatedProject+`"]`, "SYNTHETIC_FROM_A")})
	syncNow(t, exitOK)
	b.use(t)
	memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
	put(t, b, map[string]string{"topics/local.md": rawEntry("m-0002", "乙題", `"scope":["global"]`, "SYNTHETIC_FROM_B 見 project:p-00000000000000cc")})
	for range 2 {
		out := syncNow(t, exitOK, "--project", "none")
		wantContains(t, out, "受授權限制")
		wantMissing(t, out, "synthetic-sensitive", "SYNTHETIC_FROM_A")
		if _, exists := b.text("topics/synthetic-sensitive.md"); exists {
			t.Error("隔離專案的檔案被寫入")
		}
	}
}

// private/ 之下任何名稱的檔案，其中的識別都記進這台的來源紀錄：先同步，再刪除那個檔案，之後才新增以 memory: 引用它的條目，
// 仍然留在這台電腦。
func TestPrivateIdentifiersOutliveTheirFiles(t *testing.T) {
	for _, name := range []string{"private/a.md", "private/a.txt", "private/.hidden/a.md", "private/deep/.dir/note"} {
		t.Run(name, func(t *testing.T) {
			device, other, remote := twoDevices(t, nil)
			device.use(t)
			put(t, device, map[string]string{name: plainEntry("m-0c21", "私事", "SYNTHETIC_ENTRY", []string{"user:2026-01-05"})})
			syncNow(t, exitOK)
			remove(t, device, name)
			put(t, device, map[string]string{"decisions/e.md": plainEntry("m-0c06", "戊", "SYNTHETIC_E", []string{"memory:m-0c21"}),
				"topics/plain.md": plainEntry("m-0c22", "一般", "SYNTHETIC_KEEP", []string{"user:2026-01-05"})})
			for range 2 {
				device.use(t)
				syncNow(t, exitOK)
				other.use(t)
				syncNow(t, exitOK)
			}
			all := published(t, remote)
			wantMissing(t, all, "SYNTHETIC_E")
			wantContains(t, all, "SYNTHETIC_KEEP")
			if _, exists := other.text("decisions/e.md"); exists {
				t.Error("第二台取得了引用本機限定識別的 E")
			}
		})
	}
}

// 界線：寫壞的註解只在 Git 的其他位置（手動提交）時，同步不停止。那個檔案的位置視為本機限定，以它為來源的內容不同步；
// 寫壞的註解上的識別不追蹤，以 memory: 引用那個識別的內容照常同步（文件記載的界線）。
func TestBrokenCommentsInGitKeepTheirFileLocal(t *testing.T) {
	broken := brokenComments["status 是數字"](rawEntry("m-0c01", "乙", `"scope":["global"]`, "SYNTHETIC_M"))
	for _, place := range []string{"索引", "分支", "歷史"} {
		t.Run(place, func(t *testing.T) {
			held, other, remote := twoDevices(t, nil)
			held.use(t)
			memoryAccess(t, exitOK, "--limit", syncforms.Project+"=isolated") // 這台有需要保護的對象時才會追蹤來源
			putVersion(t, held, place, broken)
			put(t, held, map[string]string{
				"decisions/file.md": plainEntry("m-0c06", "檔案", "SYNTHETIC_BY_FILE", []string{"file:decisions/b.md"}),
				"decisions/id.md":   plainEntry("m-0c07", "識別", "SYNTHETIC_BY_ID", []string{"memory:m-0c01"}),
			})
			for range 2 {
				held.use(t)
				runMunin("memory-sync", "--project", "none") // 暫存區的那一格會請使用者決定未送出的提交，不影響這裡的判準
				other.use(t)
				syncNow(t, exitOK, "--project", "none")
			}
			all := published(t, remote)
			wantMissing(t, all, "SYNTHETIC_BY_FILE", "SYNTHETIC_M")
			if _, exists := other.text("decisions/file.md"); exists {
				t.Error("第二台取得了以那個檔案為來源的條目")
			}
		})
	}
}

// 「這個檔案有沒有無法確定身分的條目註解」在每個位置用同一個判斷。只在 Git 的提交裡、工作檔已經移走時不停止，
// 但那個提交的內容不送出；由另一台手動推送來的不寫進這台的工作目錄，完整同步與讀取觸發的取得都一樣，之後的同步也不因此停止。
// 四種寫法都是主線認得、舊的另一套辨認認不出來的；這台沒有任何隔離設定，也沒有本機限定的內容。
func TestBrokenCommentsInGitAreNeitherSentNorApplied(t *testing.T) {
	entry := rawEntry("m-0000000000000f01", "乙", `"scope":["global"]`, "SYNTHETIC_MUST_STAY")
	author := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid"}
	for name, text := range map[string]string{
		"標記拼成 muninn":  strings.Replace(entry, "<!-- munin ", "<!-- muninn ", 1),
		"拿掉 munin":     strings.Replace(entry, "<!-- munin ", "<!-- ", 1),
		"少了驚嘆號":        strings.Replace(entry, "<!-- munin ", "<-- munin ", 1),
		"munin 後面少了空白": strings.Replace(entry, "<!-- munin ", "<!-- munin", 1),
	} {
		for _, way := range []string{"既有提交的送出", "完整同步的接收", "讀取觸發的接收"} {
			t.Run(name+"/"+way, func(t *testing.T) {
				a, b, remote := twoDevices(t, nil)
				a.use(t)
				put(t, a, map[string]string{"topics/x.md": text, "topics/plain.md": plainEntry("m-0c22", "一般", "SYNTHETIC_KEEP", []string{"user:2026-01-05"})})
				wantContains(t, syncNow(t, exitFailed), stoppedUnsure) // 還在工作檔時整個同步停止
				a.git(t, "add", "-f", "topics/x.md")
				a.git(t, append(slices.Clone(author), "commit", "-qm", "synthetic")...)
				if way == "既有提交的送出" {
					remove(t, a, "topics/x.md")
					for range 2 {
						runMunin("memory-sync") // 會請使用者決定未送出的提交
						wantMissing(t, published(t, remote), "SYNTHETIC_MUST_STAY")
					}
					return
				}
				a.git(t, "push", "-q", "origin", "HEAD:main") // 另一台繞過 Munin 手動推送
				b.use(t)
				command := "memory-sync"
				if way == "讀取觸發的接收" {
					command = "memory-read"
				}
				for range 2 {
					if code, out := runMunin(command); code != exitOK {
						t.Errorf("%s 結束碼 %d：\n%s", command, code, out)
					}
					if _, exists := b.text("topics/x.md"); exists {
						t.Fatal("另一台送來的壞註解被寫進工作目錄")
					}
				}
			})
		}
	}
}

// 以 munin 開頭的一般註解與條目註解只差在內容。放在共用的 Markdown、private/ 的 Markdown 或 private/ 的其他文字檔，
// 處理都相同：無法確定，整個同步停止；改成一般的 HTML 註解後照常同步。
func TestMuninCommentsThatAreNotEntriesStopEverywhere(t *testing.T) {
	for _, name := range []string{"topics/simple.md", "private/simple.md", "private/simple.txt"} {
		t.Run(name, func(t *testing.T) {
			device, other, remote := twoDevices(t, nil)
			device.use(t)
			put(t, device, map[string]string{name: "## 筆記\n<!-- munin 之後再整理 -->\n合成。\n",
				"topics/plain.md": plainEntry("m-0c22", "一般", "SYNTHETIC_KEEP", []string{"user:2026-01-05"})})
			wantStopped(t, device, other, remote, name)
			wantContains(t, syncNow(t, exitFailed, "--project", "none"), name+" 第 1 行起的段落（以 munin 開頭的註解不是條目註解）")
			put(t, device, map[string]string{name: "## 筆記\n<!-- 之後再整理 -->\n合成。\n"})
			syncNow(t, exitOK, "--project", "none")
			wantContains(t, published(t, remote), "SYNTHETIC_KEEP")
		})
	}
}

// 能不能指出位置，不看寫壞的註解裡寫了什麼：記憶庫有任何受限的內容或生效的隔離時，每一處都只列數量，連同時寫壞的一般檔案也不指出。
// 各格是歷輪找到的寫法：同檔另有受限的條目、間接引用（memory:、file:，檔名含空白、./ 開頭、帶錨點）、全形、JSON 跳脫、
// 單引號、沒有引號。「先同步過」表示寫壞以前已經同步一次、留下來源紀錄；沒有時是第一次同步就遇到寫壞的註解。
func TestStopNoticesHideEveryPlaceWhenAnythingIsRestricted(t *testing.T) {
	broken := brokenComments["status 是數字"]
	bad := func(old, new string) string {
		return strings.Replace(broken(rawEntry("m-0f02", "一般", `"scope":["global"]`, "SYNTHETIC_Y")), old, new, 1)
	}
	isolated := func(name string) map[string]string {
		return map[string]string{name: rawEntry("m-0000000000000f01", "受限", `"scope":["project:`+isolatedProject+`"]`, "SYNTHETIC_X")}
	}
	x := isolated("topics/x.md")
	from := func(source string) string { return bad(`["user:2026-01-05"]`, source) }
	cases := map[string]struct {
		limit, text string
		more        map[string]string
	}{
		"同檔另有隔離專案的條目":      {"project:" + isolatedProject, rawEntry("m-0f01", "受限", `"scope":["project:`+isolatedProject+`"]`, "SYNTHETIC_X") + "\n" + bad("", ""), nil},
		"壞掉的段落寫著隔離的帳號":     {"account:codex/work", bad(`["global"]`, `["account:codex/work"]`), nil},
		"同檔的條目引用隔離專案的條目":   {"project:" + isolatedProject, plainEntry("m-0f03", "引用", "SYNTHETIC_CITING", []string{"memory:m-0000000000000f01"}) + "\n" + bad("", ""), x},
		"同檔的條目引用隔離專案的檔案":   {"project:" + isolatedProject, plainEntry("m-0f03", "引用", "SYNTHETIC_CITING", []string{"file:topics/x.md"}) + "\n" + bad("", ""), x},
		"壞掉的段落引用隔離專案的條目":   {"project:" + isolatedProject, from(`["memory:m-0000000000000f01"]`), x},
		"壞掉的段落以 ./ 開頭引用檔案": {"project:" + isolatedProject, from(`["file:./topics/x.md"]`), x},
		"壞掉的段落引用檔案的錨點":     {"project:" + isolatedProject, from(`["file:topics/x.md#受限"]`), x},
		"來源以單引號寫成":         {"project:" + isolatedProject, from(`['file:topics/x.md']`), x},
		"帳號以全形冒號寫成":        {"account:codex/work", bad(`["global"]`, `["account：codex/work"]`), nil},
		"帳號以 JSON 跳脫寫成":    {"account:codex/work", bad(`["global"]`, `["\u0061ccount:codex/work"]`), nil},
		"來源是隔離的 AI 的對話":    {"ai:codex", from(`["codex:synthetic-0001"]`), nil},
		"隔離的 AI 以單引號寫成":    {"ai:codex", from(`['codex:synthetic-0001']`), nil},
		"隔離的 AI 沒有引號":      {"ai:codex", from(`[codex:synthetic-0001]`), nil},
	}
	for _, name := range []string{"x.md", "x space.md", "x  double.md", "名字 乙.md"} { // 被引用的檔名含空白時也一樣
		cases["壞掉的段落引用 "+name] = struct {
			limit, text string
			more        map[string]string
		}{"project:" + isolatedProject, from(`["file:topics/` + name + `"]`), isolated("topics/" + name)}
	}
	for name, c := range cases {
		for _, synced := range []bool{false, true} {
			if synced && (strings.Contains(c.text, "['") || strings.Contains(c.text, "[codex")) {
				continue // 這兩種寫法只改回 status 仍不是合格的 JSON，沒有「寫壞以前」的版本可以先同步
			}
			t.Run(fmt.Sprintf("%s/先同步過=%t", name, synced), func(t *testing.T) {
				device, other, remote := twoDevices(t, nil)
				device.use(t)
				memoryAccess(t, exitOK, "--limit", c.limit+"=isolated")
				put(t, device, c.more)
				// 有帳號或 AI 被隔離時，對話須表明自己是另一個才能同步
				sync := func() (int, string) {
					return runMunin("memory-sync", "--project", "none", "--ai", "claude", "--account", "claude/self")
				}
				if synced {
					put(t, device, map[string]string{"topics/synthetic-sensitive.md": strings.Replace(c.text, `"status":1`, `"status":"active"`, 1)})
					if code, out := sync(); code != exitOK {
						t.Fatalf("結束碼 %d：\n%s", code, out)
					}
				}
				state := func() string { // 遠端的全部物件，加上第二台同步之後的工作檔
					other.use(t)
					syncNow(t, exitOK)
					files := other.work(t)
					text := gitIn(t, remote, "rev-list", "--all", "--objects")
					for _, name := range slices.Sorted(maps.Keys(files)) {
						text += name + "\n" + files[name] + "\n"
					}
					device.use(t)
					return text
				}
				before := state()
				put(t, device, map[string]string{"topics/synthetic-sensitive.md": c.text, // 同時寫壞的一般檔案也不指出
					"topics/open.md": broken(rawEntry("m-0f09", "公開", `"scope":["global"]`, "SYNTHETIC_OPEN"))})
				code, out := sync()
				if code != exitFailed {
					t.Fatalf("結束碼 %d，預期停止：\n%s", code, out)
				}
				wantContains(t, out, stoppedUnsure, hiddenPlaces(2))
				wantMissing(t, out, "synthetic-sensitive", "open.md", "x.md", "space", "double", "名字", "行起的段落")
				if after := state(); after != before {
					t.Errorf("同步停止時遠端或第二台仍有變動。\n之前：\n%s\n之後：\n%s", before, after)
				}
				all := published(t, remote)
				wantMissing(t, all, "SYNTHETIC_X", "SYNTHETIC_OPEN", `"status":1`)
				if !synced { // 沒有先同步過的版本，正文與引用的條目都不該在遠端
					wantMissing(t, all, "SYNTHETIC_Y", "SYNTHETIC_CITING")
				}
			})
		}
	}
}

// 受保護的內容（限制的原因已經遺失，只留在這台）也是受限的內容：有保護紀錄時一律只列數量，不論這台現在有沒有隔離的對象。
// 「沒有隔離設定」那一格的來源原本是本機限定，保護成立之後把授權設定全部解除：這時只剩保護紀錄說明有受限的內容。
func TestStopNoticesHideEveryPlaceWhenAnythingIsProtected(t *testing.T) {
	for name, private := range map[string]bool{"有隔離的專案": false, "沒有隔離設定": true} {
		t.Run(name, func(t *testing.T) {
			held, other, remote := guardedLibrary(t, private, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
			if private {
				for _, id := range []string{isolatedProject, readOnlyProject} {
					memoryAccess(t, exitOK, "--confirm", "--limit", "project:"+id+"=read-write")
				}
				wantContains(t, syncNow(t, exitOK, "--project", "none"), "受授權限制") // 保護仍然有效
			}
			text, _ := held.text("decisions/b.md")
			broken := brokenComments["status 是數字"](rawEntry("m-0f02", "一般", `"scope":["global"]`, "SYNTHETIC_Y"))
			put(t, held, map[string]string{"decisions/b.md": text + "\n" + broken, "topics/copy.md": "## 乙\nSYNTHETIC_B\n\n" + broken}) // copy.md 另有受保護內容的手寫副本
			out := syncNow(t, exitFailed, "--project", "none")
			wantContains(t, out, stoppedUnsure, hiddenPlaces(2))
			wantMissing(t, out, "decisions/b.md", "topics/copy.md", "行起的段落")
			wantOnlyHere(t, held, other, remote, "SYNTHETIC_B", "SYNTHETIC_Y")
		})
	}
}

// 一個檔案有很多處無法確定時，說明只列出前 20 處，其餘只說數量；做法仍在說明的前面。
func TestStopNoticesListOnlyTheFirstPlaces(t *testing.T) {
	device, _, _ := twoDevices(t, nil)
	device.use(t)
	put(t, device, map[string]string{"topics/many.md": strings.Repeat("## 筆記\n<!-- munin 之後再整理 -->\n", 3000)})
	out := syncNow(t, exitFailed, "--project", "none")
	wantContains(t, out, stoppedUnsure, "topics/many.md 第 1 行起的段落", "topics/many.md 第 39 行起的段落", "其餘 2980 處未列出")
	wantMissing(t, out, "第 41 行起的段落")
	if len(out) > 4000 {
		t.Errorf("說明有 %d 個位元組", len(out))
	}
}

// 同步做到一半才遇到寫壞的註解或損壞的匯入紀錄而停止時，說明不預先斷言提交或推送了沒有：這裡本機已經提交，
// 輸出不能同時說「已提交」與「未提交」。以 Git 的 hook 停在取得遠端內容的時候，再放進壞掉的東西。
func TestStopsMidSyncDoNotClaimNothingWasCommitted(t *testing.T) {
	for _, what := range []string{"寫壞的註解", "損壞的匯入紀錄"} {
		t.Run(what, func(t *testing.T) {
			a, b, _ := twoDevices(t, nil)
			a.use(t)
			put(t, a, map[string]string{"topics/a.md": plainEntry("m-0e01", "甲", "SYNTHETIC_A", []string{"user:2026-01-05"})})
			syncNow(t, exitOK)
			b.use(t)
			record := filepath.Join(b.home, ".munin", "import-record.json")
			write(t, record, "{}")
			put(t, b, map[string]string{"topics/own.md": plainEntry("m-0e04", "乙", "SYNTHETIC_OWN", []string{"user:2026-01-05"})})
			ready, resume := filepath.Join(t.TempDir(), "ready"), filepath.Join(t.TempDir(), "resume")
			hook := filepath.Join(b.library, ".git", "hooks", "reference-transaction")
			write(t, hook, "#!/bin/sh\n[ \"$1\" = committed ] && grep -q refs/remotes/ || exit 0\ntouch '"+ready+"'\nwhile [ ! -e '"+resume+"' ]; do sleep 0.02; done\n")
			if err := os.Chmod(hook, 0o700); err != nil {
				t.Fatal(err)
			}
			var code int
			var out string
			done := make(chan struct{})
			go func() {
				defer close(done)
				code, out = runMunin("memory-sync")
			}()
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				if time.Now().After(deadline) {
					write(t, resume, "")
					t.Fatal("沒有取得遠端的內容")
				}
			}
			if what == "寫壞的註解" {
				put(t, b, map[string]string{"topics/late.md": brokenComments["status 是數字"](rawEntry("m-0e05", "丙", `"scope":["global"]`, "SYNTHETIC_LATE"))})
			} else {
				write(t, record, "{")
			}
			write(t, resume, "")
			<-done
			if code != exitFailed {
				t.Fatalf("結束碼 %d，預期停止：\n%s", code, out)
			}
			wantContains(t, b.git(t, "log", "-p", "HEAD"), "SYNTHETIC_OWN") // 本機確實已經提交
			wantContains(t, out, "同步因此停止，尚未完成的步驟不再繼續")
			wantMissing(t, out, "未提交", "未推送", "沒有套用")
		})
	}
}

// 等待記憶庫的鎖時，private/ 的檔案或工作檔被換成大小與修改時間都相同的另一份：鎖到手之後以當時讀得到的內容判定，
// 新的本機限定正文、引用它的條目，以及引用剛改為隔離的來源的條目都不送出；改成讀不到時照原本的規則停止。
func TestContentIsReadAgainAfterWaitingForTheLock(t *testing.T) {
	entry := func(id, fields, body string) string { return rawEntry("m-0000000000000a"+id, "私事", fields, body) }
	namedPrivateFile := func(name string) bool { return strings.HasPrefix(name, "private/") }
	global, isolated := `"scope":["global"]`, `"scope":["project:`+isolatedProject+`"]`
	for name, c := range map[string]struct {
		file, before, after  string
		sameTime, unreadable bool
	}{
		"private 的 txt 同大小同時間": {"private/local.txt", entry("01", global, "SYNTH_RESTRICTED_OLD"), entry("02", global, "SYNTH_RESTRICTED_NEW"), true, false},
		"private 的 md 同大小同時間":  {"private/local.md", entry("01", global, "SYNTH_RESTRICTED_OLD"), entry("02", global, "SYNTH_RESTRICTED_NEW"), true, false},
		"private 修改時間不同":       {"private/local.txt", entry("01", global, "SYNTH_RESTRICTED_OLD"), entry("02", global, "SYNTH_RESTRICTED_NEW"), false, false},
		"private 改為不可讀":        {"private/local.txt", entry("02", global, "SYNTH_RESTRICTED_NEW"), "", true, true},
		"工作檔的來源改為隔離的專案":        {"topics/origin.md", entry("02", global, "SYNTH_ORIGIN"+strings.Repeat("_", len(isolated)-len(global))), entry("02", isolated, "SYNTH_ORIGIN"), true, false},
	} {
		t.Run(name, func(t *testing.T) {
			if c.unreadable {
				hosttrap.SkipOnWindows(t, "權限位元不限制存取")
			}
			a, b, remote := twoDevices(t, nil)
			a.use(t)
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			put(t, a, map[string]string{c.file: c.before})
			syncNow(t, exitOK, "--project", "none")
			put(t, a, map[string]string{
				"topics/copy.md":  entry("03", global, "SYNTH_RESTRICTED_NEW"),
				"decisions/e.md":  plainEntry("m-0000000000000a04", "戊", "SYNTH_DERIVED_E", []string{"memory:m-0000000000000a02"}),
				"topics/plain.md": plainEntry("m-0000000000000a05", "一般", "SYNTHETIC_KEEP", []string{"user:2026-01-05"}),
			})
			full := filepath.Join(a.library, filepath.FromSlash(c.file))
			info, err := os.Stat(full)
			if err != nil {
				t.Fatal(err)
			}
			started := func() bool {
				unlock, err := memory.TryLock(filepath.Join(a.home, ".munin", "sync.lock"))
				if err == nil {
					unlock()
				}
				return err != nil
			}
			code, out := whileWaiting(t, filepath.Join(a.home, ".munin", "library.lock"), started, func() {
				if c.unreadable {
					if err := os.Chmod(full, 0); err != nil {
						t.Error(err)
					}
					return
				}
				if len(c.after) != len(c.before) {
					t.Errorf("替換的內容大小不同：%d、%d", len(c.before), len(c.after))
				}
				when := info.ModTime()
				if !c.sameTime {
					when = when.Add(time.Hour)
				}
				other := full + ".next" // 另一個實體檔案，換過來之後大小與修改時間都與原本的相同
				write(t, other, c.after)
				if err := errors.Join(os.Chtimes(other, when, when), os.Rename(other, full)); err != nil {
					t.Error(err)
				}
			}, "memory-sync", "--project", "none")
			if c.unreadable {
				if err := os.Chmod(full, 0o600); err != nil {
					t.Fatal(err)
				}
				if code != exitFailed {
					t.Errorf("結束碼 %d，預期停止：\n%s", code, out)
				}
				wantContains(t, out, "無法讀取本機限定的內容")
			} else if code != exitOK {
				t.Errorf("結束碼 %d：\n%s", code, out)
			}
			kept := []string{"SYNTH_RESTRICTED_NEW", "SYNTH_DERIVED_E"}
			if !namedPrivateFile(c.file) { // 換過來的是隔離專案的來源：它自己與引用它的條目都不送出，copy.md 這時只是一般內容
				kept = []string{isolated, "SYNTH_DERIVED_E"}
			}
			wantMissing(t, published(t, remote), kept...)
			b.use(t)
			syncNow(t, exitOK)
			wantMissing(t, fmt.Sprint(b.work(t)), kept...)
			if !c.unreadable {
				wantContains(t, fmt.Sprint(b.work(t)), "SYNTHETIC_KEEP")
			}
		})
	}
}

// Munin 自己的寫入命令不會存入讓同步停止的內容：標題或正文有以 munin 開頭的註解時拒絕寫入並說明改法，
// 判斷與同步相同（見 memory 的 uncertain）。被拒之後同步照常；一般的 HTML 註解與改成 HTML 寫法的範例可以寫入並同步。
func TestWritesRefuseWhatWouldStopTheSync(t *testing.T) {
	const comment = "<!-- munin 之後再整理 -->"
	for name, args := range map[string][]string{
		"正文有以 munin 開頭的註解":   append([]string{"memory-write"}, preference("甲", "SYNTHETIC_BODY\n"+comment, "--project", "none")...),
		"正文在行內程式碼提到註解的開頭":    append([]string{"memory-write"}, preference("甲", "SYNTHETIC_BODY 寫成 `<!-- munin ` 開頭", "--project", "none")...),
		"標題有以 munin 開頭的註解":   append([]string{"memory-write"}, preference("甲 <!-- munin 整理 -->", "SYNTHETIC_BODY", "--project", "none")...),
		"正文的程式碼區塊裡有這種註解":     append([]string{"memory-write"}, preference("甲", "SYNTHETIC_BODY\n```md\n"+comment+"\n```", "--project", "none")...),
		"project-update 的簡介": {"project-update", "--summary", "SYNTHETIC_BODY " + comment},
		"project-update 的進度": {"project-update", "--progress", "SYNTHETIC_BODY " + comment},
		"project-update 的名稱": {"project-update", "--name", "甲 " + comment},
		"project-update 的依據": {"project-update", "--state", "已完成", "--basis", "SYNTHETIC_BODY " + comment},
		// 正文最後幾個字是註解的開頭：寫進檔案時補上的換行會讓它成立，所以看的是實際要寫入的那一段
		"正文以註解的開頭結尾":              append([]string{"memory-write"}, preference("甲", "SYNTHETIC_BODY <!-- munin", "--project", "none")...),
		"正文以註解的開頭與換行結尾":           append([]string{"memory-write"}, preference("甲", "SYNTHETIC_BODY <!-- munin\n", "--project", "none")...),
		"正文以沒有空白的開頭結尾":            append([]string{"memory-write"}, preference("甲", "SYNTHETIC_BODY <!--munin", "--project", "none")...),
		"正文以大寫的開頭結尾":              append([]string{"memory-write"}, preference("甲", "SYNTHETIC_BODY <!-- Munin", "--project", "none")...),
		"project-update 的進度以開頭結尾": {"project-update", "--progress", "SYNTHETIC_BODY <!-- munin"},
	} {
		t.Run(name, func(t *testing.T) {
			device, _, remote := twoDevices(t, nil)
			device.use(t)
			if args[0] == "project-update" {
				args = append(slices.Clone(args), "--dir", newProject(t, filepath.Join(t.TempDir(), "甲"), "甲"))
			}
			out := munin(t, exitUsage, args...)
			wantContains(t, out, "不能有以 munin 開頭的註解", "請改用一般的 HTML 註解", "&lt;", "&quot;")
			wantMissing(t, fmt.Sprint(device.work(t)), "SYNTHETIC_BODY", "<!-- munin 整理", comment, "<!--munin", "<!-- Munin")
			put(t, device, map[string]string{"topics/plain.md": plainEntry("m-0c22", "一般", "SYNTHETIC_KEEP", []string{"user:2026-01-05"})})
			syncNow(t, exitOK, "--project", "none")
			wantContains(t, published(t, remote), "SYNTHETIC_KEEP")
		})
	}
	t.Run("memory-import-apply 的正文", func(t *testing.T) {
		f := newImport(t)
		f.document(t, "notes.md", "2026-01-02", "- 偏好深色主題\n")
		_, items := wantWaiting(t, 1)
		out := munin(t, exitUsage, append([]string{"memory-import-apply", "--item", items[0][0]}, asPreference("global", "主題", "SYNTHETIC_BODY "+comment)...)...)
		wantContains(t, out, "不能有以 munin 開頭的註解", "請改用一般的 HTML 註解")
		wantMissing(t, fmt.Sprint(snapshot(t, f.library)), "SYNTHETIC_BODY", comment)
	})
	t.Run("memory-pending 的採用", func(t *testing.T) { // 待確認的一筆是手寫進去的，採用會改寫它
		device := newDevice(t, "agents-memory")
		text := entryText("m-0f03", "decision", "推測", "SYNTHETIC_BODY\n"+comment, `,"status":"pending"`)
		put(t, device, map[string]string{"decisions/pending.md": text})
		waiting := only(t, stored(t, device.library, "pending"))
		out := munin(t, exitUsage, "memory-pending", "--project", "none", "--id", waiting.ID, "--seen", waiting.Version(), "--accept")
		wantContains(t, out, "不能有以 munin 開頭的註解")
		if now, _ := device.text("decisions/pending.md"); now != text {
			t.Errorf("檔案被改寫：\n%s", now)
		}
	})
	device, _, remote := twoDevices(t, nil)
	device.use(t)
	remember(t, exitOK, preference("乙", "SYNTHETIC_NOTE\n<!-- 之後再整理 -->", "--project", "none")...)
	remember(t, exitOK, preference("丙", "SYNTHETIC_SAMPLE\n&lt;!-- munin {&quot;id&quot;:&quot;m-0001&quot;} --&gt;", "--project", "none")...)
	remember(t, exitOK, preference("丁", "SYNTHETIC_MARK <!-- munin: 待辦 --> 結尾是 <!-- munin:", "--project", "none")...) // 不是以 munin 加空白開頭
	syncNow(t, exitOK, "--project", "none")
	wantContains(t, published(t, remote), "SYNTHETIC_NOTE", "SYNTHETIC_SAMPLE", "SYNTHETIC_MARK")
}

// 停止的說明花的工夫與檔案大小成正比：設有隔離的對象、檔案只有一處寫壞的註解，其餘是沒有引號、提到 environment: 的筆記。
// 以這次同步配置的記憶體總量當作工作量，不看時間，機器再忙結果也相同。上限是每個位元組 2,000 位元組（實際約 20 到 50）。
// 曾經有一版把整份筆記當成一段來源展開，成本隨大小的平方以上成長，300 KB 的檔案就用掉數十 GB。
// 所以由小到大、每次約三倍地測，小的超過上限就停止，不再跑大的。
func TestStopNoticesCostIsLinearInFileSize(t *testing.T) {
	for _, name := range []string{"topics/big.md", "private/log.txt"} {
		t.Run(name, func(t *testing.T) {
			for _, size := range []int{10 << 10, 30 << 10, 100 << 10, 300 << 10, 600 << 10, 1 << 20} {
				device, _, _ := twoDevices(t, nil)
				device.use(t)
				memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
				line := "合成的筆記，沒有引號。environment: 合成環境，account: 合成帳號；逗號、句號與 project: 之類的字樣。\n"
				text := "## 筆記\n<!-- munin 之後再整理 -->\n" + strings.Repeat(line, size/len(line))
				put(t, device, map[string]string{name: text})
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				out := syncNow(t, exitFailed, "--project", "none")
				runtime.ReadMemStats(&after)
				wantContains(t, out, stoppedUnsure, hiddenPlaces(1))
				if used := after.TotalAlloc - before.TotalAlloc; used > uint64(len(text))*2000 {
					t.Fatalf("%d 位元組的檔案配置了 %d 位元組", len(text), used)
				}
			}
		})
	}
}

// 寫入被拒絕時，檔案與輸出一致：匯入建立的歷史索引被手動加上以 munin 開頭的註解，對話又多了一則訊息，
// 重新匯入要更新這一筆索引時被拒。索引檔不變、每一次都提醒，不會第一次悄悄寫入、第二次就不再說。
func TestRefusedIndexUpdateLeavesTheFileUnchanged(t *testing.T) {
	f := newImport(t)
	prefer(t, "history_import=full")
	root := f.path(".claude", "projects")
	chat := claudeChat(t, root, 1, f.a, said{"user", "2026-02-02", "討論快取"})
	allow(t, "claude-sessions", root)
	munin(t, exitOK, "memory-import")
	index := filepath.Join(f.library, "history", "2026-02.md")
	edited := strings.TrimRight(readFile(t, index), "\n") + "\n<!-- munin 之後再整理 -->\n"
	write(t, index, edited)
	write(t, chat, claudeLines(f.a, said{"user", "2026-02-02", "討論快取"}, said{"user", "2026-02-03", "再討論一次"}))
	for range 2 {
		code, out := runMunin("memory-import")
		if code == exitOK {
			t.Errorf("更新被拒絕卻回報成功：\n%s", out)
		}
		wantContains(t, out, "不能有以 munin 開頭的註解")
		if now := readFile(t, index); now != edited {
			t.Fatalf("被拒絕的索引仍然寫進了檔案：\n%s", now)
		}
	}
}

// unnamedHeld 與 unnamedIncoming 是記憶庫有受限的內容時，沒有納入或沒有套用的檔案在輸出中的樣子：只有數量與固定的原因。
func unnamedHeld(n int, reason string) string {
	return fmt.Sprintf("未納入同步：%d 個檔案（不顯示名稱），%s。這台目前的內容不會送出，以前送出過的版本不會收回", n, reason)
}

func unnamedIncoming(n int, reason string) string {
	return fmt.Sprintf("未套用其他設備的變更：%d 個檔案（不顯示名稱），%s。這台電腦的檔案沒有改變", n, reason)
}

// 同步的每一則訊息都一樣：授權沒有核對完的檔案，記憶庫有受限的內容時不說出名稱，不論無法解析的註解裡寫了什麼。
// 其他設備送來的（完整同步與讀取觸發的接收）與只留在本機提交裡的都只列數量；沒有任何限制的對照組仍說出檔名與原因。
func TestUnparsedFilesFromElsewhereAreOnlyCounted(t *testing.T) {
	const name = "topics/SYNTH_FILE.md"
	entry := func(fields, sources string) string {
		text := rawEntry("m-0000000000000f05", "乙", fields, "SYNTHETIC_MUST_STAY")
		return strings.Replace(strings.Replace(text, `["user:2026-01-05"]`, sources, 1), `"status":"active"`, `"status":1`, 1)
	}
	isolated := rawEntry("m-0000000000000f01", "受限", `"scope":["project:`+isolatedProject+`"]`, "SYNTHETIC_X")
	author := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid"}
	for label, c := range map[string]struct{ limit, text string }{
		"範圍是隔離的帳號":     {"account:codex/work", entry(`"scope":["account:codex/work"]`, `["user:2026-01-05"]`)},
		"範圍是隔離專案的正式識別": {"project:" + isolatedProject, entry(`"scope":["project:`+isolatedProject+`"]`, `["user:2026-01-05"]`)},
		"引用隔離專案的條目":    {"project:" + isolatedProject, entry(`"scope":["global"]`, `["memory:m-0000000000000f01"]`)},
		"引用檔名含空白的隔離檔案": {"project:" + isolatedProject, entry(`"scope":["global"]`, `["file:topics/x space.md"]`)},
		"沒有任何限制":       {"", entry(`"scope":["global"]`, `["user:2026-01-05"]`)},
	} {
		for _, way := range []string{"完整同步的接收", "讀取觸發的接收", "只留在本機的提交"} {
			t.Run(label+"/"+way, func(t *testing.T) {
				a, b, _ := twoDevices(t, nil)
				run := func(command string) (int, string) {
					return runMunin(command, "--project", "none", "--ai", "claude", "--account", "claude/test")
				}
				holder := a // 手動提交寫壞的檔案的那一台
				if way == "只留在本機的提交" {
					holder = b
				}
				b.use(t)
				if c.limit != "" {
					memoryAccess(t, exitOK, "--limit", c.limit+"=isolated")
					put(t, b, map[string]string{"topics/x space.md": isolated})
					if code, out := run("memory-sync"); code != exitOK {
						t.Fatalf("結束碼 %d：\n%s", code, out)
					}
				}
				holder.use(t)
				if code, out := run("memory-sync"); code != exitOK { // 先取得另一台剛送出的內容，手動推送才接得上
					t.Fatalf("結束碼 %d：\n%s", code, out)
				}
				put(t, holder, map[string]string{name: c.text})
				holder.git(t, "add", "-f", name)
				holder.git(t, append(slices.Clone(author), "commit", "-qm", "synthetic")...)
				command := "memory-sync"
				switch way {
				case "只留在本機的提交":
					remove(t, b, name)
				case "讀取觸發的接收":
					command = "memory-read"
					fallthrough
				default:
					a.git(t, "push", "-q", "origin", "HEAD:main") // 另一台繞過 Munin 手動推送
				}
				for range 2 {
					b.use(t)
					_, out := run(command)
					if _, exists := b.text(name); exists {
						t.Fatal("寫壞的檔案被寫進工作目錄")
					}
					wantMissing(t, out, "SYNTHETIC_MUST_STAY", "x space")
					switch {
					case c.limit != "":
						wantMissing(t, out, "SYNTH_FILE")
					case way == "完整同步的接收":
						wantContains(t, out, "未套用其他設備的變更："+name+"，條目註解無法解析，不能核對授權範圍")
					case way == "只留在本機的提交":
						wantContains(t, out, name+"（條目註解無法解析，不能核對授權範圍）")
					}
					// 註解寫著隔離專案的正式識別時，來源的判定已經認得它受限；其餘的列在固定的原因之下。兩種都只有數量
					if c.limit != "" && way == "完整同步的接收" && !strings.Contains(out, unnamedIncoming(1, "條目註解無法解析，不能核對授權範圍")) && !strings.Contains(out, "個檔案受授權限制") {
						t.Errorf("沒有說明有一個檔案未套用：\n%s", out)
					}
				}
			})
		}
	}
}

// 只列數量時，說明的做法確實找得到問題：沒有註解外框、只寫著識別與欄位的一行也會被認成條目註解，檔案裡沒有 munin 也沒有 <!--。
// 一格在二級標題下，一格在 private/ 的隱藏、不是 Markdown 的文字檔。先照說明看 git status 或 private/ 最近修改的檔案，
// 再照說明列出的每一個字串實際搜尋整個記憶庫；把引號改成 HTML 寫法後同步恢復。
func TestHiddenPlacesCanBeFoundByTheAdvice(t *testing.T) {
	const bare = `{"id":"m-0123456789abcdef","kind":"decision","status":"active","scope":["global"]}`
	for name, text := range map[string]string{"topics/example.md": "## 範例\n" + bare + "\n", "private/.data.json": bare + "\n"} {
		t.Run(name, func(t *testing.T) {
			device, _, remote := twoDevices(t, nil)
			device.use(t)
			memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated") // 與這個檔案無關的隔離專案
			put(t, device, map[string]string{"topics/plain.md": plainEntry("m-0c22", "一般", "SYNTHETIC_KEEP", []string{"user:2026-01-05"})})
			syncNow(t, exitOK, "--project", "none")
			put(t, device, map[string]string{name: text})
			for range 2 {
				out := syncNow(t, exitFailed, "--project", "none")
				wantContains(t, out, stoppedUnsure, hiddenPlaces(1), "沒有註解外框、只寫著識別與欄位的文字同樣會被認成條目註解")
				wantMissing(t, out, name, "行起的段落")
			}
			if strings.HasPrefix(name, "private/") { // private/ 不在 Git 裡：最近修改的就是它
				var latest string
				var when time.Time
				for file := range snapshot(t, filepath.Join(device.library, "private")) {
					if info, err := os.Stat(filepath.Join(device.library, "private", file)); err == nil && !info.IsDir() && info.ModTime().After(when) {
						latest, when = "private/"+file, info.ModTime()
					}
				}
				if latest != name {
					t.Errorf("private/ 最近修改的檔案是 %q", latest)
				}
			} else if status := device.git(t, "status", "--porcelain", "--untracked-files=all"); strings.TrimSpace(status) != "?? "+name {
				t.Errorf("git status 列出的不是只有這個檔案：\n%s", status)
			}
			files := snapshot(t, device.library)
			for _, term := range memory.UnsureSearchTerms { // 說明列出的每一個字串都實際搜尋一次
				var hits []string
				for file, content := range files {
					if !strings.HasPrefix(file, ".git/") && strings.Contains(strings.ToLower(content), strings.ToLower(term)) {
						hits = append(hits, file)
					}
				}
				if found := slices.Contains(hits, name); found != strings.Contains(strings.ToLower(text), strings.ToLower(term)) {
					t.Errorf("搜尋 %q 找到 %v", term, hits)
				}
			}
			if !slices.ContainsFunc(memory.UnsureSearchTerms, func(term string) bool { return strings.Contains(strings.ToLower(text), strings.ToLower(term)) }) {
				t.Error("沒有任何一個搜尋詞找得到這個檔案")
			}
			put(t, device, map[string]string{name: strings.ReplaceAll(text, `"`, "&quot;")})
			syncNow(t, exitOK, "--project", "none")
			wantContains(t, published(t, remote), "SYNTHETIC_KEEP")
		})
	}
}

// 記憶庫對這次執行有任何受限的內容時，同步的任何輸出都不說出記憶檔的名稱，也不輸出 Git 或作業系統自己的訊息；
// 只有固定的分類、數量與自己尋找的做法，而且照著做確實找得到。沒有任何限制時照常說出名稱。
// 每一格的檔名與 hook 印出的文字都帶著 SYNTH_NAME；find 是照說明實際執行之後看到的清單。
func TestRestrictedLibraryNamesNothingAndSaysHowToFind(t *testing.T) {
	const mark = "SYNTH_NAME"
	author := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "-c", "core.quotepath=false"}
	commit := func(t *testing.T, d device, names ...string) {
		d.git(t, append([]string{"add", "-f", "--"}, names...)...)
		d.git(t, append(slices.Clone(author), "commit", "-qm", "synthetic")...)
	}
	list := func(t *testing.T, d device, args ...string) string {
		return d.git(t, append(slices.Clone(author), args...)...)
	}
	status := func(t *testing.T, d device) string {
		return list(t, d, "status", "--porcelain", "--untracked-files=all")
	}
	both := func(t *testing.T, d device) string { // 兩份清單都有的檔案
		theirs := strings.Fields(list(t, d, "diff", "--name-only", "HEAD...FETCH_HEAD"))
		var found []string
		for _, name := range strings.Fields(list(t, d, "diff", "--name-only", "FETCH_HEAD...HEAD")) {
			if slices.Contains(theirs, name) {
				found = append(found, name)
			}
		}
		return strings.Join(found, "\n")
	}
	under := func(d device, keep func(os.FileInfo) bool) string { // private/ 之下符合條件的項目
		var found []string
		filepath.WalkDir(filepath.Join(d.library, "private"), func(full string, entry fs.DirEntry, err error) error {
			if info, failed := os.Lstat(full); failed == nil && keep(info) {
				found = append(found, full)
			}
			return nil
		})
		return strings.Join(found, "\n")
	}
	hook := func(t *testing.T, d device, name, script string) {
		full := filepath.Join(d.library, ".git", "hooks", name)
		write(t, full, "#!/bin/sh\n"+script)
		if err := os.Chmod(full, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	plain := func(id, body string) string {
		return plainEntry("m-00000000000a"+id, "一般", body, []string{"user:2026-01-05"})
	}
	type result struct {
		code  int
		names []string // 受限時不得出現；不受限時每一個都必須出現
		fixed []string // 受限時的固定文字
		find  func(t *testing.T, d device) string
	}
	for name, prepare := range map[string]func(t *testing.T, a, b device) result{
		"沒有納入同步的檔案": func(t *testing.T, a, b device) result {
			names := []string{"topics/" + mark + "-binary.md", "topics/" + mark + "-locked.md", "topics/" + mark + "-link.md", "topics/" + mark + "-secret.md", "topics/" + mark + "-path.md", "keeper.json"}
			put(t, b, map[string]string{names[0]: "## 題\n\xff\xfe\n", names[1]: "## 鎖\n合成\n", names[3]: plain("01", "password"+": synthetic-value-1234"),
				names[4]: plain("02", `位於 C:\Users\someone\work`), "keeper.json": "{"})
			if err := os.Chmod(filepath.Join(b.library, filepath.FromSlash(names[1])), 0); err != nil {
				t.Fatal(err)
			}
			linkTo(t, b, "plain.md", names[2])
			return result{exitOK, names, []string{unnamedHeld(1, "不是 UTF-8 文字，無法檢查"), unnamedHeld(1, "無法讀取"), unnamedHeld(1, "是連結，只同步實際的檔案"),
				unnamedHeld(1, "疑似含憑證"), unnamedHeld(1, "含這台電腦或使用者目錄的路徑"), unnamedHeld(1, "格式無法解析"), "下一步：" + memory.UnnamedAdvice}, status}
		},
		"其他設備送來而沒有套用": func(t *testing.T, a, b device) result {
			name := "topics/" + mark + "-incoming.md"
			put(t, a, map[string]string{name: strings.Replace(plain("03", "SYNTHETIC_INCOMING"), `"status":"active"`, `"status":1`, 1)})
			commit(t, a, name)
			a.git(t, "push", "-q", "origin", "HEAD:main")
			return result{exitOK, []string{name}, []string{unnamedIncoming(1, "條目註解無法解析，不能核對授權範圍"), "下一步：" + memory.UnnamedAdvice}, status}
		},
		"private 讀不到的檔案": func(t *testing.T, a, b device) result {
			name := "private/" + mark + "-locked.md"
			put(t, b, map[string]string{name: "## 私\n合成\n"})
			if err := os.Chmod(filepath.Join(b.library, filepath.FromSlash(name)), 0); err != nil {
				t.Fatal(err)
			}
			return result{exitFailed, []string{name}, []string{"請使用者檢查 private/ 之下每一個檔案與資料夾的讀取權限", "原因：權限不足"},
				func(t *testing.T, d device) string {
					return under(d, func(info os.FileInfo) bool { return info.Mode().IsRegular() && info.Mode().Perm()&0o400 == 0 })
				}}
		},
		"private 之下的連結": func(t *testing.T, a, b device) result {
			name := "private/" + mark + "-link.md"
			put(t, b, map[string]string{"private/real.md": "## 私\n合成\n"})
			linkTo(t, b, "real.md", name)
			return result{exitFailed, []string{name}, []string{"其中有符號連結：共 1 個，不顯示名稱。請使用者在記憶庫執行 find "},
				func(t *testing.T, d device) string {
					return under(d, func(info os.FileInfo) bool { return info.Mode()&fs.ModeSymlink != 0 })
				}}
		},
		"原本被追蹤的本機限定檔案與推送前的檢查": func(t *testing.T, a, b device) result {
			names := []string{"private/" + mark + "-tracked.md", "topics/" + mark + "-unsent.md"}
			put(t, b, map[string]string{names[0]: "## 私\n合成\n", names[1]: plain("04", `位於 C:\Users\someone\work`)})
			commit(t, b, names...)
			remove(t, b, names[1])
			return result{exitNeedsConfirm, names, []string{"1 個不應同步的檔案原本被 Git 追蹤（1 個，不顯示名稱），已停止追蹤", "git show --stat HEAD",
				"尚未送出的提交含不能離開這台電腦的內容：", "不顯示名稱的檔案（含這台電腦或使用者目錄的路徑）", "git log --stat FETCH_HEAD..HEAD"},
				func(t *testing.T, d device) string {
					return list(t, d, "show", "--stat", "--format=", "HEAD") + list(t, d, "log", "--stat", "--format=", "FETCH_HEAD..HEAD")
				}}
		},
		"先前的提交疑似含憑證，而且已經推送過": func(t *testing.T, a, b device) result {
			name := "topics/" + mark + "-leaked.md"
			put(t, b, map[string]string{name: plain("05", "password"+": synthetic-value-1234")})
			commit(t, b, name)
			b.git(t, "push", "-q", "origin", "HEAD:main") // 使用者自己推送過
			put(t, b, map[string]string{name: plain("05", "憑證改放在密碼管理工具。")})
			return result{exitOK, []string{name}, []string{"先前的提交疑似含憑證（1 個，不顯示名稱），請更換該憑證", "git show --stat HEAD"},
				func(t *testing.T, d device) string { return list(t, d, "show", "--stat", "--format=", "HEAD") }}
		},
		"兩台都改而且都已提交，一方的格式無法解析": func(t *testing.T, a, b device) result {
			put(t, a, map[string]string{"keeper.json": "{"})
			commit(t, a, "keeper.json")
			a.git(t, "push", "-q", "origin", "HEAD:main")
			put(t, b, map[string]string{"keeper.json": `{"manager":"d-0123456789abcdef"}`})
			return result{exitNeedsConfirm, []string{"keeper.json"}, []string{"兩台設備都改了 不顯示名稱的檔案，但其中一份的格式無法解析", "git diff --name-only HEAD...FETCH_HEAD"}, both}
		},
		"兩台都改而且都已提交，一方是連結": func(t *testing.T, a, b device) result {
			name := "topics/" + mark + "-both.md"
			linkTo(t, a, "plain.md", name)
			commit(t, a, name)
			a.git(t, "push", "-q", "origin", "HEAD:main")
			put(t, b, map[string]string{name: plain("06", "SYNTHETIC_BOTH")})
			return result{exitNeedsConfirm, []string{name}, []string{"兩台設備都改了 不顯示名稱的檔案，其中一方是連結或子模組，無法合併", "git diff --name-only HEAD...FETCH_HEAD"}, both}
		},
		"本機 Git 失敗：hook 印出檔名": func(t *testing.T, a, b device) result {
			hook(t, b, "reference-transaction", "[ \"$1\" = prepared ] || exit 0\necho 'error: unable to index file topics/"+mark+".md' >&2\nexit 1\n")
			put(t, b, map[string]string{"topics/new.md": plain("07", "SYNTHETIC_NEW")})
			return result{exitFailed, []string{"topics/" + mark + ".md"}, []string{"本機的 git ", " 失敗（其他原因）。請使用者在記憶庫執行 git status --untracked-files=all 與 git fsck 查看"}, nil}
		},
		"本機 Git 失敗：索引被鎖住": func(t *testing.T, a, b device) result {
			write(t, filepath.Join(b.library, ".git", "index.lock"), "")
			put(t, b, map[string]string{"topics/" + mark + "-new.md": plain("08", "SYNTHETIC_NEW")})
			return result{exitFailed, []string{"index.lock': File exists", "Another git process"}, []string{"失敗（Git 的索引或參照被鎖住：可能有另一個 Git 正在執行，或上次中斷留下 .git 裡的 .lock 檔）"}, nil}
		},
		"本機 Git 失敗：.git 不能寫入": func(t *testing.T, a, b device) result {
			hosttrap.SkipOnWindows(t, "權限位元不限制存取")
			objects := filepath.Join(b.library, ".git", "objects")
			if err := os.Chmod(objects, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(objects, 0o700) })
			put(t, b, map[string]string{"topics/" + mark + "-new.md": plain("09", "SYNTHETIC_NEW")})
			return result{exitFailed, []string{"insufficient permission", "Unable to add"}, []string{"失敗（沒有寫入 .git 的權限）"}, nil}
		},
		"推送失敗：hook 印出檔名": func(t *testing.T, a, b device) result {
			hook(t, b, "pre-push", "echo 'topics/"+mark+"-private.md' >&2\nexit 1\n")
			put(t, b, map[string]string{"topics/new.md": plain("0a", "SYNTHETIC_NEW")})
			return result{exitFailed, []string{"topics/" + mark + "-private.md"}, []string{"git push 失敗（遠端拒絕、hook 拒絕或其他原因）；這台的內容仍在本機 Git，無法確定遠端是否已收到這次的內容，下一次同步會重新核對。" +
				"要看完整訊息，請使用者在記憶庫以 git remote 查看遠端名稱，再執行 git push --dry-run <遠端名稱> HEAD：它只檢查連線、驗證與這台的 pre-push hook，不會送出任何內容"},
				func(t *testing.T, d device) string { // 照說明做：看得到 hook 印出的原因，遠端沒有收到任何東西
					before := gitText(d.library, "ls-remote", "origin")
					shown, _ := exec.Command("git", "-C", d.library, "push", "--dry-run", strings.TrimSpace(d.git(t, "remote")), "HEAD").CombinedOutput()
					if after := gitText(d.library, "ls-remote", "origin"); after != before {
						t.Errorf("照說明做之後遠端改變了：%s", after)
					}
					return string(shown)
				}}
		},
	} {
		for _, restricted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/有隔離的專案=%t", name, restricted), func(t *testing.T) {
				a, b, _ := twoDevices(t, nil)
				b.use(t)
				put(t, b, map[string]string{"topics/plain.md": plain("00", "SYNTHETIC_KEEP")})
				syncNow(t, exitOK, "--project", "none")
				a.use(t)
				syncNow(t, exitOK)
				if b.use(t); restricted {
					memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated") // 與這些檔案無關的專案
				}
				want := prepare(t, a, b)
				t.Cleanup(func() { // 測試結束後才能清掉暫存目錄
					for _, name := range want.names {
						os.Chmod(filepath.Join(b.library, filepath.FromSlash(name)), 0o600)
					}
				})
				b.use(t)
				code, out := runMunin("memory-sync", "--project", "none")
				if code != want.code {
					t.Fatalf("結束碼 %d，預期 %d：\n%s", code, want.code, out)
				}
				if !restricted {
					wantContains(t, out, want.names...)
					return
				}
				wantContains(t, out, want.fixed...)
				wantMissing(t, out, append(slices.Clone(want.names), mark)...)
				if want.find == nil {
					return
				}
				found := want.find(t, b)
				for _, name := range want.names {
					if !strings.Contains(found, filepath.Base(name)) {
						t.Errorf("照說明做找不到 %s：\n%s", name, found)
					}
				}
			})
		}
	}
}

// 說不說名稱，以同步結束時最新載入的授權為準。等待設定的鎖以前，檔案只是「含這台電腦的路徑」，可以說出名稱；
// 等鎖期間它所屬的專案被改為隔離，重新載入之後這一次的輸出就不能再說出它，先前組好的訊息也一樣。
func TestNamesFollowTheAuthorizationLoadedLast(t *testing.T) {
	const name = "topics/SYNTH_REVIEW.md"
	const incoming = `{"project_preferences":{"` + isolatedProject + `":{"write_density":"full"}}}`
	limit := func(keys ...string) func(t *testing.T, d device) {
		return func(t *testing.T, d device) {
			limits := map[string]string{}
			for _, key := range keys {
				limits[key] = "isolated"
			}
			d.editConfig(t, "access_limits", limits)
		}
	}
	elsewhere := func(t *testing.T, d device) {
		write(t, filepath.Join(d.home, "另一個記憶庫", "MEMORY.md"), "# 另一個記憶庫\n")
		d.editConfig(t, "data_root", filepath.Join(d.home, "另一個記憶庫"))
	}
	const project, ai, account = "project:" + isolatedProject, "ai:claude", "account:claude/self"
	type change struct {
		apply   func(t *testing.T, d device)
		running string                       // 執行時宣告的專案，預設 none
		before  func(t *testing.T, d device) // 命令開始以前就有的設定
	}
	changes := map[string]change{
		"沒有改變":              {},
		"起初就有隔離":            {before: limit(project)},
		"內容的專案改為隔離":         {apply: limit(project)},
		"內容的專案與目前的 AI 改為隔離": {apply: limit(project, ai)},
		"內容的專案與目前的帳號改為隔離":   {apply: limit(project, account)},
		"目前的 AI 改為隔離":       {apply: limit(ai)},
		"目前的帳號改為隔離":         {apply: limit(account)},
		"執行的專案沒有改變":         {running: isolatedProject},
		"執行的專案改為隔離":         {apply: limit(project), running: isolatedProject},
		"內容的專案改為隔離，同時改接記憶庫": {apply: func(t *testing.T, d device) { limit(project)(t, d); elsewhere(t, d) }},
		"改接記憶庫":             {apply: elsewhere},
		"config.json 壞掉": {apply: func(t *testing.T, d device) {
			if err := memory.WriteFileAtomic(filepath.Join(d.home, ".munin", "config.json"), []byte(`{"data_root":`)); err != nil {
				t.Fatal(err)
			}
		}},
		"access_limits 的格式無效": {apply: func(t *testing.T, d device) {
			d.editConfig(t, "access_limits", map[string]string{project: "SYNTH_LEVEL"})
		}},
	}
	run := func(t *testing.T, point string, c change, lost bool) (b device, code int, out string) {
		a, b, _ := twoDevices(t, nil)
		a.use(t)
		put(t, a, map[string]string{"settings.json": incoming})
		syncNow(t, exitOK)
		b.use(t)
		put(t, b, map[string]string{name: rawEntry("m-0000000000000f06", "乙", `"scope":["project:`+isolatedProject+`"]`, `位於 C:\Users\someone\work`)})
		if c.before != nil {
			c.before(t, b)
		}
		code, out = atWaitPoint(t, b, point, func() {
			if c.apply != nil {
				c.apply(t, b)
			}
			if lost { // 等待的那把鎖之後再也取不到
				lock := waitPoints[point].lock(b)
				if err := os.Chmod(lock, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(lock, 0o600) })
			}
		}, "memory-sync", "--project", cmp.Or(c.running, "none"), "--ai", "claude", "--account", "claude/self")
		return b, code, out
	}
	unnamed := func(t *testing.T, b device, out string) {
		t.Helper()
		wantMissing(t, out, "SYNTH", b.home, "denied", "unexpected end", ".lock")
	}
	for _, point := range []string{"開始", "寫入設定前", "合併前", "提交前"} {
		for change, c := range changes {
			if point == "寫入設定前" && c.before != nil {
				continue // 起初就隔離時，其他設備送來的那一份設定不會寫入，同步不等這把鎖
			}
			t.Run(point+"/"+change, func(t *testing.T) {
				b, code, out := run(t, point, c, false)
				if c.apply == nil && c.before == nil {
					if wantContains(t, out, "未納入同步："+name+"，含這台電腦或使用者目錄的路徑"); code != exitOK {
						t.Errorf("結束碼 %d：%s", code, out)
					}
					return
				}
				unnamed(t, b, out)
				switch {
				case change == "內容的專案改為隔離", change == "起初就有隔離": // 授權核對完成，同步照新的授權繼續；檔案在哪一步被判定，決定它算哪一類
					early := point == "寫入設定前" && c.before == nil
					if wantContains(t, out, map[bool]string{true: unnamedHeld(1, "含這台電腦或使用者目錄的路徑"), false: "未納入同步：另有 2 個檔案受授權限制"}[early]); code != exitOK {
						t.Errorf("結束碼 %d：%s", code, out)
					}
				case code == exitOK:
					t.Errorf("授權已經不明，卻回報成功：%s", out)
				}
			})
		}
	}
	// 最外層的同步鎖在等待之後取不到：這時沒有機會重新核對授權，不論等待期間有沒有改變、起初有沒有隔離，
	// 輸出都只有固定的分類，沒有作業系統的訊息與本機狀態的路徑。
	for _, change := range []string{"沒有改變", "內容的專案改為隔離", "起初就有隔離"} {
		t.Run("開始，之後取不到鎖/"+change, func(t *testing.T) {
			b, code, out := run(t, "開始", changes[change], true)
			if unnamed(t, b, out); code != exitFailed {
				t.Errorf("結束碼 %d：%s", code, out)
			}
			wantContains(t, out, "失敗： 同步未能完成", "原因：權限不足")
		})
	}
	// 第一次核對授權以前就失敗（這裡是記憶庫的資料夾讀不到）：同樣是授權不明，沒有任何隔離的記憶庫也只有固定的分類。
	t.Run("核對授權以前就失敗", func(t *testing.T) {
		_, b, _ := twoDevices(t, nil)
		b.use(t)
		if err := os.Chmod(b.library, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(b.library, 0o700) })
		code, out := runMunin("memory-sync", "--project", "none")
		if unnamed(t, b, out); code != exitFailed {
			t.Errorf("結束碼 %d：%s", code, out)
		}
		wantContains(t, out, "記憶庫目前無法讀取或沒有內容，可能已移動或尚未掛載，未執行同步", "原因：權限不足")
		job := keeperJobs["git-sync"] // 排程的檢查與同步走同一條路
		_, checked := job.Check(context.Background())
		_, ran := job.Run(context.Background())
		for entry, err := range map[string]error{"Keeper 的檢查": checked, "Keeper 的同步": ran} {
			if err == nil {
				t.Errorf("%s應回報失敗", entry)
				continue
			}
			unnamed(t, b, err.Error())
			wantContains(t, err.Error(), "記憶庫目前無法讀取或沒有內容", "原因：權限不足")
		}
	})
}

// 沒有隔離的對象、只有受保護的內容時也一樣：沒有納入的檔案只留分類與數量，作業系統回傳的路徑也不顯示。
func TestProtectedLibraryNamesNothing(t *testing.T) {
	held, _, _ := guardedLibrary(t, true, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
	for _, id := range []string{isolatedProject, readOnlyProject} {
		memoryAccess(t, exitOK, "--confirm", "--limit", "project:"+id+"=read-write")
	}
	put(t, held, map[string]string{"keeper.json": "{"})
	out := syncNow(t, exitOK, "--project", "none")
	wantContains(t, out, unnamedHeld(1, "格式無法解析"), "下一步："+memory.UnnamedAdvice)
	wantMissing(t, out, "keeper.json")
	if status := held.git(t, "status", "--porcelain", "--untracked-files=all"); !strings.Contains(status, "keeper.json") {
		t.Errorf("照說明做找不到 keeper.json：\n%s", status)
	}
	hosttrap.SkipOnWindows(t, "權限位元不限制存取")
	locked := filepath.Join(held.library, "private", "SYNTH_NAME-locked.md")
	write(t, locked, "## 私\n合成\n")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o600) })
	out = syncNow(t, exitFailed, "--project", "none")
	wantContains(t, out, "無法讀取本機限定的內容", "請使用者檢查 private/ 之下每一個檔案與資料夾的讀取權限", "原因：權限不足")
	wantMissing(t, out, "SYNTH_NAME", "locked.md", held.library, "denied")
}

// 被取代的版本也算：提交裡先有一版註解寫壞，下一個提交改好了、卻含這台電腦的路徑。
// 有受限的內容時，推送前的說明不說出檔名，照說明做找得到它；沒有任何限制時照常說出。
func TestReplacedUnparsedVersionsKeepTheFileUnnamed(t *testing.T) {
	const name = "topics/SYNTH_FILE.md"
	good := rawEntry("m-0000000000000f05", "乙", `"scope":["global"]`, `位於 C:\Users\someone\work`)
	author := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid"}
	for _, restricted := range []bool{false, true} {
		t.Run(fmt.Sprintf("有隔離的專案=%t", restricted), func(t *testing.T) {
			_, b, _ := twoDevices(t, nil)
			b.use(t)
			if restricted {
				memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			}
			for _, text := range []string{strings.Replace(good, `"status":"active"`, `"status":1`, 1), good} {
				put(t, b, map[string]string{name: text})
				b.git(t, "add", "-f", name)
				b.git(t, append(slices.Clone(author), "commit", "-qm", "synthetic")...)
			}
			remove(t, b, name)
			code, out := runMunin("memory-sync", "--project", "none")
			if wantContains(t, out, "尚未送出的提交含不能離開這台電腦的內容"); code != exitNeedsConfirm {
				t.Errorf("結束碼 %d：%s", code, out)
			}
			if !restricted {
				wantContains(t, out, name+"（含這台電腦或使用者目錄的路徑）")
				return
			}
			wantMissing(t, out, "SYNTH_FILE")
			wantContains(t, out, "不顯示名稱的檔案（含這台電腦或使用者目錄的路徑）", "git log --stat FETCH_HEAD..HEAD")
			if found := b.git(t, "log", "--stat", "--format=", "FETCH_HEAD..HEAD"); !strings.Contains(found, "SYNTH_FILE.md") {
				t.Errorf("照說明做找不到 %s：\n%s", name, found)
			}
		})
	}
}

// 同步的請求還沒有建立就失敗（這裡是讀不到這台設備的識別）時，同步模組的出口還管不到：每一個入口都只輸出固定的說明
// 與原因的分類，沒有作業系統的訊息與路徑。這時問不到記憶庫有沒有受限的內容，所以有沒有隔離的對象都一樣。
func TestSetupFailuresSayOnlyFixedCauses(t *testing.T) {
	hosttrap.SkipOnWindows(t, "權限位元不限制存取")
	const fixed = "無法準備同步：讀不到這台電腦的本機狀態"
	for _, restricted := range []bool{false, true} {
		t.Run(fmt.Sprintf("有隔離的專案=%t", restricted), func(t *testing.T) {
			_, b, _ := twoDevices(t, nil)
			b.use(t)
			if restricted {
				memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
			}
			device := filepath.Join(b.home, ".munin", "device.json")
			if err := os.Chmod(device, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(device, 0o600) })
			raw := []string{b.home, "device.json", "denied", "open "}
			check := func(entry, out string, want ...string) {
				t.Helper()
				for _, part := range want {
					if !strings.Contains(out, part) {
						t.Errorf("%s：輸出缺少 %q：\n%s", entry, part, out)
					}
				}
				for _, part := range raw {
					if strings.Contains(out, part) {
						t.Errorf("%s：輸出了作業系統的訊息或路徑 %q：\n%s", entry, part, out)
					}
				}
			}
			code, out := runMunin("memory-sync", "--project", "none")
			if check("使用者要求的同步", out, "失敗： "+fixed, "原因：權限不足"); code != exitFailed {
				t.Errorf("結束碼 %d", code)
			}
			check("寫入之後附帶的同步", remember(t, exitOK, append(preference("合成偏好", "合成內容。"), "--project", "none")...), "同步：本機 Git 尚未提交", fixed, "原因：權限不足")
			_, out = runMunin("memory-read", "--project", "none")
			check("讀取前的同步", out)
			_, out = runMunin("notices", "--project", "none")
			check("之後的通知", out)
			job := keeperJobs["git-sync"]
			if _, err := job.Check(context.Background()); err == nil {
				t.Error("Keeper 的檢查應回報失敗")
			} else {
				check("Keeper 的檢查", err.Error(), fixed, "原因：權限不足")
			}
			if _, err := job.Run(context.Background()); err == nil {
				t.Error("Keeper 的同步應回報失敗")
			} else {
				check("Keeper 的同步", err.Error(), fixed, "原因：權限不足")
			}
		})
	}
}

// 同步的請求在命令這一層建立。建立時可能失敗的三種呼叫（本機狀態的位置、接入的記憶庫、設備識別）都只在 memory_sync.go，
// 每一個的錯誤都交給 memory.SyncSetupError；其他檔案不直接呼叫同步，也不自己建立請求。
// 只數出現的次數：看不出錯誤是不是真的傳了進去，那由 TestSetupFailuresSayOnlyFixedCauses 以實際的輸出核對。
func TestSyncRequestsAreBuiltInOnePlace(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 20 {
		t.Fatal(files, err)
	}
	for _, file := range files {
		source := readFile(t, file)
		count := func(calls ...string) (n int) {
			for _, call := range calls {
				n += strings.Count(source, call)
			}
			return n
		}
		switch {
		case strings.HasSuffix(file, "_test.go"):
		case file != "memory_sync.go":
			if n := count("memory.SyncLibrary(", "memory.SyncNeeded(", "keeper.LocalDevice(", "memory.SyncRequest{"); n > 0 {
				t.Errorf("%s 自己建立或執行同步的請求 %d 次，應經過 memory_sync.go", file, n)
			}
		default:
			if setup, fixed := count("localRoots()", "keeper.LocalDevice(", "memory.ConnectedDataRoot("), count("memory.SyncSetupError("); setup != 4 || fixed != setup {
				t.Errorf("memory_sync.go 有 %d 個建立請求時可能失敗的呼叫，交給 memory.SyncSetupError 的有 %d 個", setup, fixed)
			}
		}
	}
}

// 設定檔裡無效的值來自檔案：記憶庫有受限的內容時只指出是哪一個設定與修正方式，不回顯那個值；沒有時照常回顯。
func TestInvalidSyncSettingsAreNotEchoedWhenRestricted(t *testing.T) {
	const value = "topics/SYNTH_CONFIDENTIAL.md"
	for _, key := range []string{"sync_content", "sync_timing", "sync_storage"} {
		for _, restricted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/有隔離的專案=%t", key, restricted), func(t *testing.T) {
				_, b, _ := twoDevices(t, nil)
				b.use(t)
				if restricted {
					memoryAccess(t, exitOK, "--limit", "project:"+isolatedProject+"=isolated")
				}
				put(t, b, map[string]string{"settings.json": `{"preferences":{"` + key + `":"` + value + `"}}`})
				code, out := runMunin("memory-sync", "--project", "none")
				if code != exitUsage {
					t.Errorf("結束碼 %d：%s", code, out)
				}
				written := remember(t, exitOK, append(preference("合成偏好", "合成內容。"), "--project", "none")...) // 寫入之後附帶的同步
				if !restricted {
					wantContains(t, out, key+` 的設定值 "`+value+`" 無效，請執行 munin settings 修正`)
					return
				}
				wantContains(t, out, "輸入不符： "+key+" 的設定值無效，請執行 munin settings 修正")
				wantMissing(t, out+written, "SYNTH")
			})
		}
	}
}

// atWaitPoint 在 waitPoints 的一個位置讓命令等鎖，等待期間執行 change。
func atWaitPoint(t *testing.T, d device, point string, change func(), args ...string) (code int, out string) {
	t.Helper()
	at := waitPoints[point]
	ready, resume := filepath.Join(t.TempDir(), "ready"), filepath.Join(t.TempDir(), "resume")
	var unlock func()
	var err error
	if at.fetched { // 取得遠端的內容之後才上鎖，命令停在之後的第一次等待
		hook := filepath.Join(d.library, ".git", "hooks", "reference-transaction")
		write(t, hook, "#!/bin/sh\n[ \"$1\" = committed ] && grep -q refs/remotes/ || exit 0\ntouch '"+ready+"'\nwhile [ ! -e '"+resume+"' ]; do sleep 0.02; done\n")
		if err := os.Chmod(hook, 0o700); err != nil {
			t.Fatal(err)
		}
	} else if unlock, err = memory.TryLock(at.lock(d)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		code, out = runMunin(args...)
	}()
	for deadline := time.Now().Add(time.Minute); at.fetched && unlock == nil; time.Sleep(10 * time.Millisecond) {
		if _, missing := os.Stat(ready); missing == nil {
			if unlock, err = memory.TryLock(at.lock(d)); err != nil {
				t.Fatal(err)
			}
			write(t, resume, "")
		} else if time.Now().After(deadline) {
			t.Fatal("沒有取得遠端的內容")
		}
	}
	for ; !strings.Contains(allStacks(), "memory.Lock("); time.Sleep(5 * time.Millisecond) {
		select {
		case <-done:
			unlock()
			t.Fatalf("沒有等待鎖：%s", out)
		default:
		}
	}
	change()
	unlock()
	<-done
	return code, out
}
