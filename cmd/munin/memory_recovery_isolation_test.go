package main

import (
	"encoding/json"
	"errors"
	"maps"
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

// faulty 讓 act 的第 from 次寫入或移除（由 1 起算）依 how 失敗，from 為 0 時不失敗。回傳寫入與移除的次數。
func faulty(from int, how string, act func()) (writes int) {
	defer func(old func(string, bool) error) { memory.BeforeWrite = old }(memory.BeforeWrite)
	memory.BeforeWrite = func(_ string, remove bool) error {
		if writes++; from > 0 && (writes == from && (how != full || !remove) || writes > from && (how == onwards || how == full && !remove)) {
			return errors.New("測試：磁碟不能寫入")
		}
		return nil
	}
	act()
	return writes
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

// 沒有被這次操作指定的隔離內容，不論操作成功、拒絕，或在任何一次寫入失敗，都不受影響：
//
//  1. 讀不懂的批次逐位元組相同。
//  2. 原本的金鑰逐位元組相同，除非這次操作成功移除了最後一筆紀錄。
//  3. 原本可以復原的批次仍然可以復原，結果逐位元組相同。
//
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
	second := overviewOf(t, f, f.idA)
	lifecycle(t, exitOK, "memory-forget", first)
	day(10)
	lifecycle(t, exitOK, "memory-forget", second)
	base := snapshot(t, f.home)
	records := batchesOf(t, base)
	if len(records) != 2 {
		t.Fatal("應有兩次遺忘", len(records))
	}
	owners := []string{first[1], second[1]}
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
				states = append(states, state{a.name + "、" + b.name + "／金鑰" + k.name, k.text, slices.Concat(of(0, a), of(1, b))})
			}
		}
	}
	for _, k := range keys[:2] { // 與正常的紀錄內容相同的副本，在它之前或之後
		for owner := range records {
			for _, b := range forms[:4] {
				for _, c := range []form{{"相同", same, false}, {"加空白", loose, false}, {"等值的跳脫", plain, true}, {"損壞加空白", func(s string) string { return loose(damage(s)) }, true}} {
					both := slices.Concat(of(owner, forms[1]), of(1-owner, b))
					name := []string{"第一筆", "第二筆"}[owner] + "的副本" + c.name + "、另一筆" + b.name + "／金鑰" + k.name
					states = append(states, state{name + "／在前", k.text, slices.Concat(of(owner, c), both)}, state{name + "／在後", k.text, slices.Concat(both, of(owner, c))})
				}
			}
		}
	}

	type operation struct {
		what, target string
		day          int
	}
	operations := []operation{
		{"遺忘", "lesson", 10}, {"遺忘", "overview", 10}, {"遺忘", "decision", 10}, {"遺忘", "lesson", 31},
		{"復原", "第一筆", 10}, {"復原", "第二筆", 10}, {"復原", "第二筆", 31},
		{"預覽", "lesson", 10}, {"預覽", "第二筆", 10},
		{"徹底刪除", "lesson", 10}, {"徹底刪除", "decision", 10}, {"徹底刪除", "第一筆", 10}, {"徹底刪除", "第二筆", 10}, {"徹底刪除", "lesson", 31},
		{"列出", "", 10}, {"列出", "", 31}, {"列出", "", 41}, {"讀取", "", 31},
	}
	files := snapshot(t, f.home)
	to := func(want map[string]string) {
		put(t, f.home, files, want)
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
		type before struct {
			ok   bool
			want map[string]string
		}
		known := map[int]before{} // 日期與批次
		for _, op := range operations {
			day(op.day)
			expired := func(owner int) bool { return op.day >= 30+10*owner }
			var unreadable []string
			for _, b := range s.batches {
				copies := 0
				for _, x := range s.batches {
					if !x.broken && x.owner == b.owner {
						copies++
					}
				}
				if b.broken || s.key != key || copies > 1 && !expired(b.owner) {
					unreadable = append(unreadable, strings.TrimSpace(b.text))
				}
			}
			for owner, id := range owners {
				if at := op.day*2 + owner; known[at].want == nil {
					ok, want := comeBack(begin, id)
					known[at] = before{ok, want}
				}
			}
			e := target[op.target]
			args := map[string][]string{
				"遺忘": {"memory-forget", "--id", e.ID, "--confirm"}, "復原": {"memory-restore", "--id", e.ID, "--confirm"},
				"預覽": {"memory-purge", "--id", e.ID}, "列出": {"memory-restore"}, "讀取": {"memory-read"},
			}[op.what]
			switch op.what {
			case "遺忘":
				args = append(args, "--seen", e.Version())
			case "徹底刪除":
				to(begin)
				_, out := safely("memory-purge", "--id", e.ID)
				files = snapshot(t, f.home)
				code := rangeCode.FindStringSubmatch(out)
				if args = []string{"memory-purge", "--id", e.ID, "--confirm", "0"}; code != nil {
					args[4] = code[1]
				}
			}

			try := func(from int, how string) (writes int) {
				to(begin)
				code, out := 0, ""
				writes = faulty(from, how, func() { code, out = safely(args...) })
				files = snapshot(t, f.home)
				end := maps.Clone(files)
				runs++
				outcomes[op.what+map[bool]string{true: "成功", false: "未完成"}[code == exitOK]]++
				report := func(format string, more ...any) {
					t.Helper()
					kind, _, _ := strings.Cut(format, "：")
					wrong[kind]++
					if failures++; failures <= 20 {
						t.Errorf("%s：第 %d 天%s%s，第 %d 次寫入失敗（%s），結束碼 %d：%s\n"+format,
							append([]any{s.name, op.day, op.what, op.target, from, how, code, out}, more...)...)
					}
				}
				if code == -1 {
					report("當機")
				}
				left := batchesOf(t, end)
				for _, text := range unreadable {
					i := slices.Index(left, text)
					if i < 0 {
						report("讀不懂的批次沒有原樣保留：%s\n%s", text, end[recordName])
						break
					}
					left = left[i+1:]
				}
				if emptied := code == exitOK && begin[recordName] != "" && end[recordName] == ""; begin[keyName] != "" && end[keyName] != begin[keyName] && !emptied {
					report("金鑰改變：%q", end[keyName])
				}
				for _, b := range s.batches {
					if from == 0 && code == exitOK && expired(b.owner) && !b.broken && s.key == key && slices.Contains(batchesOf(t, end), strings.TrimSpace(b.text)) {
						report("期滿的內容沒有移除")
					}
				}
				if from > 0 && how == once && code != exitOK && !maps.Equal(begin, end) { // 其他寫入都成功，還原也會成功
					report("只有一次寫入失敗時，應還原全部檔案：%s", firstDifference(begin, end))
				}
				if op.what == "遺忘" && code != exitOK && !maps.Equal(library(begin), library(end)) {
					if ok, got := comeBack(end, e.ID); !ok || !maps.Equal(library(begin), got) {
						report("遺忘失敗後，對象已移出又不能放回：%s", firstDifference(library(begin), got))
					}
				}
				if maps.Equal(begin, end) {
					return writes
				}
				for owner, id := range owners {
					old := known[op.day*2+owner]
					if !old.ok || id == e.ID {
						continue
					}
					ok, got := comeBack(end, id)
					if !ok {
						report("原本可以復原的%s不能復原", id)
						continue
					}
					var r recovery
					if err := json.Unmarshal([]byte(records[owner]), &r); err != nil {
						t.Fatal(err)
					}
					for _, item := range r.Items {
						name := libraryDir + item.Path
						if end[name] == begin[name] && got[name] != old.want[name] {
							report("復原 %s 的結果不同：%q\n原本 %q", id, got[name], old.want[name])
						}
						for _, x := range memory.ParseDocument([]byte(item.Text)).Entries() { // 這次操作改寫了同一個檔案
							if !strings.Contains(got[name], strings.TrimSpace(x.Body)) {
								report("復原 %s 後缺少 %q：%q", id, x.Body, got[name])
							}
						}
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
	}
	t.Logf("起始狀態 %d 種，操作 %d 種，執行 %d 次 %v，不符 %d 次 %v", len(states), len(operations), runs, outcomes, failures, wrong)
}
