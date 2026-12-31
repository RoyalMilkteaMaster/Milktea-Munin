package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/memory"
)

// 寫入失敗的方式。後兩種連還原都寫不進去。
const (
	once    = "只有這一次"
	onwards = "之後全部"
	full    = "之後全部，但仍能移除檔案" // 例如磁碟已滿
)

// faulty 讓 act 的第 from 次寫入或移除（由 1 起算）依 how 失敗，from 為 0 時不失敗。回傳寫入與移除的次數，以及其中失敗的次數。
func faulty(from int, how string, act func()) (writes, failed int) {
	defer func(old func(string, bool) error) { memory.BeforeWrite = old }(memory.BeforeWrite)
	memory.BeforeWrite = func(_ string, remove bool) error {
		if writes++; from > 0 && (writes == from && (how != full || !remove) || writes > from && (how == onwards || how == full && !remove)) {
			failed++
			return errors.New("測試：磁碟不能寫入")
		}
		return nil
	}
	act()
	return writes, failed
}

func batchesOf(t *testing.T, files map[string]string) (list []string) {
	t.Helper()
	var batches []json.RawMessage
	if text := files[recordName]; text != "" {
		if err := json.Unmarshal([]byte(text), &batches); err != nil {
			t.Fatalf("紀錄檔不是清單：%v\n%s", err, text)
		}
	}
	for _, batch := range batches {
		list = append(list, string(batch))
	}
	return list
}

// sortBatches 依檔案中的金鑰自行驗證各批。能讀的以沒有多餘空白的寫法表示，讀不懂的 unreadable 維持原文。
// all 依原本的順序包含兩者。期限內出現兩份的都算讀不懂。
func sortBatches(t *testing.T, files map[string]string) (all, unreadable []string) {
	t.Helper()
	key, err := hex.DecodeString(strings.TrimSpace(files[keyName]))
	usable := err == nil && len(key) == 32
	plain := map[string]string{}
	copies := map[string]int{}
	batches := batchesOf(t, files)
	for _, text := range batches {
		var r recovery
		var compact bytes.Buffer
		if json.Unmarshal([]byte(text), &r) == nil && json.Compact(&compact, []byte(text)) == nil && usable && r.signed(t, key) == compact.String() {
			plain[text] = compact.String()
			if !past(t, r) {
				copies[plain[text]]++
			}
		}
	}
	for _, text := range batches {
		if same, ok := plain[text]; ok && copies[same] < 2 {
			all = append(all, same)
		} else {
			all, unreadable = append(all, text), append(unreadable, text)
		}
	}
	return all, unreadable
}

func past(t *testing.T, r recovery) bool {
	t.Helper()
	var at time.Time
	if err := json.Unmarshal(r.At, &at); err != nil {
		t.Fatal(err)
	}
	return !now().Before(at.Add(30 * 24 * time.Hour))
}

// appended 是在 text 之後空一行加上 own。檔案使用 CRLF 時，空行也使用 CRLF。
func appended(text, own string) string {
	newline := "\n"
	if strings.Contains(text, "\r\n") {
		newline = "\r\n"
	}
	if text == "" {
		return own
	}
	return strings.TrimRight(text, "\r\n") + strings.Repeat(newline, max(2, strings.Count(text[len(strings.TrimRight(text, "\r\n")):], "\n"))) + own
}

