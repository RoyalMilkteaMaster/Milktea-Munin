package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
)

// eachSeed 以固定的種子執行，失敗時子測試的名稱就是重現方式。MUNIN_PROPERTY_SEEDS 可加大範圍。
// found 是以前大範圍執行時找到問題的種子，每次都執行。產生器改變後它們不再對應原來的步驟，因此另有確定性的測試。
func eachSeed(t *testing.T, count int, check func(t *testing.T, r *rand.Rand), found ...int) {
	t.Helper()
	if n, err := strconv.Atoi(os.Getenv("MUNIN_PROPERTY_SEEDS")); err == nil {
		count = n
	}
	for seed := range count {
		found = append(found, seed)
	}
	for _, seed := range found {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { check(t, rand.New(rand.NewSource(int64(seed)))) })
	}
}

func pick[T any](r *rand.Rand, list ...T) T { return list[r.Intn(len(list))] }

func runMunin(args ...string) (code int, out string) {
	var buffer bytes.Buffer
	code = run(args, &buffer, &buffer)
	return code, buffer.String()
}

// ---- 接收：寫入的內容就是通過判定的內容 ----

const propertyRequirements = "environment/common/requirements.yaml"

type genEntry struct{ file, kind, title, body string }

// genLibrary 是一台設備的合成內容，任何一組修改本身都合法。
type genLibrary struct {
	entries map[string]genEntry // private/ 下的條目為本機限定
	envs    []string            // 需求適用的環境，空的表示沒有這項需求
	values  map[string]string
	purpose string
	prefs   map[string]string
	daily   []string
}

func (l genLibrary) clone() genLibrary {
	l.entries, l.values, l.prefs = maps.Clone(l.entries), maps.Clone(l.values), maps.Clone(l.prefs)
	l.envs, l.daily = slices.Clone(l.envs), slices.Clone(l.daily)
	return l
}

func (l genLibrary) files(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{"RULES.md": "# 共同規則\n"}
	for _, id := range slices.Sorted(maps.Keys(l.entries)) {
		e := l.entries[id]
		files[e.file] += "\n" + entryText(id, e.kind, e.title, e.body, active)
	}
	if l.daily != nil {
		files["daily/2026-01-05.md"] = entryText("m-da11", "daily", "2026-01-05", strings.Join(l.daily, "\n"), active)
	}
	settings, err := json.Marshal(map[string]any{"preferences": l.prefs})
	if err != nil {
		t.Fatal(err)
	}
	files["settings.json"] = string(settings) + "\n"
	list := "version: 1\nitems:\n  - id: user:other\n    name: other\n    kind: cli\n    purpose: 其他\n    source: other\n    category: required\n    environments: [linux]\n"
	if len(l.envs) > 0 {
		values, err := json.Marshal(l.values)
		if err != nil {
			t.Fatal(err)
		}
		list += "  - id: user:demo\n    name: demo\n    kind: cli\n    purpose: " + l.purpose + "\n    source: demo\n    category: required\n    environments: [" + strings.Join(l.envs, ", ") + "]\n"
		if len(l.values) > 0 {
			list += "    values: " + string(values) + "\n"
		}
	}
	files[propertyRequirements] = list
	return files
}

// change 隨機改動一處，text 是這次修改特有的文字。
func (l *genLibrary) change(r *rand.Rand, who, text string) {
	ids := slices.Sorted(maps.Keys(l.entries))
	id := pick(r, ids...)
	e := l.entries[id]
	shared := []string{"RULES.md", "topics/a.md", "topics/b.md"}
	switch r.Intn(12) {
	case 0, 1:
		e.body = text
		l.entries[id] = e
	case 2:
		if len(ids) > 2 {
			delete(l.entries, id)
		}
	case 3, 4: // 在檔案之間搬移，也會移出 private/
		e.file = pick(r, shared...)
		l.entries[id] = e
	case 5:
		if who == "b" {
			e.file = "private/" + strings.TrimPrefix(e.file, "private/")
			l.entries[id] = e
		}
	case 6:
		l.entries["m-"+text] = genEntry{pick(r, shared...), "rule", pick(r, "同題", "標題 "+text), text}
	case 7, 8:
		l.envs = pick(r, []string{"linux"}, []string{"windows"}, []string{"linux", "windows"}, nil)
		maps.DeleteFunc(l.values, func(env, _ string) bool { return !slices.Contains(l.envs, env) })
	case 9:
		if len(l.envs) > 0 {
			l.values[pick(r, l.envs...)] = text
		}
	case 10:
		l.prefs[pick(r, "notify_mode", "conflict_handling")] = ""
		l.prefs["notify_mode"] = pick(r, "important", "quiet", "instant")
		l.prefs["conflict_handling"] = pick(r, "evidence", "ask", "newest")
		l.purpose = text
	case 11:
		if l.daily = append(l.daily, "- "+text); r.Intn(4) == 0 {
			l.daily = nil
		}
	}
}

func (d device) place(t *testing.T, before, after map[string]string) {
	t.Helper()
	for name := range before {
		if _, kept := after[name]; !kept {
			remove(t, d, name)
		}
	}
	put(t, d, after)
}

func (d device) work(t *testing.T) map[string]string {
	t.Helper()
	files := snapshot(t, d.library)
	maps.DeleteFunc(files, func(name, _ string) bool { return strings.HasPrefix(name, ".git/") || strings.HasSuffix(name, "/") })
	return files
}

var refusedLine = regexp.MustCompile(`未套用其他設備的變更：([^，\n]+)，(.+)。這台電腦的檔案沒有改變`)

