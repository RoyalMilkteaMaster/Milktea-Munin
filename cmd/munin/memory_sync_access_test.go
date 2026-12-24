package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

// sentEntry 是一筆只在自己檔案中的條目。blocked 表示範圍或任一來源屬於被隔離的對象。
type sentEntry struct {
	name, body, text string
	blocked          bool
}

func sentEntries(r *rand.Rand, prefix string, limits map[limited]string) (list []sentEntry) {
	for i := range 14 {
		body := fmt.Sprintf("SYNTHETIC-%s-%02d-END", prefix, i)
		scope, sources, blocked := []string{pick(r, "global", "domain:synthetic")}, []string{"user:2026-01-05"}, false
		for range 1 + r.Intn(2) {
			target := pick(r, limitable...)
			id := pick(r, target.id, target.id, target.near)
			blocked = blocked || id == target.id && limits[target] == "isolated" // 判準獨立於實作：直接看用了哪個對象
			if r.Intn(3) == 0 {
				scope = slices.Insert(scope, r.Intn(len(scope)+1), pick(r, scopeForms...)(target.kind, id))
			} else {
				sources = slices.Insert(sources, r.Intn(len(sources)+1), pick(r, sourceForms...)(target.kind, id))
			}
		}
		if i > 0 && r.Intn(3) == 0 { // 來源是另一筆條目，它被擋下時這筆也一樣，可以一路引用下去
			cited := r.Intn(i)
			sources = append(sources, pick(r, fmt.Sprintf("memory:m-%s%02d", prefix, cited), fmt.Sprintf("Memory：M-%s%02d#一", strings.ToUpper(prefix), cited), "file:"+list[cited].name, `file:.\\`+strings.ReplaceAll(list[cited].name, "/", `\`)))
			blocked = blocked || list[cited].blocked
		}
		list = append(list, sentEntry{fmt.Sprintf("%s/%s%02d.md", pick(r, "decisions", "topics"), prefix, i), body, sourcedEntry(fmt.Sprintf("m-%s%02d", prefix, i), body, scope, sources), blocked})
	}
	return list
}

func TestPropertyRestrictedOriginsNeverSync(t *testing.T) {
	eachSeed(t, 25, func(t *testing.T, r *rand.Rand) {
		limits := map[limited]string{}
		for _, i := range r.Perm(len(limitable))[:1+r.Intn(3)] {
			limits[limitable[i]] = pick(r, "isolated", "isolated", "read-only")
		}
		limit := func() {
			for target, level := range limits {
				memoryAccess(t, exitOK, "--limit", target.kind+":"+target.id+"="+level)
			}
		}
		// 情境本身不屬於任何對象，只看內容。
		self := []string{"--project", "none", "--ai", "claude", "--account", "claude/self", "--environment", "linux"}
		remote := bareRemote(t)
		onDay(t, "2026-01-05")
		free, held := newDevice(t, "agents-memory"), newDevice(t, "agents-memory")
		connectRemote(t, remote)
		limit()
		reads := newDevice(t, "agents-memory")
		connectRemote(t, remote)
		limit()

		// 送出：受限的設備不把內容放進 Git，也不推送。
		held.use(t)
		mine := sentEntries(r, "aa", limits)
		for _, e := range mine {
			put(t, held, map[string]string{e.name: e.text})
		}
		out := syncNow(t, exitOK, self...)
		history, local := published(t, remote), held.git(t, "log", "-p", "--all")
		for _, e := range mine {
			if strings.Contains(history, e.body) == e.blocked || strings.Contains(local, e.body) == e.blocked {
				t.Errorf("送出：應擋下 %v\n%s", e.blocked, e.text)
			}
			if e.blocked && strings.Contains(out, e.name) {
				t.Errorf("不應列出檔名 %s", e.name)
			}
		}

		// 接收：沒有設限的設備送出後，受限的設備以完整同步與讀取取得。
		free.use(t)
		connectRemote(t, remote)
		sent := sentEntries(r, "bb", limits)
		for _, e := range sent {
			put(t, free, map[string]string{e.name: e.text})
		}
		wantContains(t, syncNow(t, exitOK, self...), "遠端：已同步")
		for _, d := range []device{held, reads} {
			d.use(t)
			command := "memory-sync"
			if d == reads {
				command = "memory-read"
			}
			munin(t, exitOK, append([]string{command}, self...)...)
			for _, e := range sent {
				if _, exists := d.text(e.name); exists == e.blocked {
					t.Errorf("%s：應擋下 %v\n%s", command, e.blocked, e.text)
				}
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
