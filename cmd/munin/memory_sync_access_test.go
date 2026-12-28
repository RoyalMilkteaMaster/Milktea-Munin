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
	"unicode"

	"milktea-munin/memory"
)

// 同步的授權：條目的範圍或任一來源屬於不得同步的對象時，不進 Git 也不接收。等鎖之後以當下的設定為準。

// limited 是可以設限的對象，near 是寫法相近的另一個對象。
type limited struct{ kind, id, near string }

var limitable = []limited{
	{"project", isolatedProject, "p-00000000000000ab"}, {"account", "codex/work", "codex/work-2"}, {"ai", "codex", "codex-lite"}, {"environment", "wsl", "wsl-2"},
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
		for range 3 { // 紀錄遺失後受保護的條目另由使用者放行，引用它們的下一輪才能確認
			_, out := runMunin(append([]string{"memory-sync", "--release"}, self...)...)
			if m := releaseCode.FindStringSubmatch(out); m != nil {
				munin(t, exitOK, append([]string{"memory-sync", "--release", "--code", m[1]}, self...)...)
			}
		}
		syncNow(t, exitOK, self...)
		history = published(t, remote)
		for _, e := range left {
			if !strings.Contains(history, e.body) {
				t.Errorf("處理後仍未同步：%s", e.name)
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
				write()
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
	out := syncNow(t, exitNeedsConfirm, "--project", "none")
	wantContains(t, out, "授權受限的內容")
	wantMissing(t, out, "derived.md", "broken.md")
	wantMissing(t, published(t, remote), "SYNTHETIC_DERIVED")
}

func pipe(t *testing.T, d device, name string) {
	t.Helper()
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
			wantMissing(t, blocked("memory-sync", "--event", "end"), "sync-limits.json")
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
				wantContains(t, out, "先前確認過受到限制", "缺少部分來源的紀錄")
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
			if out := syncNow(t, exitOK, "--project", "none"); strings.Contains(out, "標為 guard") { // 被指出的條目本身由使用者放行
				wantMissing(t, published(t, remote), "SYNTHETIC_FURTHER", "SYNTHETIC_DERIVED")
				_, code := previewRelease(t)
				syncNow(t, exitOK, "--project", "none", "--release", "--code", code)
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
		wantContains(t, syncNow(t, exitNeedsConfirm, "--release"), "目前沒有受保護的內容")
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
	wantContains(t, out, "sync-limits.json", "未提交也未推送")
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
	for deadline := time.Now().Add(5 * time.Second); !waiting(); time.Sleep(10 * time.Millisecond) {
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
					for deadline := time.Now().Add(8 * time.Second); !waiting(); time.Sleep(10 * time.Millisecond) {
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
	locks := map[string]bool{"Lock": true, "TryLock": true, "lock": true, "lockLibrary": true, "lockShared": true, "openWriter": true, "UpdateConfig": true}
	allowed := map[string]string{
		"SyncLibrary":  "sync.lock，由 execute 開頭的 renew 確認",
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
	wantText(t, b.git(t, "show", "HEAD:"+name), need("linux", "")) // 照著做看得到對方的版本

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

// ---- 保護：紀錄遺失後被指出的條目，只有正面的確認能解除 ----

var syntheticUser = []string{"global"}

func plainEntry(id, title, body string, sources []string) string {
	if sources == nil {
		sources = []string{}
	}
	meta, _ := json.Marshal(map[string]any{"id": id, "kind": "decision", "scope": syntheticUser, "sources": sources, "status": "active"})
	return "## " + title + "\n<!-- munin " + string(meta) + " -->\n" + body + "\n"
}

// guardedLibrary 建立 A ← B ← C：A 受限，B 在 decisions/b.md，C 以 cite 引用 B。刪除 A 之後只留下 C 的紀錄，B 因此受到保護。
// other 是接到同一個遠端的另一台設備。
func guardedLibrary(t *testing.T, private bool, b, cite string) (held, other device, remote string) {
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
	file := filepath.Join(held.home, ".munin", "sync-limits.json")
	var records []map[string]any
	if err := json.Unmarshal([]byte(readFile(t, file)), &records); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(slices.DeleteFunc(records, func(one map[string]any) bool { return one["id"] != "m-0c02" || one["place"] != nil }))
	write(t, file, string(data))
	wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard", "munin memory-sync --release")
	wantContains(t, published(t, remote), "SYNTHETIC_PUBLIC")
	wantMissing(t, published(t, remote), "SYNTHETIC_B", "SYNTHETIC_C")
	return held, other, remote
}

var releaseCode = regexp.MustCompile(`--release --code (\w+)`)

// previewRelease 預覽可以放行的內容，沒有可以放行的時 code 是空字串。預覽不變更任何內容。
func previewRelease(t *testing.T) (out, code string) {
	t.Helper()
	out = syncNow(t, exitNeedsConfirm, "--project", "none", "--release")
	if m := releaseCode.FindStringSubmatch(out); m != nil {
		code = m[1]
	}
	return out, code
}

// 已經受到保護之後，內容、來源與日期怎麼改都不解除，只有使用者本人以預覽的代碼放行才解除，而且每個來源都要能確認。每一種都核對遠端與另一台設備取得的內容。
func TestGuardsEndOnlyWhenConfirmed(t *testing.T) {
	const mention = "SYNTHETIC_B 依據 m-0c00"
	old := "user:2026-01-05"
	for name, c := range map[string]struct {
		private       bool
		before, cite  string
		after         map[string]string // 取代 decisions/b.md 的內容，空字串表示刪除
		id, body      string            // 最後確認時的識別與正文
		stillUnproved bool              // 丙引用的名稱再也找不到，不要求它恢復
	}{
		"等價的路徑": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"file:topics/origin.md"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"file:topics/./origin.md"})}, "m-0c01", "SYNTHETIC_B", false},
		"加上段落": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00#section"})}, "m-0c01", "SYNTHETIC_B", false},
		"換成不存在的識別": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c99"})}, "m-0c01", "SYNTHETIC_B", false},
		"清空來源": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", nil)}, "m-0c01", "SYNTHETIC_B", false},
		"紀錄指向檔案，只換識別": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "file:decisions/b.md",
			map[string]string{"decisions/b.md": plainEntry("m-0c77", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"})}, "m-0c77", "SYNTHETIC_B", false},
		"沒有來源，正文多一個逗號": {true, plainEntry("m-0c01", "乙", mention, nil), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", mention+"，", nil)}, "m-0c01", mention + "，", false},
		"原本就有本人依據，正文多一個逗號": {true, plainEntry("m-0c01", "乙", mention, []string{old}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", mention+"，", []string{old})}, "m-0c01", mention + "，", false},
		"原有的本人依據換一種寫法": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{old, "memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"USER:2026-01-05#again"})}, "m-0c01", "SYNTHETIC_B", false},
		"引用加上 user 前綴": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"user:memory:m-0c00"})}, "m-0c01", "SYNTHETIC_B", false},
		"加上新的本人依據，找不到的來源仍在": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00", "user:2026-01-07"})}, "m-0c01", "SYNTHETIC_B", false},
		"只換識別": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c77", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"})}, "m-0c77", "SYNTHETIC_B", true},
		"紀錄指向檔案，換識別並改正文": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "file:decisions/b.md",
			map[string]string{"decisions/b.md": plainEntry("m-0c77", "乙", "SYNTHETIC_B 改寫", []string{"memory:m-0c00"})}, "m-0c77", "SYNTHETIC_B 改寫", false},
		"引用仍受限的條目": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c02", "user:2026-01-07"})}, "m-0c01", "SYNTHETIC_B", false},
		"引用它的條目已刪除": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/c.md": ""}, "m-0c01", "SYNTHETIC_B", true},
		"無效的日期": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"user:2026-49-99", "user:0000-00-00", "user:2026-02-29"})}, "m-0c01", "SYNTHETIC_B", false},
		"今天與未來的日期": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"user:2026-01-06", "user:2099-12-31", "memory:m-0c50"})}, "m-0c01", "SYNTHETIC_B", false},
		"換識別又搬到別的檔案": {false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01",
			map[string]string{"decisions/b.md": "", "decisions/moved.md": plainEntry("m-0c77", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"})}, "m-0c77", "SYNTHETIC_B", true},
	} {
		t.Run(name, func(t *testing.T) {
			held, other, remote := guardedLibrary(t, c.private, c.before, c.cite)
			where, now := "decisions/b.md", c.before
			for file, text := range c.after {
				if text == "" {
					remove(t, held, file)
				} else {
					where, now = file, text
					put(t, held, map[string]string{file: text})
				}
			}
			// 來源找不到對象或仍受限時，預覽說明原因，不給代碼。
			if out, code := previewRelease(t); regexp.MustCompile(`memory:m-0c(00|02|99)|origin\.md`).MatchString(now) && (code != "" || !strings.Contains(out, "還不能放行")) {
				t.Errorf("來源還不能確認，不應給代碼：\n%s", out)
			}
			for range 2 {
				held.use(t)
				wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard")
				wantMissing(t, published(t, remote), "SYNTHETIC_B", "SYNTHETIC_C")
				other.use(t)
				syncNow(t, exitOK)
				for _, file := range []string{"decisions/b.md", "decisions/c.md", where} {
					if text, exists := other.text(file); exists {
						t.Errorf("另一台取得了 %s：\n%s", file, text)
					}
				}
			}
			// 只留下能確認的來源仍不解除。預覽不變更任何內容，代碼不符或預覽後內容有變動都不放行。
			held.use(t)
			put(t, held, map[string]string{where: plainEntry(c.id, "乙", c.body, []string{"memory:m-0c50", "user:2026-01-05"})})
			syncNow(t, exitOK, "--project", "none")
			out, code := previewRelease(t)
			wantContains(t, out, where, "memory:m-0c50（找得到，不受限）", "user:2026-01-05（只記日期）")
			wantMissing(t, out, "m-0c00", isolatedProject)
			if code == "" {
				t.Fatalf("沒有可以放行的內容：\n%s", out)
			}
			wantContains(t, syncNow(t, exitNeedsConfirm, "--project", "none", "--release", "--code", "0000000000"), "代碼與目前的內容不符")
			put(t, held, map[string]string{where: plainEntry(c.id, "乙", c.body, []string{"memory:m-0c50", "user:2026-01-05", "user:2026-01-08"})})
			wantContains(t, syncNow(t, exitNeedsConfirm, "--project", "none", "--release", "--code", code), "代碼與目前的內容不符")
			wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard")
			wantMissing(t, published(t, remote), "SYNTHETIC_B", "SYNTHETIC_C")
			// 使用者本人看過預覽後放行。
			_, code = previewRelease(t)
			wantMissing(t, syncNow(t, exitOK, "--project", "none", "--release", "--code", code), "標為 guard")
			for range 2 { // 放行過的不會因為剩下的紀錄再受保護一次
				wantMissing(t, syncNow(t, exitOK, "--project", "none"), "標為 guard")
			}
			wantContains(t, syncNow(t, exitNeedsConfirm, "--project", "none", "--release"), "沒有")
			wantContains(t, published(t, remote), "SYNTHETIC_B")
			other.use(t)
			syncNow(t, exitOK)
			if text, _ := other.text(where); !strings.Contains(text, c.body) {
				t.Errorf("確認後另一台沒有取得 %s", where)
			}
			if _, exists := other.text("decisions/c.md"); !exists && !c.stillUnproved {
				t.Error("確認後引用它的條目沒有恢復")
			}
		})
	}
}

type guardSource struct{ kind, form, date string } // kind：user（本人依據）、neutral（預設的日期）、ok（找得到且不受限）、bad（其餘）

type guardEntry struct {
	id, name, title, body string
	sources               []guardSource
	done                  bool // 現在的內容就是放行過的那一份
	stray                 bool // Git 的其他位置另有同一個識別、沒有確認過的版本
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

var listedLine = regexp.MustCompile(`(?m)^  - (\S+)　(m-\S+)　`)

// listed 是預覽列為可以放行的條目，各為檔案與識別。
func listed(out string) (list [][2]string) {
	yes, _, _ := strings.Cut(out, "下列還不能放行")
	yes, _, _ = strings.Cut(yes, "下列受保護的版本不在這台的工作檔")
	if !strings.Contains(yes, "下列受保護的內容可以放行") {
		return nil
	}
	for _, m := range listedLine.FindAllStringSubmatch(yes, -1) {
		list = append(list, [2]string{m[1], m[2]})
	}
	return list
}

// ready 是測試自己依規則推算的判準：沒有找不到對象、受限或沒有寫入權的來源，同一筆也沒有另一段不能確認。日期不影響。
func (e guardEntry) ready() bool {
	return !e.twin && !slices.ContainsFunc(e.sources, func(s guardSource) bool { return s.kind == "bad" })
}

// 對受保護的條目隨機施加改動與一般的寫入命令，每一步之後同步。任何不是專門確認的操作都不解除：
// 只有使用者以預覽的代碼放行、而且當時每個來源都能確認的條目，才可以進入遠端。最後全部放行，必須恢復。
func TestPropertyGuardsEndOnlyWhenConfirmed(t *testing.T) {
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
	kinds := map[string]string{}
	for _, s := range pool {
		kinds[s.form] = s.kind
	}
	dated := regexp.MustCompile(`^(user|assistant):\d{4}-\d{2}-\d{2}$`)
	eachSeed(t, 6, func(t *testing.T, r *rand.Rand) {
		first := guardEntry{id: "m-0c01", name: "decisions/b.md", title: "乙", body: "SYNTHETIC_B"}
		first.sources = []guardSource{pick(r, pool[12], pool[13])} // 引用受限的起點，否則一開始就沒有限制
		for range r.Intn(4) {
			first.sources = append(first.sources, pick(r, pool...))
		}
		held, _, remote := guardedLibrary(t, false, first.text(), pick(r, "memory:m-0c01", "file:decisions/b.md"))
		entries, allowed, markers, serial := []*guardEntry{&first}, map[string]bool{}, []string{"SYNTHETIC_B"}, 0
		citing := map[string]*guardEntry{} // 另外寫入、引用受保護條目的內容：被引用的那一筆放行後才可以送出
		next := func() int { serial++; return serial }
		checks := 0
		freed := map[string]bool{} // 放行過的檔案內容。放行綁在內容上，之後有任何變動又要重新確認
		state := func(e *guardEntry) string {
			text, _ := held.text(e.name)
			return e.name + "\x00" + text
		}
		check := func(step string) {
			t.Helper()
			for _, e := range entries {
				if e.done = freed[state(e)]; e.done {
					allowed[e.body] = true
				}
			}
			// 引用它的內容：每一步重新推算。被引用的條目現在的內容是放行過的那一份，而且其他位置沒有未確認的版本，才可以送出。
			for marker, e := range citing {
				allowed[marker] = allowed[marker] || e.done && !e.stray
			}
			out := syncNow(t, exitOK, "--project", "none")
			if checks++; checks%3 == 0 { // 讀取觸發的同步也不得送出。不使用亂數，各種子的步驟與上一輪相同
				runMunin("memory-read", "--project", "none")
				syncNow(t, exitOK, "--project", "none")
			}
			all := published(t, remote)
			for _, marker := range markers {
				if !allowed[marker] && strings.Contains(all, marker+"\n") {
					t.Fatalf("%s 之後，沒有放行的 %s 進入遠端\n%s", step, marker, out)
				}
			}
			// 逐筆核對：沒有放行過的這一份內容，不論正文是否與放行過的相同，都不在遠端的這個檔案。
			for _, e := range entries {
				if text, exists := held.text(e.name); exists && !e.done && gitText(remote, "show", "main:"+e.name) == text {
					t.Fatalf("%s 之後，%s 沒有放行的版本進入遠端：\n%s\n%s", step, e.name, text, out)
				}
			}
		}
		// reread 在寫入命令之後，以檔案的實際內容更新條目。命令自動加上的日期不影響判準。
		reread := func(e *guardEntry) {
			text, _ := held.text(e.name)
			for _, found := range memory.ParseDocument([]byte(text)).Entries() {
				if found.ID != e.id || found.Status != "active" {
					continue
				}
				e.title, e.body, e.sources = found.Title, strings.TrimSpace(found.Body), nil
				for _, source := range found.Sources {
					kind := cmp.Or(kinds[source], "bad")
					if kinds[source] == "" && dated.MatchString(source) {
						kind = "neutral"
					}
					kinds[source] = kind
					e.sources = append(e.sources, guardSource{kind, source, ""})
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
		// release 預覽後以代碼放行。預覽列出的每一筆都必須符合判準，放行後進入遠端的就是預覽列出的那些，不多也不少：
		// 列出的在放行後必須送出，沒有列出的由 check 確認沒有送出。change 是預覽之後、確認之前對 target 的變動，此時原代碼必須被拒絕。
		release := func(target *guardEntry, change func(e *guardEntry)) (step string) {
			out, code := previewRelease(t)
			var chosen []*guardEntry
			for _, item := range listed(out) {
				for _, e := range entries {
					if e.name != item[0] || e.id != item[1] {
						continue
					}
					if !e.ready() {
						t.Fatalf("預覽把不能放行的 %s 列為可以放行：\n%s\n%s", e.name, e.text(), out)
					}
					chosen = append(chosen, e)
				}
			}
			if code == "" || len(chosen) == 0 {
				return "預覽，沒有可以放行的"
			}
			if change != nil {
				e := target
				if !slices.Contains(chosen, e) {
					return "預覽，變動的那一筆不在其中"
				}
				change(e)
				put(t, held, map[string]string{e.name: e.text()})
				if result, out := runMunin("memory-sync", "--project", "none", "--release", "--code", code); result == exitOK {
					t.Fatalf("預覽之後 %s 有變動，原代碼仍被接受：\n%s\n%s", e.name, e.text(), out)
				}
				return "預覽之後變動，以原代碼確認"
			}
			syncNow(t, exitOK, "--project", "none", "--release", "--code", code)
			syncNow(t, exitOK, "--project", "none")
			// 逐筆核對預覽與遠端：每一筆的檔案在遠端就是放行時的內容，同一個識別在其中出現的次數與預覽列出的相同。
			counts := map[[2]string]int{}
			for _, item := range listed(out) {
				counts[item]++
			}
			for _, e := range chosen {
				text, _ := held.text(e.name)
				sent := gitText(remote, "show", "main:"+e.name)
				if freed[state(e)] = true; sent != text {
					t.Fatalf("預覽列出的 %s 放行後，遠端的內容不是放行的那一份：\n遠端 %q\n放行 %q\n%s", e.name, sent, text, out)
				}
				if n := strings.Count(sent, `"id":"`+e.id+`"`); n != counts[[2]string{e.name, e.id}] {
					t.Fatalf("%s 的 %s 在預覽列出 %d 次，遠端有 %d 次：\n%s", e.name, e.id, counts[[2]string{e.name, e.id}], n, out)
				}
			}
			return "以預覽的代碼放行"
		}
		for range 4 + r.Intn(7) {
			e := pick(r, entries...)
			old, step, write := e.name, "", true
			switch at := r.Intn(max(1, len(e.sources))); r.Intn(29) {
			case 0, 1: // 等價的寫法
				if len(e.sources) > 0 {
					s := &e.sources[at]
					s.form = pick(r, strings.ToUpper(s.form), s.form+"#x", " "+s.form+" ", strings.Replace(s.form, "/", "/./", 1), strings.Replace(s.form, "/", `\`, 1), s.form+"/.")
					if kinds[s.form] == "" {
						kinds[s.form] = s.kind
					}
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
			case 12:
				e.sources = slices.DeleteFunc(e.sources, func(s guardSource) bool { return s.kind == "bad" })
				step = "移除無法確認的來源"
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
				markers, citing[value] = append(markers, value), e
				runMunin("memory-write", "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", value, "--body", value, "--source", "memory:"+e.id, "--project", "none")
				step, write = "memory-write 新增引用它的條目", false
			case 17:
				runMunin("memory-sync", "--project", "none", "--release")
				step, write = "只預覽", false
			case 18:
				if result, out := runMunin("memory-sync", "--project", "none", "--release", "--code", "0000000000"); result == exitOK {
					t.Fatalf("錯的代碼被接受：\n%s", out)
				}
				step, write = "代碼不符", false
			case 19, 20:
				step, write = release(nil, nil), false
			case 21: // 同一個檔案多一段識別與正文相同、來源找不到對象的條目
				e.twin, step = true, "加上重複的段落"
			case 22:
				e.twin, step = false, "移除重複的段落"
			case 23: // 預覽之後只改標題的大小寫
				e.title += " Ab"
				put(t, held, map[string]string{e.name: e.text()})
				check("標題加上英文字")
				step, write = release(e, func(e *guardEntry) {
					e.title = strings.Map(func(c rune) rune {
						if unicode.IsUpper(c) {
							return unicode.ToLower(c)
						}
						return unicode.ToUpper(c)
					}, e.title)
				}), false
			case 26, 27, 28: // 把同一個識別的另一個版本放進索引或其他分支，工作檔維持原樣
				if text, exists := held.text(e.name); exists {
					variant := fmt.Sprintf("SYNTHETIC_X%d", next())
					markers = append(markers, variant)
					entry := plainEntry(e.id, e.title, variant, []string{"memory:m-0c50"})
					if step = "另一個版本放進索引"; r.Intn(2) == 0 { // 在另一個工作樹提交，不動這個工作樹的修改
						step = "另一個版本提交到其他分支"
						folder := filepath.Join(t.TempDir(), "side")
						held.git(t, "worktree", "add", "-q", "--detach", folder, "HEAD")
						aside := filepath.Join(folder, filepath.FromSlash(e.name))
						if err := errors.Join(os.MkdirAll(filepath.Dir(aside), 0o700), os.WriteFile(aside, []byte(entry), 0o600)); err != nil {
							t.Fatal(err)
						}
						gitIn(t, folder, "add", "-f", e.name)
						gitIn(t, folder, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic")
						held.git(t, "update-ref", fmt.Sprintf("refs/heads/side%d", next()), strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD")))
						held.git(t, "worktree", "remove", "--force", folder)
					} else {
						put(t, held, map[string]string{e.name: entry})
						held.git(t, "add", "-f", e.name)
						put(t, held, map[string]string{e.name: text})
					}
					e.stray, write = true, false
				}
			case 24, 25: // 預覽之後只對調段落的順序
				e.note = 1
				put(t, held, map[string]string{e.name: e.text()})
				check("加上手寫段落")
				step, write = release(e, func(e *guardEntry) { e.note = 2 }), false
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
		// 最後每一筆都改成可以確認，仍須由使用者放行。
		for _, e := range entries {
			e.twin, e.sources = false, slices.DeleteFunc(e.sources, func(s guardSource) bool { return s.kind == "bad" })
			put(t, held, map[string]string{e.name: e.text()})
		}
		check("全部可以確認，尚未放行")
		release(nil, nil)
		check("最後放行")
		for _, e := range entries {
			if text, _ := held.text(e.name); !e.done || gitText(remote, "show", "main:"+e.name) != text {
				t.Errorf("放行後 %s（%s）沒有恢復：\n%s", e.name, e.body, e.text())
			}
		}
	})
}

// 一般的寫入不是放行：使用者只要求更正標題，或採用一筆候選，受保護的正文都不會因此離開這台電腦。
// 每一步都核對遠端的全部物件與另一台實際取得的內容，最後由專門的確認放行。
func TestOrdinaryWritesDoNotReleaseGuards(t *testing.T) {
	const body = "SYNTHETIC_B 依據 m-0c00"
	for name, write := range map[string]func(t *testing.T, held device, version string){
		"更正標題": func(t *testing.T, held device, version string) {
			wantContains(t, munin(t, exitOK, "memory-write", "--basis", "requested", "--id", "m-0c01", "--seen", version, "--title", "EDITED", "--project", "none"), "munin memory-sync")
		},
		"採用候選": func(t *testing.T, held device, version string) {
			munin(t, exitNeedsConfirm, "memory-write", "--basis", "requested", "--id", "m-0c01", "--seen", "舊的版本", "--title", "EDITED", "--project", "none")
			pending := only(t, stored(t, held.library, "pending"))
			munin(t, exitOK, "memory-pending", "--id", pending.ID, "--seen", pending.Version(), "--current", version, "--accept", "--project", "none")
		},
	} {
		t.Run(name, func(t *testing.T) {
			held, other, remote := guardedLibrary(t, true, plainEntry("m-0c01", "乙", body, []string{"user:2026-01-05"}), "memory:m-0c01")
			onDay(t, "2026-01-09") // 寫入命令自動加上的日期是新的
			write(t, held, memory.ParseDocument([]byte(held.read(t, "decisions/b.md"))).Entries()[0].Version())
			text := held.read(t, "decisions/b.md")
			wantContains(t, text, "EDITED", "user:2026-01-09", body)
			for range 2 {
				held.use(t)
				wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard")
				wantMissing(t, published(t, remote), "SYNTHETIC_B", "SYNTHETIC_C")
				wantMissing(t, readFile(t, filepath.Join(held.home, ".munin", "sync-limits.json")), "released")
				other.use(t)
				syncNow(t, exitOK)
				for _, file := range []string{"decisions/b.md", "decisions/c.md"} {
					if got, exists := other.text(file); exists {
						t.Errorf("另一台取得了 %s：\n%s", file, got)
					}
				}
			}
			held.use(t)
			out, code := previewRelease(t)
			wantContains(t, out, "decisions/b.md", "m-0c01")
			wantMissing(t, syncNow(t, exitOK, "--project", "none", "--release", "--code", code), "標為 guard")
			wantContains(t, published(t, remote), body)
			other.use(t)
			syncNow(t, exitOK)
			if got, _ := other.text("decisions/b.md"); !strings.Contains(got, body) || !strings.Contains(got, "EDITED") {
				t.Errorf("放行後另一台沒有取得正文：\n%s", got)
			}
		})
	}
}

// 檔案受保護時，其中還有不能確認的條目就不放行整個檔案，即使原本的那一筆已經可以確認。
func TestGuardedFilesAreReleasedWhole(t *testing.T) {
	held, other, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "file:decisions/b.md")
	ready := plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c50"})
	put(t, held, map[string]string{"decisions/b.md": ready + "\n" + plainEntry("m-0c03", "新", "SYNTHETIC_NEW", []string{"memory:m-0c00"})})
	for range 2 {
		held.use(t)
		syncNow(t, exitOK, "--project", "none")
		out, code := previewRelease(t)
		wantContains(t, out, "還不能放行", "m-0c03", "第 1 個來源找不到對象", "目前沒有可以放行的內容")
		if code != "" {
			t.Errorf("還有不能確認的條目，不應給代碼：\n%s", out)
		}
		wantMissing(t, published(t, remote), "SYNTHETIC_B", "SYNTHETIC_NEW", "SYNTHETIC_C")
		other.use(t)
		syncNow(t, exitOK)
		if _, exists := other.text("decisions/b.md"); exists {
			t.Error("另一台取得了整個檔案")
		}
	}
	held.use(t)
	put(t, held, map[string]string{"decisions/b.md": ready + "\n" + plainEntry("m-0c03", "新", "SYNTHETIC_NEW", []string{"memory:m-0c50"})})
	syncNow(t, exitOK, "--project", "none")
	out, code := previewRelease(t)
	wantContains(t, out, "m-0c01", "m-0c03")
	syncNow(t, exitOK, "--project", "none", "--release", "--code", code)
	syncNow(t, exitOK, "--project", "none")
	wantContains(t, published(t, remote), "SYNTHETIC_B", "SYNTHETIC_NEW", "SYNTHETIC_C")
}

const readOnlyProject = "p-00000000000000bb"

// 放行需要對內容所屬範圍的寫入權。唯讀、被隔離與隨拋的對話都不能放行，也看不到無權查看的內容在哪裡。
// 上一版留下的保護紀錄沒有新的欄位，同樣一直受保護，直到放行。
func TestOnlyAuthorizedConversationsRelease(t *testing.T) {
	held, _, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
	file := filepath.Join(held.home, ".munin", "sync-limits.json")
	var records []map[string]any
	if err := json.Unmarshal([]byte(readFile(t, file)), &records); err != nil {
		t.Fatal(err)
	}
	for _, one := range records { // 改成上一版的格式
		if one["place"] == "guard" {
			delete(one, "text")
			one["seen"], one["vouched"], one["confirmed"] = []string{"0123456789abcdef"}, []string{"2026-01-01"}, true // 較早的開發版本自動寫下的確認不採信
		}
	}
	data, _ := json.Marshal(records)
	write(t, file, string(data))
	put(t, held, map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c50", "user:2026-01-07"})})
	wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard")
	// 對話可以同步，但內容屬於唯讀的專案：看得到，不能放行。
	ready := held.read(t, "decisions/b.md")
	put(t, held, map[string]string{"decisions/b.md": strings.Replace(ready, `"scope":["global"]`, `"scope":["project:`+readOnlyProject+`"]`, 1)})
	if out, code := previewRelease(t); code != "" || !strings.Contains(out, "沒有寫入權") {
		t.Errorf("唯讀範圍的內容不應給代碼：\n%s", out)
	}
	put(t, held, map[string]string{"decisions/b.md": ready})
	_, code := previewRelease(t)
	if code == "" {
		t.Fatal("有寫入權的對話應該可以放行")
	}
	for name, limit := range map[string][]string{
		"唯讀的專案":  {readOnlyProject},
		"被隔離的專案": nil,
	} {
		project := isolatedProject
		if limit != nil {
			project = readOnlyProject
		}
		_, out := runMunin("memory-sync", "--project", project, "--release", "--code", code)
		wantMissing(t, out, "decisions/b.md", "m-0c01", "--code")
		wantMissing(t, published(t, remote), "SYNTHETIC_B")
		if strings.Contains(readFile(t, file), "released") {
			t.Errorf("%s 的對話放行了內容：\n%s", name, out)
		}
	}
	t.Setenv("MUNIN_EPHEMERAL", "1")
	_, out := runMunin("memory-sync", "--project", "none", "--release", "--code", code)
	wantMissing(t, out, "decisions/b.md", "m-0c01")
	held.use(t)
	wantMissing(t, published(t, remote), "SYNTHETIC_B")
	wantMissing(t, readFile(t, file), "released")
	syncNow(t, exitOK, "--project", "none", "--release", "--code", code)
	wantContains(t, published(t, remote), "SYNTHETIC_B")
}

// 預覽只讀取：各種起始狀態下，預覽前後整個家目錄（記憶庫、狀態目錄與 Git 目錄）逐位元組相同。
func TestReleasePreviewChangesNothing(t *testing.T) {
	const secret = "\n密碼 password=Synthetic-Pa55word-123\n"
	guarded := func(t *testing.T) device {
		held, _, _ := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
		return held
	}
	for name, start := range map[string]func(t *testing.T) device{
		"一般記憶庫": func(t *testing.T) device {
			d := newDevice(t, "agents-memory")
			put(t, d, map[string]string{"topics/a.md": plainEntry("m-0c50", "公開", "SYNTHETIC_PUBLIC", []string{"user:2026-01-05"})})
			syncNow(t, exitOK)
			return d
		},
		"尚未建立 Git": func(t *testing.T) device {
			d := newDevice(t, "agents-memory")
			if err := os.RemoveAll(filepath.Join(d.library, ".git")); err != nil {
				t.Fatal(err)
			}
			put(t, d, map[string]string{"topics/a.md": plainEntry("m-0c50", "公開", "SYNTHETIC_PUBLIC", []string{"user:2026-01-05"}), "topics/run.log": "SYNTHETIC_LOG\n"})
			return d
		},
		"有未納入的檔案": func(t *testing.T) device {
			_, b, _ := twoDevices(t, nil)
			b.use(t)
			put(t, b, map[string]string{"topics/a.md": "# 甲" + secret, "topics/b.md": "# 乙" + secret})
			runMunin("memory-sync", "--event", "end")
			wantContains(t, readFile(t, filepath.Join(b.home, ".munin", "sync.json")), `"held":2`)
			return b
		},
		"有保護": guarded,
		"保護的內容已變更": func(t *testing.T) device {
			held := guarded(t)
			put(t, held, map[string]string{"decisions/b.md": plainEntry("m-0c77", "乙", "SYNTHETIC_B 改寫", []string{"memory:m-0c50"})})
			return held
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := start(t)
			d.use(t)
			before := snapshot(t, d.home)
			for range 2 {
				code, out := runMunin("memory-sync", "--release", "--project", "none")
				if after := snapshot(t, d.home); code != exitNeedsConfirm || !maps.Equal(before, after) {
					for file := range joinNames(before, after) {
						if before[file] != after[file] {
							t.Errorf("預覽改變了 %s：\n前 %q\n後 %q", file, before[file], after[file])
						}
					}
					t.Errorf("結束碼 %d：%s", code, out)
				}
			}
			if name != "尚未建立 Git" { // 代碼不符的確認同樣什麼都不寫。還沒同步過時，同步本身會先建立設備識別與鎖
				code, out := runMunin("memory-sync", "--release", "--code", "0000000000", "--project", "none")
				if after := snapshot(t, d.home); code != exitNeedsConfirm || !maps.Equal(before, after) {
					t.Errorf("代碼不符的確認改變了內容，結束碼 %d：%s", code, out)
				}
			}
			if code, _ := runMunin("memory-sync", "--release", "--event", "manual", "--project", "none"); code != exitUsage {
				t.Errorf("--release 不接受 --event，結束碼 %d", code)
			}
		})
	}
}

// 帶代碼的確認在每一個等鎖點都以當下的狀態重新算出同一份計畫。等待期間內容、來源、授權或保護的範圍有變動時不放行。
// 放行在第一次取得記憶庫的鎖時核對、保存並提交。在那之前的等待：紀錄、本機 Git 與遠端都不變。
// 在那之後的等待：停止，變動後的內容不進入本機 Git，遠端不變。
func TestReleaseWaitsFollowTheLatestState(t *testing.T) {
	scoped := func(body string, sources ...string) string {
		return strings.Replace(plainEntry("m-0c01", "乙", body, sources), `"scope":["global"]`, `"scope":["project:p-00000000000000cc"]`, 1)
	}
	limits := func(t *testing.T, d device, level string) {
		d.editConfig(t, "access_limits", map[string]string{"project:" + isolatedProject: "isolated", "project:" + readOnlyProject: "read-only", "project:p-00000000000000cc": level})
	}
	// 同一個檔案另有一段屬於隔離專案的內容：確認可以保存，但整個檔案不會提交。
	const uncommitted = "改正文，檔案另有不能同步的內容"
	const partly = "改正文，另一個一起確認的檔案沒有提交"
	hidden := strings.Replace(plainEntry("m-0c08", "隔離", "SYNTHETIC_HIDDEN", []string{"user:2026-01-05"}), `"scope":["global"]`, `"scope":["project:`+isolatedProject+`"]`, 1)
	setting := func(key string, value map[string]string) func(t *testing.T, held, other device) {
		return func(t *testing.T, held, _ device) { held.editConfig(t, key, value) }
	}
	changes := map[string]func(t *testing.T, held, other device){
		"改成純本機": setting("preferences", map[string]string{"sync_storage": "local"}),
		"改成手動":  setting("preferences", map[string]string{"sync_timing": "manual"}), // 使用者要求的同步不受影響，確認照常完成
		"更換執行者": func(t *testing.T, held, _ device) {
			write(t, filepath.Join(held.library, ".git", "munin-executor"), "d-0000000000000001\n")
		},
		"改正文": func(t *testing.T, held, _ device) {
			put(t, held, map[string]string{"decisions/b.md": scoped("SYNTHETIC_B LATER", "memory:m-0c50")})
		},
		partly: func(t *testing.T, held, _ device) {
			put(t, held, map[string]string{"decisions/b.md": scoped("SYNTHETIC_B LATER", "memory:m-0c50")})
		},
		uncommitted: func(t *testing.T, held, _ device) {
			put(t, held, map[string]string{"decisions/b.md": scoped("SYNTHETIC_B LATER", "memory:m-0c50") + "\n" + hidden})
		},
		"改來源": func(t *testing.T, held, _ device) {
			put(t, held, map[string]string{"decisions/b.md": scoped("SYNTHETIC_B", "memory:m-0c99")})
		},
		"範圍改為唯讀": func(t *testing.T, held, _ device) { limits(t, held, "read-only") },
		"範圍改為隔離": func(t *testing.T, held, _ device) { limits(t, held, "isolated") },
		"改保護的範圍": func(t *testing.T, held, _ device) {
			file := filepath.Join(held.home, ".munin", "sync-limits.json")
			var records []map[string]any
			if err := json.Unmarshal([]byte(readFile(t, file)), &records); err != nil {
				t.Fatal(err)
			}
			// 多一項保護同一筆內容的紀錄：內容沒有變，要解除的範圍變了
			data, _ := json.Marshal(append(records, map[string]any{"place": "guard", "id": "m-0c01", "path": "decisions/earlier.md", "text": "0000"}))
			write(t, file, string(data))
		},
		"另一台送入變更": func(t *testing.T, held, other device) { // 來源所在的檔案被另一台刪除
			other.use(t)
			remove(t, other, "topics/x.md")
			syncNow(t, exitOK)
			held.use(t)
		},
	}
	for point, at := range waitPoints {
		for change, apply := range changes {
			if change == "另一台送入變更" && at.fetched {
				continue // 已經取得遠端的內容，這次同步看不到之後才送入的變更
			}
			t.Run(point+"/"+change, func(t *testing.T) {
				held, other, remote := guardedLibrary(t, false, scoped("SYNTHETIC_B", "memory:m-0c00"), "memory:m-0c01")
				put(t, held, map[string]string{"decisions/b.md": scoped("SYNTHETIC_B 改寫", "memory:m-0c50")}) // 改寫後還沒有同步過，新的保護紀錄尚未保存
				if change == uncommitted {
					put(t, held, map[string]string{"decisions/b.md": scoped("SYNTHETIC_B 改寫", "memory:m-0c50") + "\n" + hidden})
				}
				if change == partly { // 第二個檔案的條目正文相同，同樣受保護；它的檔案另有不能同步的內容
					put(t, held, map[string]string{"decisions/b2.md": strings.Replace(scoped("SYNTHETIC_B 改寫", "memory:m-0c50"), "m-0c01", "m-0c0b", 1) + "\n" + hidden})
				}
				other.use(t) // 另一台先送出一項設定與一個檔案，這台才有內容可以取得
				syncNow(t, exitOK)
				put(t, other, map[string]string{"settings.json": `{"preferences":{"notify_mode":"quiet"}}`, "topics/new.md": "# 新內容\n"})
				syncNow(t, exitOK)
				held.use(t)
				_, code := previewRelease(t)
				if code == "" {
					t.Fatal("沒有可以放行的內容")
				}
				file := filepath.Join(held.home, ".munin", "sync-limits.json")
				limitsBefore, head, sent := readFile(t, file), held.git(t, "rev-parse", "HEAD"), gitIn(t, remote, "for-each-ref")
				executor := readFile(t, filepath.Join(held.library, ".git", "munin-executor"))
				ready, resume := filepath.Join(t.TempDir(), "ready"), filepath.Join(t.TempDir(), "resume")
				var unlock func()
				var err error
				waiting := func() bool { return true }
				if at.fetched {
					hook := filepath.Join(held.library, ".git", "hooks", "reference-transaction")
					write(t, hook, "#!/bin/sh\n[ \"$1\" = committed ] && grep -q refs/remotes/ || exit 0\ntouch '"+ready+"'\nwhile [ ! -e '"+resume+"' ]; do sleep 0.02; done\n")
					if err := os.Chmod(hook, 0o700); err != nil {
						t.Fatal(err)
					}
					waiting = func() bool {
						if _, err := os.Stat(ready); err != nil {
							return false
						}
						if unlock == nil {
							unlock, err = memory.TryLock(at.lock(held))
							write(t, resume, "")
						}
						return true
					}
				} else {
					unlock, err = memory.TryLock(at.lock(held))
				}
				var result int
				var out string
				done := make(chan struct{})
				go func() {
					defer close(done)
					result, out = runMunin("memory-sync", "--project", "none", "--release", "--code", code)
				}()
				for deadline := time.Now().Add(8 * time.Second); !waiting(); time.Sleep(10 * time.Millisecond) {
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
				time.Sleep(100 * time.Millisecond)
				apply(t, held, other)
				after := readFile(t, file) // 變更本身可能改了紀錄
				if change != "改保護的範圍" {
					after = limitsBefore
				}
				unlock()
				<-done
				held.use(t)
				stops := change != "改成純本機" && change != "改成手動" && change != "更換執行者" // 這三種不是失敗，只是這次不由它同步
				if result == exitOK && stops {
					t.Errorf("等待期間有變動仍然完成：\n%s", out)
				}
				if log := held.git(t, "log", "-p", "--all"); strings.Contains(log, "LATER") || strings.Contains(log, "m-0c99") {
					t.Errorf("變動後的內容進入本機 Git：\n%s", out)
				}
				if change != "另一台送入變更" && change != "改成手動" {
					if got := gitIn(t, remote, "for-each-ref"); got != sent {
						t.Errorf("遠端改變了：\n%s", out)
					}
				}
				if change != "改成手動" {
					wantMissing(t, published(t, remote), "SYNTHETIC_B")
				}
				applied := point != "開始" && point != "提交前" && point != "共用的鎖" || change == "另一台送入變更" || change == "改成手動"
				if !applied && (readFile(t, file) != after || held.git(t, "rev-parse", "HEAD") != head) {
					t.Errorf("取得鎖以前就保存了放行或提交：\n%s\n%s", readFile(t, file), out)
				}
				if _, attached, found := strings.Cut(out, "請使用者依下列預覽重新確認。\n"); stops && found {
					_, alone := runMunin("memory-sync", "--project", "none", "--release")
					if _, alone, _ = strings.Cut(alone, "需要使用者決定："); attached != alone {
						t.Errorf("被拒時附帶的預覽與單獨執行預覽不同：\n附帶：\n%s\n單獨：\n%s", attached, alone)
					}
				} else if stops {
					t.Errorf("被拒時沒有附帶預覽：\n%s", out)
				}
				if stops { // 輸出如實反映已經保存的狀態
					want := "沒有放行，也沒有繼續同步"
					if applied {
						want = "先前確認的內容已經提交到本機，尚未送出"
					}
					if applied && change == partly {
						want = "確認已經保存。確認的 2 段內容中，1 段已提交到本機，1 段沒有提交。之後內容又有變動"
						if log := held.git(t, "log", "-p", "--all", "--", "decisions/b2.md"); log != "" {
							t.Errorf("沒有提交的檔案出現在本機 Git：\n%s", log)
						}
						wantContains(t, held.git(t, "show", "HEAD:decisions/b.md"), "SYNTHETIC_B 改寫")
					}
					if applied && change == uncommitted { // 確認保存了，內容卻沒有提交：不得回報已提交
						want = "確認已經保存，但確認的內容沒有提交到本機"
						wantMissing(t, out, "已經提交到本機，尚未送出")
						wantMissing(t, held.git(t, "log", "-p", "--all"), "SYNTHETIC_B")
					}
					wantContains(t, out, want)
				}
				// 還原執行條件，再改一次正文。之後一般的同步與讀取觸發的同步，都只能送出確認過的那一份。
				held.editConfig(t, "preferences", map[string]string{})
				limits(t, held, "read-write")
				write(t, filepath.Join(held.library, ".git", "munin-executor"), executor)
				if text, _ := held.text("decisions/b.md"); !strings.Contains(text, "LATER") && !strings.Contains(text, "m-0c99") {
					put(t, held, map[string]string{"decisions/b.md": scoped("SYNTHETIC_B AFTER", "memory:m-0c50")})
				}
				for _, command := range []string{"memory-sync", "memory-read", "memory-sync"} {
					runMunin(command, "--project", "none")
				}
				other.use(t)
				runMunin("memory-sync")
				got, _ := other.text("decisions/b.md")
				if all := published(t, remote) + got; strings.Contains(all, "LATER") || strings.Contains(all, "m-0c99") || strings.Contains(all, "AFTER") {
					t.Errorf("確認被拒之後，沒有確認過的版本送到了遠端或另一台：\n%s\n%s", got, out)
				}
				if !applied && strings.Contains(published(t, remote), "SYNTHETIC_B") {
					t.Errorf("沒有放行的內容送到了遠端：\n%s", out)
				}
			})
		}
	}
}

// 來源解析到的對象，沿著引用一路到底，這次對話都要有寫入權。唯讀專案的條目不論直接、以檔案或間接引用，都不能作為放行的依據，也不說出它在哪裡。
func TestReleaseNeedsWritableSources(t *testing.T) {
	sources := map[string]string{"間接引用": "memory:m-0c61", "經檔案的連結": "file:topics/alias.md", "經目錄的連結": "file:other/ro.md", "經目錄的連結再間接": "file:other/via.md"}
	for i, form := range citeForms { // 引用的每一種寫法，對象是唯讀專案的條目時都不得放行
		sources[fmt.Sprint("寫法 ", i)] = form("m-0c60", "topics/ro.md")
	}
	for name, source := range sources {
		t.Run(name, func(t *testing.T) {
			held, other, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
			linkTo(t, held, "ro.md", "topics/alias.md")
			linkTo(t, held, "topics", "other")
			put(t, held, map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{source})})
			syncNow(t, exitOK, "--project", "none")
			out, code := previewRelease(t)
			wantContains(t, out, "decisions/b.md", "第 1 個來源屬於這次對話沒有寫入權的範圍", "目前沒有可以放行的內容")
			wantMissing(t, out, "m-0c60", "0C60", "ro.md", "RO.MD", "alias", readOnlyProject)
			if code != "" {
				t.Errorf("來源屬於唯讀的專案，不應給代碼：\n%s", out)
			}
			syncNow(t, exitOK, "--project", "none")
			wantMissing(t, published(t, remote), "SYNTHETIC_B", "SYNTHETIC_C")
			other.use(t)
			syncNow(t, exitOK)
			if _, exists := other.text("decisions/b.md"); exists {
				t.Error("另一台取得了受保護的條目")
			}
		})
	}
}

// 代碼綁定每一段的原文與它在檔案中的位置。預覽之後只改標題的大小寫，或只對調段落的順序，原代碼都不能再用。
// 同一個檔案中識別與正文都相同的兩段，各依自己的來源判定，其中一段不能確認就不給代碼。
func TestReleaseCodeBindsEverySegment(t *testing.T) {
	held, _, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "file:decisions/b.md")
	first := plainEntry("m-0c01", "Title one", "SYNTHETIC_B", []string{"user:2026-01-05"})
	twin := plainEntry("m-0c01", "Title two", "SYNTHETIC_B", []string{"memory:m-0c00"})
	put(t, held, map[string]string{"decisions/b.md": first + "\n" + twin})
	syncNow(t, exitOK, "--project", "none")
	out, code := previewRelease(t)
	wantContains(t, out, "第 1 個來源找不到對象", "目前沒有可以放行的內容")
	if code != "" {
		t.Errorf("有一段不能確認，不應給代碼：\n%s", out)
	}
	second := plainEntry("m-0c04", "Title two", "SYNTHETIC_D", []string{"memory:m-0c50"})
	for name, changed := range map[string]string{
		"標題的大小寫": strings.Replace(first, "Title one", "TITLE ONE", 1) + "\n" + second,
		"段落的順序":  second + "\n" + first,
	} {
		put(t, held, map[string]string{"decisions/b.md": first + "\n" + second})
		syncNow(t, exitOK, "--project", "none")
		_, code := previewRelease(t)
		if code == "" {
			t.Fatal("沒有可以放行的內容")
		}
		put(t, held, map[string]string{"decisions/b.md": changed})
		wantContains(t, syncNow(t, exitNeedsConfirm, "--project", "none", "--release", "--code", code), "代碼與目前的內容不符")
		syncNow(t, exitOK, "--project", "none")
		if all := published(t, remote); strings.Contains(all, "SYNTHETIC_B") || strings.Contains(all, "SYNTHETIC_D") {
			t.Errorf("只改%s，原代碼仍然放行", name)
		}
	}
	_, code = previewRelease(t)
	syncNow(t, exitOK, "--project", "none", "--release", "--code", code)
	wantContains(t, published(t, remote), "SYNTHETIC_B", "SYNTHETIC_D")

	// 紀錄只指出識別時，檔案中另一段沒有受保護的內容移到它前面，它的位置變了，原代碼同樣不能再用。
	t.Run("位置", func(t *testing.T) {
		held, _, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
		entry, note := plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c50"}), "## 備註\n合成的手寫內容\n"
		put(t, held, map[string]string{"decisions/b.md": entry + "\n" + note})
		syncNow(t, exitOK, "--project", "none")
		_, code := previewRelease(t)
		if code == "" {
			t.Fatal("沒有可以放行的內容")
		}
		put(t, held, map[string]string{"decisions/b.md": note + "\n" + entry})
		wantContains(t, syncNow(t, exitNeedsConfirm, "--project", "none", "--release", "--code", code), "代碼與目前的內容不符")
		wantMissing(t, published(t, remote), "SYNTHETIC_B")
	})
}

// 放行綁在內容上。放行過的那一份可以同步；之後正文、來源或位置有任何變動，它又是受保護的內容，
// 一般的同步與讀取觸發的同步都不送出，重新預覽與確認之後才送出。改回放行過的那一份時不必再確認。
func TestReleaseCoversOnlyTheConfirmedContent(t *testing.T) {
	held, other, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
	confirmed := plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c50"})
	put(t, held, map[string]string{"decisions/b.md": confirmed})
	syncNow(t, exitOK, "--project", "none")
	_, code := previewRelease(t)
	syncNow(t, exitOK, "--project", "none", "--release", "--code", code)
	arrives := func(want string) {
		t.Helper()
		held.use(t)
		for _, command := range []string{"memory-sync", "memory-read", "memory-sync"} {
			runMunin(command, "--project", "none")
		}
		other.use(t)
		runMunin("memory-sync")
		if got, _ := other.text("decisions/b.md"); got != want {
			t.Errorf("另一台的內容：\n%s\n應為：\n%s", got, want)
		}
		if got := gitText(remote, "show", "main:decisions/b.md"); got != want {
			t.Errorf("遠端的內容：\n%s\n應為：\n%s", got, want)
		}
		held.use(t)
	}
	arrives(confirmed)
	for name, changed := range map[string]string{
		"正文": plainEntry("m-0c01", "乙", "SYNTHETIC_B LATER", []string{"memory:m-0c50"}),
		"來源": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c50", "memory:m-0c99"}),
		"標題": plainEntry("m-0c01", "乙之二", "SYNTHETIC_B", []string{"memory:m-0c50"}),
		"位置": "## 備註\n合成的手寫內容\n\n" + confirmed,
	} {
		put(t, held, map[string]string{"decisions/b.md": changed})
		arrives(confirmed)
		wantContains(t, syncNow(t, exitOK, "--project", "none"), "標為 guard")
		if name == "來源" {
			continue // 找不到對象的來源不能放行
		}
		_, code := previewRelease(t)
		if code == "" {
			t.Fatalf("改了%s之後應該可以重新放行", name)
		}
		syncNow(t, exitOK, "--project", "none", "--release", "--code", code)
		arrives(changed)
		put(t, held, map[string]string{"decisions/b.md": confirmed}) // 放行過的那一份
		arrives(confirmed)
	}
}

// releasedLibrary 建立受保護的 B 並放行甲版，丙引用 B。兩台設備都已取得甲版與丙。
func releasedLibrary(t *testing.T) (held, other device, remote, first string) {
	t.Helper()
	held, other, remote = guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
	first = plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c50"})
	put(t, held, map[string]string{"decisions/b.md": first})
	syncNow(t, exitOK, "--project", "none")
	_, code := previewRelease(t)
	syncNow(t, exitOK, "--project", "none", "--release", "--code", code)
	syncNow(t, exitOK, "--project", "none")
	other.use(t)
	syncNow(t, exitOK)
	if text, _ := other.text("decisions/c.md"); !strings.Contains(text, "SYNTHETIC_C") {
		t.Fatal("放行之後另一台沒有取得引用它的條目")
	}
	held.use(t)
	return held, other, remote, first
}

// 同一個識別在任何一處現在的版本還沒有確認時，引用它的內容不同步，直接與間接的都一樣。
// 每一種位置 × 送出、完整接收、讀取觸發接收各有一格，工作檔始終是放行過的甲版。
func TestUnconfirmedVersionsElsewhereStillLimit(t *testing.T) {
	second := plainEntry("m-0c01", "乙", "SYNTHETIC_B SECOND", []string{"memory:m-0c50"})
	derived := map[string]string{
		"decisions/c.md": plainEntry("m-0c02", "丙", "SYNTHETIC_C NEWER", []string{"memory:m-0c01"}),
		"decisions/d.md": plainEntry("m-0c05", "丁", "SYNTHETIC_D", []string{"memory:m-0c02"}),
	}
	author := []string{"-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid"}
	places := map[string]func(t *testing.T, held, other device, first string){
		"索引": func(t *testing.T, held, _ device, first string) {
			put(t, held, map[string]string{"decisions/b.md": second})
			held.git(t, "add", "decisions/b.md")
			put(t, held, map[string]string{"decisions/b.md": first})
		},
		"其他分支": func(t *testing.T, held, _ device, first string) {
			branch := strings.TrimSpace(held.git(t, "branch", "--show-current"))
			held.git(t, "checkout", "-q", "-b", "other")
			put(t, held, map[string]string{"decisions/b.md": second})
			held.git(t, "add", "decisions/b.md")
			held.git(t, append(slices.Clone(author), "commit", "-qm", "synthetic")...)
			held.git(t, "checkout", "-q", branch)
		},
		"剛取得的遠端": func(t *testing.T, held, other device, _ string) {
			other.use(t)
			put(t, other, map[string]string{"decisions/b.md": second})
			syncNow(t, exitOK)
			held.use(t)
		},
	}
	for place, prepare := range places {
		for _, path := range []string{"送出", "完整接收", "讀取觸發接收"} {
			t.Run(place+"/"+path, func(t *testing.T) {
				held, other, remote, first := releasedLibrary(t)
				prepare(t, held, other, first)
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
				if got := held.read(t, "decisions/b.md"); got != first {
					t.Errorf("工作檔不再是放行過的版本：\n%s", got)
				}
				if path == "送出" {
					_, out := runMunin("memory-sync", "--project", "none")
					wantContains(t, out, "還有沒有確認過的版本", "munin memory-sync --release")
					wantMissing(t, out, "已不在這台電腦", "標有 gone")
					all := published(t, remote)
					wantMissing(t, all, "SYNTHETIC_C NEWER", "SYNTHETIC_D")
					if place != "剛取得的遠端" {
						wantMissing(t, all, "SECOND")
					}
					other.use(t)
					syncNow(t, exitOK)
					if text, exists := other.text("decisions/d.md"); exists {
						t.Errorf("另一台取得了間接引用的內容：\n%s", text)
					}
					return
				}
				if text, _ := held.text("decisions/c.md"); strings.Contains(text, "NEWER") {
					t.Errorf("寫入了引用未確認版本的內容：\n%s", text)
				}
				if text, exists := held.text("decisions/d.md"); exists {
					t.Errorf("寫入了間接引用未確認版本的內容：\n%s", text)
				}
			})
		}
	}
}

// 預覽列出每一個尚未確認的現在版本與它在哪裡，不會在還有未確認的版本時說沒有受保護的內容。
// 兩台各自確認了不同的版本時，照預覽的指示處理後兩台收斂，雙方的內容都還在，沒有未確認的版本進入遠端。
func TestPreviewListsVersionsElsewhere(t *testing.T) {
	held, other, remote, first := releasedLibrary(t)
	left := strings.Replace(first, "SYNTHETIC_B", "SYNTHETIC_B LEFT", 1)
	right := strings.Replace(first, "SYNTHETIC_B", "SYNTHETIC_B RIGHT", 1)
	other.use(t) // 另一台沒有保護，直接改成它的版本並送出
	put(t, other, map[string]string{"decisions/b.md": left})
	syncNow(t, exitOK)
	held.use(t)
	put(t, held, map[string]string{"decisions/b.md": right})
	syncNow(t, exitOK, "--project", "none")
	_, code := previewRelease(t)
	runMunin("memory-sync", "--project", "none", "--release", "--code", code)
	for range 2 {
		runMunin("memory-sync", "--project", "none")
	}
	wantMissing(t, published(t, remote), "RIGHT")
	out, _ := previewRelease(t)
	wantContains(t, out, "decisions/b.md", "m-0c01", "其他設備送來的版本（refs/remotes/origin/", "git show", "另存成新的條目")
	wantMissing(t, out, "目前沒有受保護的內容")
	// 照指示：這台的檔案改成對方的版本，這台原有的內容另存成新的條目，再預覽並確認。
	put(t, held, map[string]string{"decisions/b.md": left, "decisions/right.md": plainEntry("m-0c09", "乙的另一個版本", "SYNTHETIC_B RIGHT", []string{"memory:m-0c50"})})
	out, code = previewRelease(t)
	wantContains(t, out, "decisions/right.md")
	wantMissing(t, out, "其他設備送來的版本")
	syncNow(t, exitOK, "--project", "none", "--release", "--code", code)
	syncNow(t, exitOK, "--project", "none")
	other.use(t)
	syncNow(t, exitOK)
	for _, d := range []device{held, other} {
		if got := d.read(t, "decisions/b.md") + d.read(t, "decisions/right.md"); !strings.Contains(got, "LEFT") || !strings.Contains(got, "RIGHT") {
			t.Errorf("兩台沒有收斂，或少了一方的內容：\n%s", got)
		}
	}
	if held.read(t, "decisions/b.md") != other.read(t, "decisions/b.md") || gitText(remote, "show", "main:decisions/right.md") != held.read(t, "decisions/right.md") {
		t.Error("遠端與兩台的內容不一致")
	}
	held.use(t)
	wantContains(t, syncNow(t, exitNeedsConfirm, "--project", "none", "--release"), "目前沒有受保護的內容")
}

// 輸出只說實際發生的事。確認已經保存、但同一個檔案還有其他不能同步的內容時，不會回報已經提交。
func TestReleaseReportsWhatHappened(t *testing.T) {
	hidden := strings.Replace(plainEntry("m-0c08", "隔離", "SYNTHETIC_HIDDEN", []string{"user:2026-01-05"}), `"scope":["global"]`, `"scope":["project:`+isolatedProject+`"]`, 1)
	for name, c := range map[string]struct {
		extra, want, absent string
		committed           bool
	}{
		"已提交": {"", "遠端：已同步", "沒有提交到本機", true},
		"同一個檔案還有不能同步的內容": {"\n" + hidden, "確認已經保存。確認的內容沒有提交到本機", "已經提交到本機", false},
	} {
		t.Run(name, func(t *testing.T) {
			held, _, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
			put(t, held, map[string]string{"decisions/b.md": plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c50"}) + c.extra})
			syncNow(t, exitOK, "--project", "none")
			_, code := previewRelease(t)
			if code == "" {
				t.Fatal("沒有可以放行的內容")
			}
			out := syncNow(t, exitOK, "--project", "none", "--release", "--code", code)
			wantContains(t, out, c.want)
			wantMissing(t, out, c.absent)
			wantContains(t, readFile(t, filepath.Join(held.home, ".munin", "sync-limits.json")), `"released"`)
			if got := strings.Contains(held.git(t, "log", "-p", "--all"), "SYNTHETIC_B"); got != c.committed {
				t.Errorf("本機 Git 含確認的內容：%v，輸出：\n%s", got, out)
			}
			if got := strings.Contains(published(t, remote), "SYNTHETIC_B"); got != c.committed {
				t.Errorf("遠端含確認的內容：%v", got)
			}
		})
	}
}

// aside 把一個檔案的另一個版本放進 Git 的某個位置，不動這個工作樹的檔案。where 是「索引」「stash」或「分支:<名稱>」。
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
		d.git(t, "update-ref", "refs/heads/"+strings.TrimPrefix(where, "分支:"), strings.TrimSpace(gitIn(t, folder, "rev-parse", "HEAD")))
	}
	d.git(t, "worktree", "remove", "--force", folder)
}

// 預覽的每一行都經過同一個查看判斷。受保護的內容自己的範圍，或它沿著來源引用到的內容，這次對話不能查看時，
// 不論它在哪一段、哪一個位置，預覽只計入數量，不輸出檔名、識別、來源與正文。可以查看的對照組照常列出。
func TestPreviewHidesWhatTheConversationCannotSee(t *testing.T) {
	const name, id, free = "decisions/SYNTHETIC_RESTRICTED_NAME.md", "m-0c3e", "p-00000000000000dd"
	for _, limited := range []string{"直接範圍", "memory 引用", "兩層引用", "file 引用", "經庫內連結"} {
		for _, place := range []string{"工作檔", "索引", "其他分支", "剛取得的遠端", "stash"} {
			for _, allowed := range []bool{false, true} {
				t.Run(fmt.Sprint(limited, "/", place, "/可以查看 ", allowed), func(t *testing.T) {
					held, other, _, _ := releasedLibrary(t)
					project := isolatedProject
					if allowed {
						project = free // 沒有設限的專案
					}
					scoped := func(text string) string {
						return strings.Replace(text, `"scope":["global"]`, `"scope":["project:`+project+`"]`, 1)
					}
					put(t, held, map[string]string{ // 來源：屬於那個專案的條目，以及引用它的全域條目
						"topics/p.md":   scoped(plainEntry("m-0c20", "來源", "SYNTHETIC_SOURCE", []string{"user:2026-01-05"})),
						"topics/mid.md": plainEntry("m-0c21", "中間", "SYNTHETIC_MID", []string{"memory:m-0c20"}),
					})
					linkTo(t, held, "topics", "alias")
					// 與受保護的 B 正文相同，因此同樣受保護。
					text := plainEntry(id, "衍生", "SYNTHETIC_B", map[string][]string{
						"直接範圍": {"user:2026-01-05"}, "memory 引用": {"memory:m-0c20"}, "兩層引用": {"memory:m-0c21"}, "file 引用": {"file:topics/p.md"}, "經庫內連結": {"file:alias/p.md"},
					}[limited])
					if limited == "直接範圍" {
						text = scoped(text)
					}
					switch place {
					case "工作檔":
						put(t, held, map[string]string{name: text})
					case "剛取得的遠端":
						other.use(t)
						put(t, other, map[string]string{name: text})
						syncNow(t, exitOK)
						held.use(t)
						runMunin("memory-sync", "--project", "none")
					case "其他分支":
						aside(t, held, "分支:side", name, text)
					default:
						aside(t, held, place, name, text)
					}
					_, out := runMunin("memory-sync", "--project", "none", "--release")
					if allowed {
						wantContains(t, out, name, id)
						return
					}
					wantContains(t, out, "這次對話無權查看")
					wantMissing(t, out, "SYNTHETIC_RESTRICTED_NAME", id, "m-0c20", "m-0c21", "topics/p.md", "alias/p.md", "SYNTHETIC_B", "SYNTHETIC_SOURCE", project)
				})
			}
		}
	}
}

// 位置的種類在列舉時就記下，不從名稱猜：分支叫 index、search-index、x/index 或 stash，預覽都說它是分支。
func TestPreviewNamesPlacesByKind(t *testing.T) {
	held, _, _, first := releasedLibrary(t)
	second := strings.Replace(first, "SYNTHETIC_B", "SYNTHETIC_B SECOND", 1)
	for _, branch := range []string{"index", "search-index", "x/index", "stash"} {
		aside(t, held, "分支:"+branch, "decisions/b.md", second)
	}
	_, out := runMunin("memory-sync", "--project", "none", "--release")
	wantContains(t, out, "分支 index", "分支 search-index", "分支 x/index", "分支 stash")
	wantMissing(t, out, "Git 的索引", "stash（")
	aside(t, held, "索引", "decisions/b.md", strings.Replace(first, "SYNTHETIC_B", "SYNTHETIC_B THIRD", 1))
	aside(t, held, "stash", "decisions/b.md", strings.Replace(first, "SYNTHETIC_B", "SYNTHETIC_B FOURTH", 1))
	_, out = runMunin("memory-sync", "--project", "none", "--release")
	wantContains(t, out, "Git 的索引（index）", "stash（", "分支 index")
}

// 提交的結果以確認時記下的摘要逐筆核對本機最新的提交，不看此刻的工作檔，也不猜原因。
func TestReleaseReportsEachCommit(t *testing.T) {
	ready := plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c50"})
	t.Run("提交時工作檔被改掉", func(t *testing.T) {
		held, _, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
		put(t, held, map[string]string{"decisions/b.md": ready})
		syncNow(t, exitOK, "--project", "none")
		_, code := previewRelease(t)
		flag, file := filepath.Join(t.TempDir(), "done"), filepath.Join(held.library, "decisions", "b.md")
		hook := filepath.Join(held.library, ".git", "hooks", "reference-transaction")
		write(t, hook, "#!/bin/sh\n[ \"$1\" = prepared ] && grep -q refs/heads/ && [ ! -e '"+flag+"' ] || exit 0\ntouch '"+flag+"'\nprintf '%s' '"+strings.Replace(ready, "SYNTHETIC_B", "SYNTHETIC_B LATER", 1)+"' > '"+file+"'\n")
		if err := os.Chmod(hook, 0o700); err != nil {
			t.Fatal(err)
		}
		result, out := runMunin("memory-sync", "--project", "none", "--release", "--code", code)
		if _, err := os.Stat(flag); err != nil {
			t.Fatal("提交時沒有改到工作檔")
		}
		if strings.Contains(held.git(t, "show", "HEAD:decisions/b.md"), "SYNTHETIC_B") != !strings.Contains(out, "沒有提交") {
			t.Errorf("輸出與本機 Git 不符，結束碼 %d：\n%s", result, out)
		}
		wantMissing(t, out, "其他不能同步的內容")
		wantMissing(t, held.git(t, "log", "-p", "--all")+published(t, remote), "LATER")
		if result == exitNeedsConfirm {
			wantContains(t, out, "先前確認的內容已經提交到本機，尚未送出")
		}
	})
	t.Run("多個檔案只有一部分提交", func(t *testing.T) {
		hidden := strings.Replace(plainEntry("m-0c08", "隔離", "SYNTHETIC_HIDDEN", []string{"user:2026-01-05"}), `"scope":["global"]`, `"scope":["project:`+isolatedProject+`"]`, 1)
		held, _, remote := guardedLibrary(t, false, plainEntry("m-0c01", "乙", "SYNTHETIC_B", []string{"memory:m-0c00"}), "memory:m-0c01")
		put(t, held, map[string]string{ // 第二個檔案的條目與 B 正文相同，同樣受保護；它的檔案另有不能同步的內容
			"decisions/b.md":  ready,
			"decisions/b2.md": plainEntry("m-0c0b", "乙之二", "SYNTHETIC_B", []string{"memory:m-0c50"}) + "\n" + hidden,
		})
		syncNow(t, exitOK, "--project", "none")
		out, code := previewRelease(t)
		wantContains(t, out, "decisions/b.md", "decisions/b2.md")
		out = syncNow(t, exitOK, "--project", "none", "--release", "--code", code)
		wantContains(t, out, "確認的 2 段內容中，1 段已提交到本機，1 段沒有提交")
		wantMissing(t, out, "其他不能同步的內容", "確認的內容沒有提交到本機")
		wantContains(t, gitText(remote, "show", "main:decisions/b.md"), "SYNTHETIC_B")
		if got := gitText(remote, "show", "main:decisions/b2.md") + held.git(t, "log", "-p", "--all", "--", "decisions/b2.md"); got != "" {
			t.Errorf("沒有提交的檔案出現在 Git：\n%s", got)
		}
	})
}

// --release 路徑上說到條目的每一行都必須經過 shown：只有 describe 能建立預覽的一行，describe 一開始就以 shown 判斷，
// 預覽、拒絕與確認後的訊息只能由固定文字、數量、代碼與那些行組成。之後新增的段落沒有經過它時，這個測試會失敗。
func TestReleaseOutputGoesThroughOneCheck(t *testing.T) {
	// MUNIN_TEST_LIMITS_SOURCE 只供驗證這個測試本身：指向一份刻意改壞的原始碼時，它必須失敗。
	source := cmp.Or(os.Getenv("MUNIN_TEST_LIMITS_SOURCE"), filepath.Join("..", "..", "memory", "sync_limits.go"))
	file, err := parser.ParseFile(token.NewFileSet(), source, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// plain 表示運算式只由固定文字、數量、代碼與經過 describe 的行組成。
	var plain func(e ast.Expr) bool
	plain = func(e ast.Expr) bool {
		switch e := e.(type) {
		case *ast.BasicLit:
			return true
		case *ast.BinaryExpr:
			return plain(e.X) && plain(e.Y)
		case *ast.ParenExpr:
			return plain(e.X)
		case *ast.Ident:
			return slices.Contains([]string{"noGuards", "after", "unseen", "total"}, e.Name)
		case *ast.SelectorExpr:
			return slices.Contains([]string{"plan.code", "plan.text", "s.committed"}, types.ExprString(e))
		case *ast.CallExpr:
			switch called(e) {
			case "releaseText", "s.refusal":
				return true
			case "fmt.Sprintf":
				return !slices.ContainsFunc(e.Args, func(arg ast.Expr) bool { return !plain(arg) })
			}
		}
		return false
	}
	checked := map[string]int{}
	for _, decl := range file.Decls {
		function, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		name := function.Name.Name
		ast.Inspect(function, func(node ast.Node) bool {
			switch used := node.(type) {
			case *ast.CompositeLit:
				switch types.ExprString(used.Type) {
				case "releaseLine":
					if checked["releaseLine"]++; name != "describe" {
						t.Errorf("%s 直接建立了預覽的一行，沒有經過 describe", name)
					}
				case "NeedsConfirmation":
					checked["NeedsConfirmation"]++
					for _, arg := range used.Elts {
						if !plain(arg) {
							t.Errorf("%s 的訊息含有未經查看判斷的內容：%s", name, types.ExprString(arg))
						}
					}
				case "releasePlan":
					for _, field := range used.Elts {
						if pair, ok := field.(*ast.KeyValueExpr); ok && types.ExprString(pair.Key) == "text" && !plain(pair.Value) {
							t.Errorf("%s 的預覽含有未經查看判斷的內容：%s", name, types.ExprString(pair.Value))
						}
					}
				}
			case *ast.AssignStmt:
				for i, left := range used.Lhs {
					if types.ExprString(left) == "plan.text" {
						if checked["plan.text"]++; !plain(used.Rhs[i]) {
							t.Errorf("%s 的預覽含有未經查看判斷的內容：%s", name, types.ExprString(used.Rhs[i]))
						}
					}
				}
			case *ast.ReturnStmt:
				if name == "refusal" {
					checked["refusal"]++
					for _, result := range used.Results {
						if !plain(result) {
							t.Errorf("拒絕的訊息含有未經查看判斷的內容：%s", types.ExprString(result))
						}
					}
				}
			}
			return true
		})
		if name == "describe" {
			first, _ := function.Body.List[0].(*ast.IfStmt)
			if first == nil || types.ExprString(first.Cond) != "!p.shown(c)" {
				t.Error("describe 須先以 shown 判斷")
			}
			checked["describe"]++
		}
	}
	for _, part := range []string{"releaseLine", "NeedsConfirmation", "plan.text", "refusal", "describe"} {
		if checked[part] == 0 {
			t.Errorf("沒有找到 %s，這個測試已經失效", part)
		}
	}
}