// 兩台設備各自做一組合法的修改。接收後寫入的每個檔案都能送出，沒有寫入的保留原樣並說明原因，讀取與完整同步的結果一致。
func TestPropertyReceivedFilesPassTheSameVerdict(t *testing.T) {
	eachSeed(t, 14, func(t *testing.T, r *rand.Rand) {
		base := genLibrary{entries: map[string]genEntry{
			"m-0001": {"RULES.md", "rule", "甲題", "原文一"}, "m-0002": {"RULES.md", "rule", "乙題", "原文二"},
			"m-0003": {"topics/a.md", "decision", "丙題", "原文三"}, "m-0004": {"topics/b.md", "decision", "丁題", "原文四"},
		}, envs: []string{"linux", "windows"}, values: map[string]string{}, purpose: "合成", prefs: map[string]string{"notify_mode": "important"}, daily: []string{"- 起點"}}
		mine, other := base.clone(), base.clone()
		for i := range 1 + r.Intn(4) {
			other.change(r, "a", fmt.Sprintf("aa%02d", i))
		}
		for i := range 1 + r.Intn(4) {
			mine.change(r, "b", fmt.Sprintf("bb%02d", i))
		}
		if r.Intn(3) == 0 { // 各自合法、合併後無效
			mine.envs, mine.values = []string{"linux", "windows"}, map[string]string{"windows": "bbval"}
			other.envs, other.values = []string{"linux"}, map[string]string{}
		}
		if e := other.entries["m-0003"]; r.Intn(3) == 0 && e.file != "" { // 甲搬移或修改的條目，乙已改為本機限定
			e.file, e.body = pick(r, "topics/a.md", "topics/b.md"), pick(r, "原文三", "aamoved")
			other.entries["m-0003"] = e
			mine.entries["m-0003"] = genEntry{"private/topics/a.md", "decision", "丙題", "原文三"}
		}

		remote := bareRemote(t)
		onDay(t, "2026-01-05")
		a := newDevice(t, "agents-memory")
		put(t, a, base.files(t))
		connectRemote(t, remote)
		reads, syncs := newDevice(t, "agents-memory"), newDevice(t, "agents-memory")
		for _, d := range []device{reads, syncs} {
			d.use(t)
			connectRemote(t, remote)
		}
		a.use(t)
		a.place(t, base.files(t), other.files(t))
		wantContains(t, syncNow(t, exitOK), "遠端：已同步")
		received := a.work(t)

		for _, d := range []device{reads, syncs} {
			d.place(t, base.files(t), mine.files(t))
		}
		before := reads.work(t)
		reads.use(t)
		munin(t, exitOK, "memory-read")
		after := reads.work(t)
		syncs.use(t)
		out := syncNow(t, exitOK)
		if got := syncs.work(t); !maps.Equal(got, after) {
			for name := range joinNames(got, after) {
				if got[name] != after[name] {
					t.Errorf("讀取與完整同步的結果不同 %s：\n讀取 %q\n同步 %q", name, after[name], got[name])
				}
			}
		}
		refused := map[string]bool{}
		for _, m := range refusedLine.FindAllStringSubmatch(out, -1) {
			refused[m[1]] = true
			if strings.TrimSpace(m[2]) == "" {
				t.Errorf("沒有說明原因：%s", m[0])
			}
			if after[m[1]] != before[m[1]] {
				t.Errorf("沒有通過判定仍改變了 %s：\n前 %q\n後 %q", m[1], before[m[1]], after[m[1]])
			}
			if got := gitText(remote, "show", "main:"+m[1]); got != received[m[1]] {
				t.Errorf("還沒套用就改掉了其他設備的 %s：\n%q\n%q", m[1], received[m[1]], got)
			}
		}
		wantOnce(t, remote)
		wantKept(t, remote, received, after)
		wantUnsent(t, remote, out, received, after, base.files(t), before)
		for name := range joinNames(before, after) {
			if before[name] != after[name] && strings.Contains(out, "未納入同步："+name) {
				t.Errorf("寫入了不能送出的內容 %s：\n%s\n%s", name, after[name], out)
			}
		}
		var list struct {
			Items []struct {
				Environments []string
				Values       map[string]string
			}
		}
		if err := yaml.Unmarshal([]byte(after[propertyRequirements]), &list); err != nil {
			t.Error(err)
		}
		for _, item := range list.Items {
			for env := range item.Values {
				if !slices.Contains(item.Environments, env) {
					t.Errorf("寫入了無效的需求：\n%s", after[propertyRequirements])
				}
			}
		}

		// 雙方新寫的內容都還在：合併後的檔案、尚未套用的版本，或這台的本機限定內容。
		all := gitText(remote, "log", "-p", "-1", "--format=", "main") + strings.Join(slices.Collect(maps.Values(after)), "\n")
		for name := range refused {
			all += received[name]
		}
		for _, l := range []genLibrary{mine, other} {
			for id, e := range l.entries {
				if e.body != base.entries[id].body && !strings.Contains(all, e.body) {
					t.Errorf("遺失 %s 的內容 %q\n%s", id, e.body, out)
				}
			}
		}
		// 再次同步不會改變結果，也不會把等待中的舊版本送出。
		head := gitText(remote, "rev-parse", "main")
		reads.use(t)
		again := syncNow(t, exitOK)
		wantOnce(t, remote)
		wantKept(t, remote, received, after)
		wantUnsent(t, remote, again, received, after, base.files(t), before)
		if got := reads.work(t); !maps.Equal(got, after) {
			t.Errorf("再次同步改變了工作檔：\n前 %v\n後 %v", after, got)
		}
		if tree := gitText(remote, "rev-parse", "main^{tree}"); tree != gitText(remote, "rev-parse", strings.TrimSpace(head)+"^{tree}") {
			t.Errorf("再次同步改變了遠端：\n%s", gitText(remote, "diff", strings.TrimSpace(head), "main"))
		}
	})
}

var entryMark = regexp.MustCompile(`(?m)^<!-- munin .*?"id":"(m-[^"]+)"`)

// wantOnce 確認遠端目前的內容中，同一個識別只出現一次。
func wantOnce(t *testing.T, remote string) {
	t.Helper()
	found := map[string]string{}
	for _, name := range strings.Fields(gitText(remote, "ls-tree", "-r", "--name-only", "main")) {
		for _, m := range entryMark.FindAllStringSubmatch(gitText(remote, "show", "main:"+name), -1) {
			if other, twice := found[m[1]]; twice {
				t.Errorf("遠端的 %s 同時在 %s 與 %s", m[1], other, name)
			}
			found[m[1]] = name
		}
	}
}

// wantKept 確認其他設備已送出、這台也仍保留在共用位置的條目，沒有從遠端消失。
func wantKept(t *testing.T, remote string, theirs, ours map[string]string) {
	t.Helper()
	ids := func(files map[string]string) map[string]bool {
		found := map[string]bool{}
		for name, text := range files {
			if !strings.HasPrefix(name, "private/") {
				for _, m := range entryMark.FindAllStringSubmatch(text, -1) {
					found[m[1]] = true
				}
			}
		}
		return found
	}
	now := map[string]string{}
	for _, name := range strings.Fields(gitText(remote, "ls-tree", "-r", "--name-only", "main")) {
		now[name] = gitText(remote, "show", "main:"+name)
	}
	mine, sent := ids(ours), ids(now)
	for id := range ids(theirs) {
		if mine[id] && !sent[id] {
			t.Errorf("雙方都還有 %s，遠端卻沒有", id)
		}
	}
}