// 沒有被這次操作指定的隔離內容，不論操作成功、拒絕，或在任何一次寫入失敗，都不受影響：
//
//  1. 讀不懂的批次不多不少、逐位元組相同、順序不變。唯一的例外是移除單一筆紀錄時所指的那一筆，其他批次連排版都不變。
//  2. 原本的金鑰逐位元組相同，除非這次操作應當移除最後一筆紀錄。
//  3. 原本可以復原的批次仍然可以復原，復原後整個記憶庫與預期逐位元組相同。
//
// 預期的結果都由測試推算：遺忘以前保存的檔案、測試建立的批次，以及這次操作的對象，不使用復原命令的結果。
// 另外，只有一次寫入失敗時全部檔案都還原。遺忘失敗時對象不能遺失：留在原處，或仍可由復原放回。
func TestOperationsLeaveOtherQuarantinedContentAlone(t *testing.T) {
	f, _ := chatDecision(t)
	start := now()
	t.Cleanup(func(old func() time.Time) func() { return func() { now = old } }(now))
	day := func(n int) { now = func() time.Time { return start.AddDate(0, 0, n) } }
	progress(t, f, "已完成")
	munin(t, exitOK, "project-update", "--dir", f.b, "--seen", overviewOf(t, f, f.idB)[3], "--progress", "進行中")
	first := saved(t, "隔離的偏好", "先遺忘的正文 <甲>。")
	remember(t, exitOK, "--basis", "requested", "--confirm", "--kind", "lesson", "--level", "red", "--scope", "global", "--reason", "測試原因", "--title", "教訓", "--body", "教訓的正文。")
	saved(t, "留下的偏好", "留下的正文。")
	second := overviewOf(t, f, f.idA)
	edit := func(name string, change func(string) string) {
		path := filepath.Join(f.library, filepath.FromSlash(name))
		old := readFile(t, path)
		if text := change(old); text != old {
			write(t, path, text)
			return
		}
		t.Fatal("檔案沒有改變", name)
	}
	const preferences, daily = "PREFERENCES.md", "daily/2026-01-05.md"
	// 第一筆在 CRLF 檔案中間，檔尾沒有換行。隨第二筆移出的每日摘要在 LF 檔案，前面是手寫內容，後面是另一個專案的摘要。
	edit(preferences, func(s string) string { return strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\r\n") })
	edit(daily, func(s string) string { return "手寫的開頭\n\n" + s })
	original := snapshot(t, f.home)
	first[3] = only(t, slices.DeleteFunc(stored(t, f.library, "active"), func(e memory.Entry) bool { return e.ID != first[1] })).Version()
	lifecycle(t, exitOK, "memory-forget", first)
	day(10)
	lifecycle(t, exitOK, "memory-forget", second)
	base := snapshot(t, f.home)
	records := batchesOf(t, base)
	if len(records) != 2 {
		t.Fatal("應有兩次遺忘", len(records))
	}
	owners := []string{first[1], second[1]}
	contents := make([]recovery, len(records))
	for i, record := range records {
		if err := json.Unmarshal([]byte(record), &contents[i]); err != nil {
			t.Fatal(err)
		}
		for j := range contents[i].Items { // 紀錄使用這台電腦的分隔符號
			contents[i].Items[j].Path = filepath.ToSlash(contents[i].Items[j].Path)
		}
	}
	if a, b := contents[0].Items, contents[1].Items; len(a) != 1 || !strings.Contains(a[0].Text, "\r\n") || len(b) != 2 || b[1].Path != daily || !strings.Contains(b[1].Text, "- 已完成") {
		t.Fatalf("隔離的內容應有 CRLF 檔案中的一筆、整個檔案與每日摘要：%+v", contents)
	}
	key := base[keyName]
	delete(base, recordName)
	delete(base, keyName)
	target := map[string]memory.Entry{"第一筆": {ID: owners[0]}, "第二筆": {ID: owners[1]}}
	for _, name := range names(base) {
		if strings.HasPrefix(name, libraryDir) && strings.HasSuffix(name, ".md") {
			for _, e := range memory.ParseDocument([]byte(base[name])).Entries() {
				target[e.Kind] = e
			}
		}
	}

	for _, r := range contents { // 紀錄中的原文也要與遺忘以前保存的檔案核對，才能當成預期的結果
		for _, item := range r.Items {
			whole, left := original[libraryDir+item.Path], base[libraryDir+item.Path]
			if strings.Count(whole, item.Text) != 1 || strings.Replace(whole, item.Text, "", 1) != left {
				t.Fatalf("移出的不是原本的整筆：%q", item.Text)
			}
		}
	}

	// restored 是由 from 復原一批後應有的記憶庫。每一項都在不同的檔案。
	restored := func(from map[string]string, owner int) map[string]string {
		want := maps.Clone(from)
		for _, item := range contents[owner].Items {
			name := libraryDir + item.Path
			if want[name] = appended(from[name], item.Text); from[name] == base[name] { // 原處沒有改動
				want[name] = original[name]
			}
		}
		return want
	}

	type form struct {
		name   string
		change func(string) string // nil 表示沒有這一批
		broken bool                // 鑑別碼或編碼不符，用原本的金鑰也讀不懂
	}
	loose := func(s string) string { // 縮排、換行與多餘的空白
		return " " + regexp.MustCompile(`"(id|at|items|path)":`).ReplaceAllString(s, "\n\t \"$1\" :  ")
	}
	plain := func(s string) string { return strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(s) }
	damage := func(s string) string { return strings.Replace(s, `"path":"`, `"path":"x/`, 1) }
	older := func(s string) string {
		return regexp.MustCompile(`"mac":"\w+"`).ReplaceAllString(s, `"sum":"0123456789abcdef"`)
	}
	same := func(s string) string { return s }
	forms := []form{
		{"沒有", nil, false}, {"正常", same, false}, {"舊格式", older, true}, {"損壞", damage, true},
		{"舊格式加空白", func(s string) string { return loose(older(s)) }, true},
		{"等值的跳脫", plain, true},
	}
	type batch struct {
		owner  int
		text   string
		broken bool
	}
	type state struct {
		name, key string
		batches   []batch
		more      map[string]string // 與 base 不同的檔案
	}
	var states []state
	keys := []struct{ name, text string }{{"原本的", key}, {"遺失", ""}, {"另一把", strings.Repeat("0f", 32) + "\n"}, {"截斷", key[:20]}}
	of := func(owner int, f form) []batch {
		if f.change == nil {
			return nil
		}
		text := f.change(records[owner])
		if f.broken && text == records[owner] {
			t.Fatal("紀錄沒有改變", f.name)
		}
		return []batch{{owner, text, f.broken}}
	}
	for _, k := range keys {
		for _, a := range forms {
			for _, b := range forms {
				states = append(states, state{a.name + "、" + b.name + "／金鑰" + k.name, k.text, slices.Concat(of(0, a), of(1, b)), nil})
			}
		}
	}
	for _, k := range keys[:2] { // 與正常的紀錄內容相同的副本，在它之前或之後
		for owner := range records {
			for _, b := range forms[:4] {
				for _, c := range []form{{"相同", same, false}, {"加空白", loose, false}, {"等值的跳脫", plain, true}, {"損壞加空白", func(s string) string { return loose(damage(s)) }, true}} {
					both := slices.Concat(of(owner, forms[1]), of(1-owner, b))
					name := []string{"第一筆", "第二筆"}[owner] + "的副本" + c.name + "、另一筆" + b.name + "／金鑰" + k.name
					states = append(states, state{name + "／在前", k.text, slices.Concat(of(owner, c), both), nil}, state{name + "／在後", k.text, slices.Concat(both, of(owner, c)), nil})
				}
			}
		}
	}

	for _, k := range keys {
		states = append(states, state{"空清單／金鑰" + k.name, k.text, nil, map[string]string{recordName: "[]\n"}})
	}
	edited := map[string]string{ // 使用者在遺忘以後另有改動，不能放回原處
		libraryDir + preferences: base[libraryDir+preferences] + "\r\n手寫的一行",
		libraryDir + daily:       strings.Replace(base[libraryDir+daily], "手寫的開頭\n", "手寫的開頭\n又一行\n", 1),
	}
	for _, pair := range [][2]int{{1, 0}, {0, 1}, {1, 1}, {1, 3}, {3, 1}, {1, 5}} {
		a, b := forms[pair[0]], forms[pair[1]]
		states = append(states, state{a.name + "、" + b.name + "／檔案另有改動", key, slices.Concat(of(0, a), of(1, b)), edited})
	}

	type operation struct {
		what, target string
		day          int
	}
	operations := []operation{
		{"遺忘", "lesson", 10}, {"遺忘", "overview", 10}, {"遺忘", "decision", 10}, {"遺忘", "preference", 10}, {"遺忘", "lesson", 31},
		{"復原", "第一筆", 10}, {"復原", "第二筆", 10}, {"復原", "第二筆", 31},
		{"預覽", "lesson", 10}, {"預覽", "第二筆", 10},
		{"徹底刪除", "lesson", 10}, {"徹底刪除", "decision", 10}, {"徹底刪除", "preference", 10}, {"徹底刪除", "第一筆", 10}, {"徹底刪除", "第二筆", 10}, {"徹底刪除", "lesson", 31},
		{"移除紀錄", "第一筆讀不懂的", 10}, {"移除紀錄", "最後一筆讀不懂的", 10}, {"移除紀錄", "第一筆讀不懂的", 31},
		{"列出", "", 10}, {"列出", "", 31}, {"列出", "", 41}, {"讀取", "", 31},
	}
	files := snapshot(t, f.home)
	to := func(want map[string]string) {
		putHome(t, f.home, files, want)
		files = maps.Clone(want)
	}
	library := func(files map[string]string) map[string]string {
		only := maps.Clone(files)
		maps.DeleteFunc(only, func(name, _ string) bool { return !strings.HasPrefix(name, libraryDir) || strings.HasSuffix(name, "/") })
		return only
	}
	// comeBack 由 from 復原一筆，回傳是否成功與復原後的記憶庫。
	comeBack := func(from map[string]string, id string) (bool, map[string]string) {
		to(from)
		code, _ := safely("memory-restore", "--id", id, "--confirm")
		files = snapshot(t, f.home)
		return code == exitOK, library(files)
	}
	runs, failures, outcomes, wrong := 0, 0, map[string]int{}, map[string]int{}
	for _, s := range states {
		t.Run(s.name, func(t *testing.T) {
			begin := maps.Clone(base)
			var texts []string
			for _, b := range s.batches {
				texts = append(texts, b.text)
			}
			if len(texts) > 0 {
				begin[recordName] = "[" + strings.Join(texts, ",\n ") + "]\n"
			}
			if s.key != "" {
				begin[keyName] = s.key
			}
			maps.Copy(begin, s.more)
			for _, op := range operations {
				day(op.day)
				expired := func(owner int) bool { return op.day >= 30+10*owner }
				// 由測試建立的批次推算哪些讀不懂、哪些還在期限內，以及各筆能不能復原。
				type view struct {
					all, readable, unreadable []string     // all 依順序包含兩者
					last                      map[int]bool // 最近一份是否讀得懂
					rows                      []batch      // 與 all 對應
				}
				look := func(batches []batch) (v view) {
					v.last = map[int]bool{}
					for _, b := range batches {
						copies := 0
						for _, x := range batches {
							if !x.broken && x.owner == b.owner {
								copies++
							}
						}
						text := strings.TrimSpace(b.text)
						if b.broken || s.key != key || copies > 1 && !expired(b.owner) {
							v.unreadable, v.last[b.owner] = append(v.unreadable, text), false
						} else if !expired(b.owner) {
							text = records[b.owner]
							v.readable, v.last[b.owner] = append(v.readable, text), true
						} else {
							continue
						}
						v.all, v.rows = append(v.all, text), append(v.rows, b)
					}
					return v
				}
				had := look(s.batches)
				all, readable, unreadable, last := had.all, had.readable, had.unreadable, had.last
				picked := -1 // 要移除的一筆在 all 的位置
				for i, text := range all {
					if op.what == "移除紀錄" && slices.Contains(unreadable, text) && (picked < 0 || op.target != "第一筆讀不懂的") {
						picked = i
					}
				}
				can := func(owner int) bool { return last[owner] && (owner == 0 || len(unreadable) == 0) } // 第一筆與其他遺忘無關
				e := target[op.target]
				args := map[string][]string{
					"遺忘": {"memory-forget", "--id", e.ID, "--confirm"}, "復原": {"memory-restore", "--id", e.ID, "--confirm"},
					"預覽": {"memory-purge", "--id", e.ID}, "列出": {"memory-restore"}, "讀取": {"memory-read"},
				}[op.what]
				switch op.what {
				case "遺忘":
					args = append(args, "--seen", e.Version())
				case "移除紀錄":
					code := "1-0123456789abcdef"
					if picked >= 0 {
						code = fmt.Sprintf("%d-%s", picked+1, shortSum(all[picked]))
					}
					to(begin)
					_, out := safely("memory-purge", "--record", code)
					files = snapshot(t, f.home)
					if want := library(begin); !maps.Equal(library(files), want) || files[recordName] != begin[recordName] || files[keyName] != begin[keyName] {
						t.Errorf("預覽不應變更任何檔案：%s", out)
					}
					args = []string{"memory-purge", "--record", code, "--confirm", "0"}
					if m := rangeCode.FindStringSubmatch(out); m != nil {
						args[4] = m[1]
					}
				case "徹底刪除":
					to(begin)
					_, out := safely("memory-purge", "--id", e.ID)
					files = snapshot(t, f.home)
					code := rangeCode.FindStringSubmatch(out)
					if args = []string{"memory-purge", "--id", e.ID, "--confirm", "0"}; code != nil {
						args[4] = code[1]
					}
				}

				try := func(from int, how string) int {
					to(begin)
					code, out := 0, ""
					writes, failed := faulty(from, how, func() { code, out = safely(args...) })
					files = snapshot(t, f.home)
					end := maps.Clone(files)
					runs++
					outcomes[op.what+map[bool]string{true: "成功", false: "未完成"}[code == exitOK]]++
					report := func(format string, more ...any) {
						t.Helper()
						kind, _, _ := strings.Cut(format, "：")
						wrong[kind]++
						if failures++; failures <= 20 {
							t.Errorf("第 %d 天%s%s，第 %d 次寫入失敗（%s），結束碼 %d：%s\n"+format,
								append([]any{op.day, op.what, op.target, from, how, code, out}, more...)...)
						}
					}
					if code == -1 {
						report("當機")
					}
					all, readable, unreadable, last := all, readable, unreadable, last
					can := can
					if op.what == "移除紀錄" {
						if from == 0 && (code == exitOK) != (picked >= 0 && s.key != key[:20]) { // 金鑰本身損壞時一律先處理金鑰
							report("是否能移除不符，讀不懂的有 %d 筆", len(had.unreadable))
						}
						if code == exitOK {
							after := look(slices.Delete(slices.Clone(had.rows), picked, picked+1))
							all, readable, unreadable, last = after.all, after.readable, after.unreadable, after.last
							can = func(owner int) bool { return last[owner] && (owner == 0 || len(unreadable) == 0) }
							var want []string
							for _, b := range after.rows {
								want = append(want, strings.TrimSpace(b.text))
							}
							if got := batchesOf(t, end); !slices.Equal(got, want) {
								report("其他批次應連排版都不變：%q\n應為 %q", got, want)
							}
						}
					}
					succeeded := code == exitOK && (op.what != "讀取" || failed == 0) // 讀取時的清理失敗不影響結束碼
					designated := func(text string) bool {
						var r recovery
						_ = json.Unmarshal([]byte(text), &r)
						return e.ID != "" && r.ID == e.ID
					}

					// 1. 批次。讀得懂的也要逐一相符，除了這次的對象，以及失敗時尚未移除的期滿內容。
					left, broken := sortBatches(t, end)
					if !slices.Equal(broken, unreadable) {
						report("讀不懂的批次應不多不少且原樣保留：%q\n原本 %q", broken, unreadable)
					}
					mine, others, stale := 0, []string{}, 0
					for _, text := range left {
						var r recovery
						_ = json.Unmarshal([]byte(text), &r)
						switch {
						case slices.Contains(broken, text):
							others = append(others, text)
						case past(t, r):
							stale++
						case designated(text):
							mine++
						default:
							others = append(others, text)
						}
					}
					if want := slices.DeleteFunc(slices.Clone(all), func(text string) bool { return designated(text) && !slices.Contains(unreadable, text) }); !slices.Equal(others, want) {
						report("其他批次的內容與順序應不變：%q\n原本 %q", others, want)
					}
					if succeeded && stale > 0 {
						report("期滿的內容沒有移除")
					}
					if want := map[string]int{"遺忘": 1}[op.what]; succeeded && mine != want {
						report("對象的復原紀錄應有 %d 筆，實際 %d 筆", want, mine)
					}

					// 2. 金鑰。這次操作應當移除最後一筆時才一併移除。
					emptied := succeeded && len(s.batches) > 0 && len(unreadable) == 0 && op.what != "遺忘" && !slices.ContainsFunc(readable, func(text string) bool { return !designated(text) })
					switch _, kept := end[keyName]; {
					case emptied:
						if _, ok := end[recordName]; ok || kept && (failed == 0 || end[keyName] != begin[keyName]) {
							report("最後一筆移除後，不應留下紀錄與金鑰：%q %q", end[recordName], end[keyName])
						}
					case begin[keyName] != "" && end[keyName] != begin[keyName]:
						report("金鑰改變：%q", end[keyName])
					case begin[keyName] == "" && kept && mine == 0 && (from == 0 || how == once):
						report("留下沒有用途的金鑰")
					}

					if from > 0 && how == once && code != exitOK && !maps.Equal(begin, end) { // 其他寫入都成功，還原也會成功
						report("只有一次寫入失敗時，應還原全部檔案：%s", firstDifference(begin, end))
					}
					if op.what == "遺忘" && code != exitOK && !maps.Equal(library(begin), library(end)) {
						if ok, got := comeBack(end, e.ID); !ok || !maps.Equal(library(begin), got) {
							report("遺忘失敗後，對象已移出又不能放回：%s", firstDifference(library(begin), got))
						}
					}

					// 3. 復原結果。
					if owner := slices.Index(owners, e.ID); op.what == "復原" && from == 0 {
						if succeeded != can(owner) {
							report("是否能復原應為 %v", can(owner))
						} else if want := library(restored(begin, owner)); succeeded && !maps.Equal(library(end), want) {
							report("復原的結果與預期不同：%s", firstDifference(want, library(end)))
						}
					}
					if op.what == "列出" && from == 0 && succeeded {
						count := 0
						for owner := range owners {
							if can(owner) {
								count++
							}
						}
						listed, blocked, _ := strings.Cut(out, "目前不能復原：")
						if !strings.HasPrefix(out, fmt.Sprintf("可復原：%d 筆\n", count)) || strings.HasPrefix(blocked, fmt.Sprintf("%d 筆\n", len(readable)-count)) != (len(readable) > count) {
							report("可復原的應有 %d 筆，另有 %d 筆不能復原", count, len(readable)-count)
						}
						for owner, id := range owners {
							if strings.Contains(listed, "--id "+id) != can(owner) {
								report("清單應與能不能復原一致")
							}
						}
					}
					if maps.Equal(begin, end) && from > 0 { // 與沒有操作相同，已由沒有失敗的一次核對
						return writes
					}
					for owner, id := range owners {
						if !can(owner) || id == e.ID {
							continue
						}
						ok, got := comeBack(end, id)
						if !ok {
							report("原本可以復原的不能復原：%s", id)
						} else if want := library(restored(end, owner)); !maps.Equal(got, want) {
							report("其他批次復原的結果與預期不同：%s", firstDifference(want, got))
						}
					}
					return writes
				}
				for n := range try(0, "") {
					for _, how := range []string{once, onwards, full} {
						try(n+1, how)
					}
				}
			}
		})
	}
	t.Logf("起始狀態 %d 種，操作 %d 種，執行 %d 次 %v，不符 %d 次 %v", len(states), len(operations), runs, outcomes, failures, wrong)
}