// wantUnsent 核對回報與實際送出的內容：回報未套用或未納入的檔案，在遠端都是其他設備的版本。
// 合併結果也不在任何一個送出的提交中，每個提交裡都只能是 known 中的版本，也就是雙方在同步以前各自的內容。
func wantUnsent(t *testing.T, remote, out string, theirs, ours map[string]string, known ...map[string]string) {
	t.Helper()
	commits := strings.Fields(gitText(remote, "rev-list", "main"))
	for name := range joinNames(append(known, theirs, ours)...) {
		if !strings.Contains(out, "未套用其他設備的變更："+name+"，") && !strings.Contains(out, "未納入同步："+name+"，") {
			continue
		}
		if at := gitText(remote, "show", "main:"+name); at != theirs[name] {
			t.Errorf("回報沒有送出 %s，遠端卻已改變：\n%s\n%s", name, at, out)
		}
		for _, commit := range commits {
			text := gitText(remote, "show", commit+":"+name)
			if !slices.ContainsFunc(append(known, theirs), func(side map[string]string) bool { return side[name] == text }) {
				t.Errorf("回報沒有送出 %s，提交 %s 卻含合併的結果：\n%s\n%s", name, commit[:8], text, out)
			}
		}
	}
}

// 種子 2876：乙把丙移到 private/、甲題移出 RULES.md、丁移入 RULES.md；甲把丙移到 topics/b.md 並修改丁。
// topics/b.md 因為含本機限定的丙而不能套用，丁的搬移也必須一起等待，處理後才一次送出。
func TestMovedEntriesWaitTogether(t *testing.T) {
	first, second := entryText("m-0001", "rule", "甲題", "原文一", active), entryText("m-0002", "rule", "乙題", "原文二", active)
	third, fourth := entryText("m-0003", "decision", "丙題", "原文三", active), entryText("m-0004", "decision", "丁題", "原文四", active)
	base := map[string]string{"RULES.md": "# 共同規則\n\n" + first + "\n" + second, "topics/a.md": third, "topics/b.md": fourth}
	other := map[string]string{"RULES.md": base["RULES.md"], "topics/b.md": third + "\n" + strings.Replace(fourth, "原文四", "aa01", 1)}
	mine := map[string]string{"RULES.md": "# 共同規則\n\n" + second + "\n" + fourth, "topics/a.md": first, "private/topics/a.md": third}
	for _, start := range []string{"memory-sync", "memory-read"} {
		t.Run(start, func(t *testing.T) {
			a, b, remote := twoDevices(t, func(a device) { put(t, a, base) })
			a.use(t)
			a.place(t, base, other)
			wantContains(t, syncNow(t, exitOK), "遠端：已同步")
			theirs := a.work(t)
			b.use(t)
			b.place(t, base, mine)
			before := b.work(t)
			munin(t, exitOK, start)
			for range 3 {
				out := syncNow(t, exitOK)
				wantContains(t, out, "RULES.md", "topics/a.md", "未套用其他設備的變更：topics/b.md")
				wantOnce(t, remote)
				wantUnsent(t, remote, out, theirs, b.work(t), base, before)
				for name := range mine {
					if got := b.work(t)[name]; got != before[name] {
						t.Errorf("這台的 %s 改變了：\n%s", name, got)
					}
				}
				for _, name := range []string{"RULES.md", "topics/b.md"} {
					if got := gitText(remote, "show", "main:"+name); got != theirs[name] {
						t.Errorf("遠端的 %s 改變了：\n%s", name, got)
					}
				}
			}
			remove(t, b, "private/topics/a.md") // 丙改為可以同步，全部一起送出
			for range 2 {
				syncNow(t, exitOK)
			}
			wantOnce(t, remote)
			wantContains(t, gitText(remote, "show", "main:RULES.md"), "m-0004", "aa01")
			wantContains(t, gitText(remote, "show", "main:topics/a.md"), "m-0001")
			wantMissing(t, gitText(remote, "show", "main:topics/b.md"), "m-0004")
		})
	}
}

// 雙方各自新增同一主題的條目，其中一方的檔案不能套用時，合併成待確認的結果也不得送出。
func TestSameTopicWaitsTogether(t *testing.T) {
	third := entryText("m-0003", "decision", "丙題", "原文三", active)
	base := map[string]string{"RULES.md": "# 共同規則\n", "topics/a.md": third, "topics/b.md": "# 乙\n"}
	a, b, remote := twoDevices(t, func(a device) { put(t, a, base) })
	a.use(t)
	a.place(t, base, map[string]string{"RULES.md": base["RULES.md"], "topics/b.md": "# 乙\n\n" + third + "\n" + entryText("m-0011", "rule", "同題", "甲的說法", active)})
	syncNow(t, exitOK)
	theirs := a.work(t)
	b.use(t)
	b.place(t, base, map[string]string{"RULES.md": "# 共同規則\n\n" + entryText("m-0012", "rule", "同題", "乙的說法", active), "topics/b.md": base["topics/b.md"], "private/topics/a.md": third})
	before := b.work(t)
	for range 3 {
		out := syncNow(t, exitOK)
		wantContains(t, out, "未納入同步：RULES.md", "未套用其他設備的變更：topics/b.md")
		wantUnsent(t, remote, out, theirs, b.work(t), base, before)
		wantTrimmed(t, b.read(t, "RULES.md"), before["RULES.md"])
	}
}

// 條目搬移的來源或目的檔案不能納入時，不論在提交、合併或整理歷史時，遠端都不會有兩筆，也不會整筆消失。
func TestMovedEntriesStaySingle(t *testing.T) {
	const secret = "\n密碼 password=Synthetic-Pa55word-123\n"
	moved, stay := entryText("m-0001", "decision", "甲題", "原文一", active), entryText("m-0002", "decision", "乙題", "原文二", active)
	base := map[string]string{"topics/a.md": moved + "\n" + stay, "topics/b.md": "# 乙\n"}
	for blocked, mine := range map[string]map[string]string{
		"來源": {"topics/a.md": stay + secret, "topics/b.md": "# 乙\n\n" + moved},
		"目的": {"topics/a.md": stay, "topics/b.md": "# 乙\n\n" + moved + secret},
	} {
		for name, start := range map[string]func(t *testing.T, a, b device){
			"提交": func(t *testing.T, a, b device) { b.place(t, base, mine) },
			"合併": func(t *testing.T, a, b device) {
				a.use(t)
				put(t, a, map[string]string{"topics/c.md": "# 丙\n"})
				syncNow(t, exitOK)
				b.use(t)
				b.place(t, base, mine)
			},
			"整理歷史": func(t *testing.T, a, b device) {
				b.place(t, base, mine)
				b.git(t, "add", "topics")
				b.git(t, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "synthetic")
			},
		} {
			t.Run(blocked+"/"+name, func(t *testing.T) {
				a, b, remote := twoDevices(t, func(a device) { put(t, a, base) })
				b.use(t)
				start(t, a, b)
				args := []string{}
				if name == "整理歷史" {
					args = []string{"--clean-history", "--confirm"}
				}
				for range 2 {
					_, out := runMunin(append([]string{"memory-sync"}, args...)...)
					wantOnce(t, remote)
					wantContains(t, gitText(remote, "show", "main:topics/a.md"), "m-0001")
					wantContains(t, out, "topics/a.md", "topics/b.md", "有條目與未納入的檔案相同")
					args = nil
				}
				put(t, b, map[string]string{"topics/a.md": stay, "topics/b.md": "# 乙\n\n" + moved})
				syncNow(t, exitOK)
				wantOnce(t, remote)
				wantContains(t, gitText(remote, "show", "main:topics/b.md"), "m-0001")
				wantMissing(t, gitText(remote, "show", "main:topics/a.md"), "m-0001")
			})
		}
	}
}

// 種子 300207：甲只把丙移到 topics/b.md；乙把丙移到 private/，並把甲題由 RULES.md 移到原本放丙的 topics/a.md。
// topics/a.md 要等待，甲題移出 RULES.md 的修改也必須等待，否則遠端會少一筆。
func TestMovedEntriesAreNotLost(t *testing.T) {
	first, second := entryText("m-0001", "rule", "甲題", "原文一", active), entryText("m-0002", "rule", "乙題", "原文二", active)
	third, fourth := entryText("m-0003", "decision", "丙題", "原文三", active), entryText("m-0004", "decision", "丁題", "原文四", active)
	base := map[string]string{"RULES.md": "# 共同規則\n\n" + first + "\n" + second, "topics/a.md": third, "topics/b.md": fourth}
	a, b, remote := twoDevices(t, func(a device) { put(t, a, base) })
	a.use(t)
	a.place(t, base, map[string]string{"RULES.md": base["RULES.md"], "topics/b.md": third + "\n" + fourth})
	syncNow(t, exitOK)
	theirs := a.work(t)
	b.use(t)
	b.place(t, base, map[string]string{"RULES.md": "# 共同規則\n\n" + second, "topics/a.md": first, "topics/b.md": fourth, "private/topics/a.md": third})
	before := b.work(t)
	for range 3 {
		out := syncNow(t, exitOK)
		wantContains(t, gitText(remote, "show", "main:RULES.md"), "m-0001")
		wantContains(t, out, "RULES.md", "topics/a.md", "topics/b.md")
		wantOnce(t, remote)
		wantUnsent(t, remote, out, theirs, b.work(t), base, before)
	}
	remove(t, b, "private/topics/a.md")
	for range 2 {
		syncNow(t, exitOK)
	}
	wantOnce(t, remote)
	wantContains(t, gitText(remote, "show", "main:topics/a.md"), "m-0001")
	wantMissing(t, gitText(remote, "show", "main:RULES.md"), "m-0001")
}

func joinNames(sides ...map[string]string) map[string]bool {
	all := map[string]bool{}
	for _, side := range sides {
		for name := range side {
			all[name] = true
		}
	}
	return all
}

// gitText 讀取儲存庫，沒有這個版本或檔案時為空字串。
func gitText(dir string, args ...string) string {
	out, _ := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	return string(out)
}

// ---- 可攜設定：進入 Git 的欄位都由擁有者接受 ----

type pair struct{ key, value string }

// jsonText 依序寫出欄位，可以產生重複的鍵，並隨機把鍵寫成跳脫字元。
func jsonText(r *rand.Rand, pairs []pair) string {
	var fields []string
	for _, p := range pairs {
		key, _ := json.Marshal(p.key)
		if text := string(key); len(p.key) > 0 && p.key[0] < 0x80 && r.Intn(4) == 0 {
			key = fmt.Appendf(nil, `"\u%04x%s`, p.key[0], text[2:])
		}
		fields = append(fields, string(key)+":"+p.value)
	}
	return "{" + strings.Join(fields, ",") + "}"
}

func TestPropertyPublishedSettingsHoldOnlyAcceptedFields(t *testing.T) {
	const project = "project_preferences." + isolatedProject
	d, remote := newDevice(t, "agents-memory"), bareRemote(t)
	connectRemote(t, remote)
	eachSeed(t, 120, func(t *testing.T, r *rand.Rand) {
		mode := func() string { return pick(r, `"important"`, `"quiet"`, `"instant"`) }
		bad := func() string {
			return pick(r, `"SYNTHETIC_DEVICE"`, `{"device_id":"SYNTHETIC_DEVICE","last_run":123}`, `["SYNTHETIC"]`, `{"SYNTHETIC":null}`, `{"sync_conflicts":{"device_id":"SYNTHETIC"}}`)
		}
		good := func() pair {
			return pick(r, pair{"preferences.notify_mode", mode()}, pair{"preferences.notify_mode (2)", mode()}, pair{"preferences.write_density", `"full"`},
				pair{project + ".notify_mode", mode()}, pair{"preferences.notify_mode", `"（已刪除）"`}, pair{"preferences", `{"notify_mode":` + mode() + `}`})
		}
		wrong := func() pair {
			self := "sync_conflicts"
			for range r.Intn(3) {
				self += "." + pick(r, "sync_conflicts", "preferences", "device_id", "state")
			}
			return pair{pick(r, self, self, self, self+" (2)", "device_id", "state.host", "preferences", "preferences.last_run", "preferences.notify_mode", "preferences.notify_mode (3)", project, project+".device_id", "project_preferences",
				"Preferences.notify_mode", "PREFERENCES", "preferenceſ.notify_mode", "Sync_Conflicts", "Sync_Conflicts.device_id", "", ".", "preferences.", "preferences..notify_mode"), bad()}
		}
		conflicts, valid := []pair{}, true
		used := map[string]bool{}
		for range r.Intn(4) {
			if p := good(); !used[p.key] {
				used[p.key] = true
				conflicts = append(conflicts, p)
			}
		}
		top := []pair{{"preferences", `{"notify_mode":` + mode() + `}`}}
		switch r.Intn(5) {
		case 0, 1, 2:
			conflicts = append(conflicts, wrong())
			r.Shuffle(len(conflicts), func(i, j int) { conflicts[i], conflicts[j] = conflicts[j], conflicts[i] })
			valid = false
		case 3:
			top = append(top, pick(r, pair{"device_id", bad()}, pair{"Preferences", `{"notify_mode":"SYNTHETIC"}`}, pair{"preferenceſ", `{"notify_mode":"SYNTHETIC"}`}, pair{"preferences", `{"notify_mode":"SYNTHETIC"}`},
				pair{"SYNC_CONFLICTS", bad()}, pair{"Sync_conflicts", `{"preferences.notify_mode":"SYNTHETIC"}`}, pair{"sync_conflicts", `"SYNTHETIC"`}, pair{"project_preferences", bad()}))
			valid = false
		}
		top = append(top, pair{"sync_conflicts", jsonText(r, conflicts)})
		r.Shuffle(len(top), func(i, j int) { top[i], top[j] = top[j], top[i] })
		text := jsonText(r, top)

		put(t, d, map[string]string{"settings.json": text})
		_, out := runMunin("memory-sync")
		for where, got := range map[string]string{"本機 HEAD": gitText(d.library, "show", "HEAD:settings.json"), "遠端": gitText(remote, "show", "main:settings.json")} {
			if strings.Contains(got, "SYNTHETIC") {
				t.Errorf("%s 含未經接受的欄位：%s", where, got)
			}
			if valid && got != text {
				t.Errorf("%s 沒有保留合法的設定：\n%s\n%s\n%s", where, text, got, out)
			}
		}
		if !valid && !strings.Contains(out, "未納入同步：settings.json") {
			t.Errorf("沒有說明未納入：%s\n%s", text, out)
		}
	})
	put(t, d, map[string]string{"settings.json": `{"preferences":{"notify_mode":"quiet"},"sync_conflicts":{"preferences.notify_mode":"instant"}}`})
	wantContains(t, syncNow(t, exitOK), "待確認：1 項")
	put(t, d, map[string]string{"settings.json": `{"preferences":{"notify_mode":"instant"}}`})
	wantMissing(t, syncNow(t, exitOK), "待確認")
}

// ---- 任意順序的操作：提醒與時間 ----

// syncWalk 讓兩台設備以隨機順序操作同一組內容。每項內容各有識別，每次修改換一個版本，遠端歷史中的版本因此都認得。
type syncWalk struct {
	r              *rand.Rand
	a, b           device
	remote         string
	version        int
	code           int
	out, last      string
	offlineAllowed bool
	moves          bool          // 加入純本機模式與連續的移入、移回
	dense          bool          // 只有移入、移回與會核對或通知的命令
	queue          []func() bool // 需要連續發生才有意義的步驟
}

var walkFiles = map[string]string{"item1": "RULES.md", "item2": "daily/2026-01-05.md", "item3": "topics/note.md", "item4": "decisions/one.md"}

func newSyncWalk(t *testing.T, r *rand.Rand) *syncWalk {
	w := &syncWalk{r: r}
	w.a, w.b, w.remote = twoDevices(t, func(a device) {
		put(t, a, map[string]string{
			"RULES.md":            "# 共同規則\n\n" + entryText("m-0001", "rule", "甲", "item1-v0.", active),
			"daily/2026-01-05.md": entryText("m-0002", "daily", "2026-01-05", "- item2-v0.", active),
			"topics/note.md":      "# 筆記\nitem3-v0.\n",
			"decisions/one.md":    entryText("m-0004", "decision", "丁", "item4-v0.", active),
			"topics/keep.md":      "# 不變\n",
			"topics/keep2.md":     "# 也不變\n",
		})
	})
	return w
}

func (d device) text(name string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(d.library, filepath.FromSlash(name)))
	return string(data), err == nil
}

// take 移除一項內容。RULES.md 只清空，新記憶庫本來就有這個檔案。
func (d device) take(t *testing.T, name string) {
	t.Helper()
	if name == "RULES.md" {
		put(t, d, map[string]string{name: "# 共同規則\n"})
	} else if err := os.Remove(filepath.Join(d.library, filepath.FromSlash(name))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}

func (w *syncWalk) edit(t *testing.T, d device, item, name string) {
	t.Helper()
	if text, ok := d.text(name); ok {
		w.version++
		put(t, d, map[string]string{name: regexp.MustCompile(item+`-v\d+\.`).ReplaceAllString(text, fmt.Sprintf("%s-v%d.", item, w.version))})
	}
}

func (w *syncWalk) private(item string) bool {
	text, _ := w.b.text("private/" + walkFiles[item])
	return strings.Contains(text, item+"-v")
}

func (w *syncWalk) hide(t *testing.T, item string) bool {
	t.Helper()
	name := walkFiles[item]
	w.last = "乙移入 private/ " + item
	if text, ok := w.b.text(name); ok && strings.Contains(text, item+"-v") && !w.private(item) {
		put(t, w.b, map[string]string{"private/" + name: text})
		w.b.take(t, name)
	}
	return false
}

func (w *syncWalk) unhide(t *testing.T, item string) bool {
	t.Helper()
	name := walkFiles[item]
	w.last = "乙移回 " + item
	if text, ok := w.b.text("private/" + name); ok {
		put(t, w.b, map[string]string{name: text})
		remove(t, w.b, "private/"+name)
	}
	return false
}

// step 執行一個動作。command 表示乙執行了會處理同步的命令。
func (w *syncWalk) step(t *testing.T) (command bool) {
	t.Helper()
	items := slices.Sorted(maps.Keys(walkFiles))
	item := pick(w.r, items...)
	name := walkFiles[item]
	w.out, w.code = "", 0
	b := func(args ...string) bool {
		w.last = "乙 " + strings.Join(args, " ")
		w.b.use(t)
		w.code, w.out = runMunin(args...)
		return true
	}
	if len(w.queue) > 0 {
		next := w.queue[0]
		w.queue = w.queue[1:]
		return next()
	}
	if w.dense {
		item = pick(w.r, "item3", "item4") // 一個手寫檔案、一筆條目
		switch w.r.Intn(9) {
		case 0, 1, 2, 3:
			if w.private(item) {
				return w.unhide(t, item)
			}
			return w.hide(t, item)
		case 4, 5:
			return b("notices") && false
		case 6:
			return b("memory-read", "--project", "none")
		case 7:
			return b(pick(w.r, []string{"memory-sync"}, []string{"memory-sync", "--event", "end"})...)
		}
		return b("settings", "--layer", "local", "--set", "sync_storage="+pick(w.r, "local", "git"), "--confirm") && false
	}
	if w.moves && w.r.Intn(5) == 0 { // 說明過一項之後，同一項移回再移入，或換成另一項
		other := pick(w.r, items...)
		storage := func(value string) func() bool {
			return func() bool {
				return b("settings", "--layer", "local", "--set", "sync_storage="+value, "--confirm") && false
			}
		}
		notices := func() bool { return b("notices") && false }
		handle := func() bool {
			return b(pick(w.r, []string{"memory-sync"}, []string{"memory-sync"}, []string{"memory-read", "--project", "none"}, []string{"memory-sync", "--event", "end"})...)
		}
		hide, unhide := func() bool { return w.hide(t, item) }, func() bool { return w.unhide(t, item) }
		switch w.r.Intn(3) {
		case 0: // 只告知、沒有同步，就換成另一項
			w.queue = []func() bool{hide, notices, unhide}
		case 1:
			w.queue = []func() bool{hide, notices, handle, unhide, handle}
			other = item
		case 2:
			w.queue = []func() bool{hide, notices, handle}
		}
		w.queue = append(w.queue, func() bool { return w.hide(t, other) }, notices, handle)
		return storage(pick(w.r, "local", "git"))()
	}
	switch n := w.r.Intn(24); n {
	case 0, 1:
		w.last = "甲修改 " + item
		w.edit(t, w.a, item, name)
	case 2, 3:
		w.last = "甲刪除 " + item
		w.a.take(t, name)
		w.version++ // 兩台在同一秒做相同的修改會得到同一個提交
		put(t, w.a, map[string]string{"topics/keep.md": fmt.Sprintf("# 不變 %d\n", w.version)})
	case 4, 5, 6:
		w.last = "甲 memory-sync"
		w.a.use(t)
		w.code, w.out = runMunin("memory-sync")
	case 7:
		w.last = "乙修改 " + item
		w.edit(t, w.b, item, name)
	case 8, 9, 10:
		w.hide(t, item)
	case 11:
		w.last = "乙修改本機限定的 " + item
		w.edit(t, w.b, item, "private/"+name)
	case 12:
		w.unhide(t, item)
	case 13, 14:
		return b("settings", "--layer", "local", "--set", "sync_content="+pick(w.r, "memory-only", "standard"), "--confirm") && false
	case 15, 16, 17:
		return b("memory-read", "--project", "none")
	case 18:
		return b("notices") && false
	case 19:
		return b("memory-sync", "--event", "end")
	case 20, 21:
		return b("memory-sync")
	case 22:
		return b("memory-sync", "--clean-history", "--confirm")
	case 23:
		if !w.offlineAllowed {
			break
		}
		toggle := func() bool {
			w.last = "遠端離線或恢復"
			from, to := w.remote, w.remote+"-offline"
			if _, err := os.Stat(from); err != nil {
				from, to = to, from
			}
			if err := os.Rename(from, to); err != nil {
				t.Fatal(err)
			}
			return false
		}
		if _, err := os.Stat(w.remote); err != nil || w.r.Intn(3) == 0 {
			return toggle()
		}
		// 離線時提交的新內容，送出前又改為本機限定。
		w.version++
		fresh := fmt.Sprintf("topics/new-%d.md", w.version)
		text := "# 新的\n" + strings.TrimSuffix(path.Base(fresh), ".md") + "\n"
		w.queue = []func() bool{
			func() bool { w.last = "乙新增 " + fresh; put(t, w.b, map[string]string{fresh: text}); return false },
			func() bool { return b("memory-sync") },
			toggle,
			func() bool {
				w.last = "乙移入 private/ " + fresh
				put(t, w.b, map[string]string{"private/" + fresh: text})
				remove(t, w.b, fresh)
				return false
			},
			func() bool {
				return b(pick(w.r, []string{"memory-sync"}, []string{"memory-read", "--project", "none"})...)
			},
			func() bool { return b("memory-sync", "--clean-history", "--confirm") },
		}
		return toggle()
	}
	return false
}

// 只要遠端歷史或待套用的版本仍有現在是本機限定的內容，就有提醒，直到使用者在自己要求的同步中看到。
// 只核對使用者看得到的通知與磁碟上的狀態，不使用程式內部的判斷。
func TestPropertyRemainingCopiesAreAlwaysDisclosed(t *testing.T) {
	eachSeed(t, 10, func(t *testing.T, r *rand.Rand) {
		w := newSyncWalk(t, r)
		w.moves = true
		w.checkCopies(t, 26)
	}, 57200, 229023, 297574)
}

// 上面的步驟種類多，很少連續碰到同一項的移入與移回，因此另以少數步驟密集組合。
func TestPropertyFrequentMovesAreAlwaysDisclosed(t *testing.T) {
	eachSeed(t, 10, func(t *testing.T, r *rand.Rand) {
		w := newSyncWalk(t, r)
		w.dense = true
		w.checkCopies(t, 30)
	})
}

func (w *syncWalk) checkCopies(t *testing.T, count int) {
	t.Helper()
	const reminder = "仍可能保有副本"
	handled, announced := map[string]bool{}, map[string]bool{} // 使用者要求的同步已說明、notices 已告知
	recorded := map[string]bool{}                              // 最近一次讀取或同步時仍待說明。移回後還沒再次核對，notices 仍會列出
	var steps []string
	// probe 以狀態檔的複本執行 notices，不影響之後的步驟。
	probe := func(forget bool) string {
		home := t.TempDir()
		if err := os.CopyFS(filepath.Join(home, ".munin"), os.DirFS(filepath.Join(w.b.home, ".munin"))); err != nil {
			t.Fatal(err)
		}
		if forget {
			os.Remove(filepath.Join(home, ".munin", "notices.json"))
		}
		device{home, w.b.library}.use(t)
		_, out := runMunin("notices")
		return out
	}
	for range count {
		command := w.step(t)
		steps = append(steps, w.last)
		fail := func(text, out string) {
			t.Helper()
			t.Fatalf("%s：\n%s\n%s", text, strings.Join(steps, "\n"), out)
		}
		told := strings.Contains(w.out, reminder)
		old := gitText(w.remote, "log", "-p", "--format=", "--all") + gitText(w.b.library, "log", "-p", "-m", "--format=", "refs/munin/received")
		waiting, fresh := false, false
		for item := range walkFiles {
			announced[item] = announced[item] || recorded[item] && w.last == "乙 notices" && told
			if !w.private(item) {
				if command { // 移回後再次改為限定時，須重新說明
					delete(handled, item)
					delete(announced, item)
					delete(recorded, item)
				}
				continue
			}
			if command && strings.HasPrefix(w.last, "乙 memory-sync") && !strings.Contains(w.last, "--event") && told {
				handled[item] = true
			}
			if command {
				recorded[item] = strings.Contains(old, item+"-v") && !handled[item]
			}
			if strings.Contains(old, item+"-v") && !handled[item] {
				announced[item] = announced[item] || w.last == "乙 notices" && told
				waiting, fresh = true, fresh || !announced[item]
			}
		}
		if out := probe(true); waiting && !strings.Contains(out, reminder) {
			fail("notices 沒有列出仍有副本的項目", out)
		}
		switch out := probe(false); {
		case fresh && !strings.Contains(out, reminder):
			fail("notices 把沒有告知過的項目當成已告知", out)
		case w.last == "乙 notices" && strings.Contains(out, reminder):
			fail("notices 重複告知同一件事", out)
		}
		var disk struct{ Copies int }
		if data, err := os.ReadFile(filepath.Join(w.b.home, ".munin", "sync.json")); err != nil {
			t.Fatal(err)
		} else if err := json.Unmarshal(data, &disk); err != nil {
			t.Fatal(err)
		}
		if command && waiting && disk.Copies == 0 {
			fail("sync.json 沒有記錄仍有副本的項目", w.out)
		}
	}
}

// 每個時間只在對應的事真的發生時更新，發生時也一定更新。預期值由操作、連線與雙方的 Git 推導，不看實際的時間。
func TestPropertyTimesFollowWhatHappened(t *testing.T) {
	eachSeed(t, 10, func(t *testing.T, r *rand.Rand) {
		w := newSyncWalk(t, r)
		w.offlineAllowed = true
		type facts struct {
			memory.SyncState
			tip     string
			commits map[string]bool
		}
		look := func() (f facts) {
			f.SyncState, _ = memory.ReadSyncState(filepath.Join(w.b.home, ".munin"))
			f.tip = strings.TrimSpace(gitText(w.remote, "rev-parse", "main") + gitText(w.remote+"-offline", "rev-parse", "main"))
			f.commits = map[string]bool{}
			for _, dir := range []string{w.remote, w.remote + "-offline"} {
				for _, id := range strings.Fields(gitText(dir, "rev-list", "--all")) {
					f.commits[id] = true
				}
			}
			for _, id := range strings.Fields(gitText(w.b.library, "rev-list", "--exclude=refs/munin/received", "--all")) {
				f.commits[id] = true
			}
			return f
		}
		unreachable := false // 上一次嘗試時離線，讀取前的取得五分鐘內不再嘗試
		var steps []string
		for range 26 {
			before := look()
			command := w.step(t)
			if steps = append(steps, w.last); !command {
				continue
			}
			after := look()
			_, err := os.Stat(w.remote)
			online, reading := err == nil, strings.HasPrefix(w.last, "乙 memory-read")
			stopped := strings.Contains(w.out, "超過一半") // 連線前就停下來詢問
			tried := !stopped && !(reading && unreachable)
			if tried || stopped {
				unreachable = tried && !online
			}
			has := exec.Command("git", "-C", w.b.library, "merge-base", "--is-ancestor", after.tip, "HEAD").Run() == nil
			level := strings.TrimSpace(gitText(w.b.library, "rev-parse", "HEAD")) == after.tip
			created := false
			for id := range after.commits {
				created = created || !before.commits[id]
			}
			synced := !reading && tried && online && level
			for name, c := range map[string]struct{ got, want bool }{
				"pushed":     {!after.Pushed.Equal(before.Pushed), after.tip != before.tip},
				"committed":  {!after.Committed.Equal(before.Committed), created},
				"success":    {!after.Success.Equal(before.Success), synced},
				"輸出「遠端：已同步」": {strings.Contains(w.out, "遠端：已同步"), synced},
				"fetched":    {!after.Fetched.Equal(before.Fetched), tried && online && has},
			} {
				if c.got != c.want {
					t.Fatalf("%s 更新為 %v，預期 %v：\n%s\n%s", name, c.got, c.want, strings.Join(steps, "\n"), w.out)
				}
			}
		}
	})
}

// ---- 讀不到的檔案：條目可能搬到那裡，移除不先送出 ----

// hide 讓這台讀不到一個檔案，回傳恢復的方法。mode 是權限、失效的連結或特殊檔案，後兩種把內容移到記憶庫以外。
func hide(t *testing.T, d device, name, mode string) (restore func()) {
	t.Helper()
	full := filepath.Join(d.library, filepath.FromSlash(name))
	text, exists := d.text(name)
	if mode == "權限" {
		hosttrap.SkipOnWindows(t, "權限位元不限制存取")
		if !exists {
			return func() {}
		}
		if err := os.Chmod(full, 0); err != nil {
			t.Fatal(err)
		}
		return func() {
			if err := os.Chmod(full, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	os.Remove(full)
	switch outside := filepath.Join(t.TempDir(), "outside.md"); {
	case mode == "記憶庫以外的連結" && exists: // 讀得到，但不會同步
		write(t, outside, text)
		linkTo(t, d, outside, name)
	case mode == "特殊檔案":
		pipe(t, d, name)
	default:
		linkTo(t, d, "nowhere.md", name)
	}
	return func() {
		if err := os.Remove(full); err != nil {
			t.Fatal(err)
		}
		if exists {
			write(t, full, text)
		}
	}
}

var hideModes = []string{"權限", "失效的連結", "特殊檔案", "記憶庫以外的連結"}

// 甲由 alpha 搬到 beta，其中一個或兩個檔案這台讀不到。另一台不會少掉甲，也不會有兩筆；恢復讀取後一次送出。
func TestUnreadableFilesHoldTheMove(t *testing.T) {
	first, second := entryText("m-0001", "decision", "甲題", "原文一", active), entryText("m-0002", "decision", "乙題", "原文二", active)
	third := entryText("m-0003", "decision", "丙題", "原文三", active)
	base := map[string]string{"topics/alpha.md": first + "\n" + second, "topics/beta.md": third}
	mine := map[string]string{"topics/alpha.md": second, "topics/beta.md": third + "\n" + first}
	for _, mode := range hideModes {
		for which, hidden := range map[string][]string{"目的": {"topics/beta.md"}, "新的目的": {"topics/gamma.md"}, "來源": {"topics/alpha.md"}, "兩者": {"topics/alpha.md", "topics/beta.md"}} {
			t.Run(mode+"/"+which, func(t *testing.T) {
				to, mine := "topics/beta.md", mine
				if which == "新的目的" {
					to, mine = "topics/gamma.md", map[string]string{"topics/alpha.md": second, "topics/beta.md": third, "topics/gamma.md": first}
				}
				a, b, remote := twoDevices(t, func(a device) { put(t, a, base) })
				b.use(t)
				b.place(t, base, mine)
				var restore []func()
				for _, name := range hidden {
					restore = append(restore, hide(t, b, name, mode))
				}
				for range 2 {
					b.use(t)
					out := syncNow(t, exitOK)
					wantContains(t, out, hidden[0])
					wantOnce(t, remote)
					wantContains(t, gitText(remote, "show", "main:topics/alpha.md"), "m-0001")
					a.use(t)
					syncNow(t, exitOK)
					if text := a.read(t, "topics/alpha.md"); strings.Count(text, "m-0001") != 1 {
						t.Errorf("另一台的甲不是剛好一筆：\n%s\n%s", text, out)
					}
				}
				for _, back := range restore {
					back()
				}
				b.use(t)
				for range 2 {
					syncNow(t, exitOK)
				}
				wantOnce(t, remote)
				wantContains(t, gitText(remote, "show", "main:"+to), "m-0001")
				wantMissing(t, gitText(remote, "show", "main:topics/alpha.md"), "m-0001")
				a.use(t)
				syncNow(t, exitOK)
				wantContains(t, a.read(t, to), "m-0001")
			})
		}
	}
}

// 一台做一組合法的修改，其中幾個檔案這台讀不到。雙方都還有的條目不會從遠端消失，同一筆也不會出現兩次；恢復讀取後全部送出。
func TestPropertyUnreadableFilesKeepEntries(t *testing.T) {
	eachSeed(t, 8, func(t *testing.T, r *rand.Rand) {
		base := genLibrary{entries: map[string]genEntry{
			"m-0001": {"RULES.md", "rule", "甲題", "原文一"}, "m-0002": {"RULES.md", "rule", "乙題", "原文二"},
			"m-0003": {"topics/a.md", "decision", "丙題", "原文三"}, "m-0004": {"topics/b.md", "decision", "丁題", "原文四"},
		}, envs: []string{"linux", "windows"}, values: map[string]string{}, purpose: "合成", prefs: map[string]string{"notify_mode": "important"}, daily: []string{"- 起點"}}
		mine := base.clone()
		for i := range 2 + r.Intn(4) {
			mine.change(r, "b", fmt.Sprintf("bb%02d", i))
		}
		if id := pick(r, "m-0001", "m-0003", "m-0004"); mine.entries[id].file != "" { // 一定有一筆搬移
			e := mine.entries[id]
			e.file = pick(r, "RULES.md", "topics/a.md", "topics/b.md")
			mine.entries[id] = e
		}
		_, b, remote := twoDevices(t, func(a device) { put(t, a, base.files(t)) })
		b.use(t)
		b.place(t, base.files(t), mine.files(t))
		var restore []func()
		names := []string{"RULES.md", "topics/a.md", "topics/b.md"}
		r.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
		for _, name := range names[:1+r.Intn(2)] {
			restore = append(restore, hide(t, b, name, pick(r, hideModes...)))
		}
		for range 2 {
			out := syncNow(t, exitOK)
			wantOnce(t, remote)
			wantKept(t, remote, base.files(t), mine.files(t))
			if t.Failed() {
				t.Fatalf("讀不到 %v：\n%s", names, out)
			}
		}
		for _, back := range restore {
			back()
		}
		for range 2 {
			syncNow(t, exitOK)
		}
		wantOnce(t, remote)
		all := ""
		for _, name := range strings.Fields(gitText(remote, "ls-tree", "-r", "--name-only", "main")) {
			all += gitText(remote, "show", "main:"+name)
		}
		for id, e := range mine.entries {
			if !strings.HasPrefix(e.file, "private/") && !strings.Contains(all, `"id":"`+id+`"`) {
				t.Errorf("恢復讀取後 %s 沒有送出", id)
			}
		}
	})
}

// 只靠自動同步的使用者看不到同步的輸出，等待中的檔案由 notices 告知一次，數量增加時再告知，處理後不再列出。
func TestWaitingFilesReachNotices(t *testing.T) {
	const secret = "\n密碼 password=Synthetic-Pa55word-123\n"
	_, b, _ := twoDevices(t, nil)
	b.use(t)
	syncNow(t, exitOK)
	wantMissing(t, munin(t, exitOK, "notices"), "沒有納入同步")
	put(t, b, map[string]string{"topics/a.md": "# 甲" + secret})
	runMunin("memory-sync", "--event", "end")
	wantContains(t, munin(t, exitOK, "notices"), "同步：1 個檔案沒有納入同步", "munin memory-sync")
	wantMissing(t, munin(t, exitOK, "notices"), "沒有納入同步")
	put(t, b, map[string]string{"topics/b.md": "# 乙" + secret})
	runMunin("memory-sync", "--event", "end")
	wantContains(t, munin(t, exitOK, "notices"), "同步：2 個檔案沒有納入同步")
	put(t, b, map[string]string{"topics/a.md": "# 甲\n", "topics/b.md": "# 乙\n"})
	runMunin("memory-sync", "--event", "end")
	wantMissing(t, munin(t, exitOK, "notices"), "沒有納入同步")
}
