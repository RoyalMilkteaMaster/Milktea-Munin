package memory

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPeriodsFollowTheLimits(t *testing.T) {
	at := func(second int) time.Time { return time.Date(2026, 2, 1, 0, 0, second, 0, time.UTC) }
	s := AccessSettings{Limits: map[string]Level{"ai:claude": ReadOnly}} // 直接寫入設定檔，不知道何時開始
	step := func(second int, target string, level Level, want ...LimitPeriod) {
		t.Helper()
		next := AccessSettings{Limits: map[string]Level{}}
		for target, level := range s.Limits {
			next.Limits[target] = level
		}
		next.SetLimit(target, level)
		next.Periods = next.periodsSince(s, at(second).Add(time.Second/2))
		if s = next; !reflect.DeepEqual(s.Periods, want) {
			t.Errorf("第 %d 秒：%v，預期 %v", second, s.Periods, want)
		}
	}
	unknown := LimitPeriod{Target: "ai:claude"}
	open := LimitPeriod{Target: "project:p-a", From: at(10)}
	closed := LimitPeriod{Target: "project:p-a", From: at(10), To: at(31)}
	step(10, "Project:P-A", Isolated, unknown, open)
	step(20, "project:p-a", ReadOnly, unknown, open) // 等級改變而仍受限，是同一段期間
	step(30, "project:p-a", ReadWrite, unknown, closed)
	step(40, "project:p-a", ReadWrite, unknown, closed)
	step(50, "project:p-a", ReadOnly, unknown, closed, LimitPeriod{Target: "project:p-a", From: at(50)})
	step(60, "ai:claude", ReadWrite, LimitPeriod{Target: "ai:claude", To: at(61)}, closed, LimitPeriod{Target: "project:p-a", From: at(50)})
}

// 期間由核心記下，呼叫端不能清除。無法解讀時停止存取。
func TestPeriodsCannotBeCleared(t *testing.T) {
	c := newCommitCase(t)
	c.must(UpdateAccessSettings(c.runtimeRoot, true, func(s *AccessSettings) { s.SetLimit("ai:claude", Isolated) }))
	c.must(UpdateAccessSettings(c.runtimeRoot, true, func(s *AccessSettings) { s.SetLimit("ai:claude", ReadWrite); s.Periods = nil }))
	s, err := ReadAccessSettings(c.runtimeRoot)
	c.must(err)
	if len(s.Limits) != 0 || len(s.Periods) != 1 || s.Periods[0].From.IsZero() || !s.Periods[0].To.After(s.Periods[0].From) {
		t.Errorf("限制應已解除而期間仍在：%+v", s)
	}
	for _, bad := range []string{`[{"target":"projct:p-a"}]`, `[{"target":"project:p-a","from":"昨天"}]`, `{}`,
		`[{"target":"ephemeral-dir"}]`, `[{"target":"ephemeral-dir","places":[{"root":"scratch"}]}]`, `[{"target":"project:p-a","places":[{"root":""}]}]`} {
		c.periods(bad)
		if _, err := OpenAccess(c.runtimeRoot, Context{}); err == nil {
			t.Errorf("%s 應停止存取", bad)
		}
	}
}

// full 讓匯入列出對話的原文。
func (c *commitCase) full() {
	c.Helper()
	c.must(UpdateConfig(c.runtimeRoot, func(config map[string]json.RawMessage) error {
		config[keyPreferences] = json.RawMessage(`{"history_import":"full"}`)
		return nil
	}))
}

// periods 直接寫入受限過的期間，時間固定，才能核對邊界。
func (c *commitCase) periods(value string) {
	c.Helper()
	c.must(UpdateConfig(c.runtimeRoot, func(config map[string]json.RawMessage) error {
		config[keyAccessPeriods] = json.RawMessage(value)
		return nil
	}))
}

// 限制已放寬。對話只匯入受限期間以外的訊息，索引、主題與列出的內容都不含期間內的部分。明確讀取原文時依目前的授權。
func TestLimitedPeriodIsNotImported(t *testing.T) {
	const period = `[{"target":"%s","from":"2026-02-10T00:00:00Z","to":"2026-02-20T00:00:00Z"}]`
	for target, applies := range map[string]bool{"ai:claude": true, "ai:codex": false, "account:claude/other": true, "account:codex/other": true,
		"environment:synthetic": true, "environment:elsewhere": false, "project:p-0000000000000001": true} { // 來源的帳號與工作目錄無法辨識，因此從嚴
		t.Run(target, func(t *testing.T) {
			c := newCommitCase(t)
			c.full()
			title := `{"type":"ai-title","aiTitle":"DURINGTITLE"}` + "\n"
			c.put(title + c.line("user", "2026-02-09", "BEFORE") + c.line("user", "2026-02-10", "DURINGFIRST") + c.line("user", "2026-02-19", "DURINGLAST") + c.line("user", "2026-02-20", "AFTER"))
			c.periods(strings.Replace(period, "%s", target, 1))
			r := c.request()
			r.Here = "synthetic"
			report, err := Import(r)
			c.must(err)
			var listed, kept string
			for _, offer := range report.Candidates {
				listed += offer.Place + offer.Text
			}
			for name, text := range c.files() {
				if strings.Contains(name, "history") {
					kept += text
				}
			}
			kept += c.read(filepath.Join(c.runtimeRoot, importRecordFile))
			if listed == "" || strings.Contains(listed+kept, "DURING") == applies || strings.Contains(kept, "，2 則訊息") != applies {
				t.Errorf("列出：\n%s\n保存：\n%s", listed, kept)
			}
			history, err := ReadHistory(HistoryRequest{RuntimeRoot: c.runtimeRoot, Context: r.Context, Here: r.Here, Item: c.item})
			c.must(err)
			if !strings.Contains(strings.Join(history.Lines, "\n"), "DURINGFIRST") {
				t.Errorf("明確讀取原文應依目前的授權：%v", history.Lines)
			}
		})
	}
}

// 時間不明的訊息、全部在期間內的對話，以及分不出何時寫下的原生記憶都不匯入。
func TestUndatedContentOfALimitedTargetIsNotImported(t *testing.T) {
	c := newCommitCase(t)
	c.full()
	folder := filepath.Join(c.source.Path, "synthetic")
	c.must(os.RemoveAll(c.source.Path))
	chat := func(n int, lines ...string) (id string) {
		id = "00000000-0000-4000-8000-00000000000" + string(rune('0'+n))
		c.write(filepath.Join(folder, id+".jsonl"), strings.Join(lines, ""))
		return id
	}
	undated := strings.Replace(c.line("user", "2026-02-25", "UNDATED"), `"2026-02-25`, `"日期不明 `, 1)
	before, during := chat(1, c.line("user", "2026-02-01", "CHATBEFORE")), chat(2, c.line("user", "2026-02-15", "CHATDURING"))
	cut := chat(5, c.line("user", "2026-02-25", "CHATBROKEN"), "不是 JSON\n") // 沒有讀到的部分可能更早
	after, mixed := chat(3, c.line("user", "2026-02-25", "CHATAFTER")), chat(4, undated, c.line("user", "2026-02-26", "CHATMIXED"))
	snapshot := `{"type":"file-history-snapshot","snapshot":{"timestamp":"2026-02-25T00:00:00Z"}}` + "\n"                                           // 平台寫在開頭，時間在快照內
	started, unknown := chat(6, snapshot, c.line("user", "2026-02-26", "CHATSTARTED")), chat(7, c.line("user", "2026-02-25", "CHATKNOWN"), undated) // 時間不明的在後面
	reversed := chat(8, c.line("user", "2026-02-25", "CHATREVERSED"), `{"type":"progress","timestamp":"2026-02-15T00:00:00Z"}`+"\n")                // 較早的寫在後面
	torn := chat(9, `{"attachment":{"stdout":"x`+"\n", c.line("user", "2026-02-25", "CHATTORN"))                                                    // 最前面有沒寫完的附件
	note := func(name, conversation, day string) {
		head := ""
		if conversation != "" {
			head = "---\noriginSessionId: " + conversation + "\n---\n"
		}
		path := filepath.Join(folder, "memory", name+".md")
		c.write(path, head+"NOTE"+name+"。\n")
		at, err := time.Parse(time.DateOnly, day)
		c.must(err)
		c.must(os.Chtimes(path, at, at))
	}
	want := map[string]bool{"CHATBEFORE": true, "CHATDURING": false, "CHATAFTER": true, "CHATMIXED": true, "UNDATED": false, "CHATSTARTED": true, "CHATKNOWN": true, "CHATREVERSED": true, "CHATTORN": true}
	for name, n := range map[string]struct {
		conversation, day string
		want              bool
	}{
		"OLD": {"", "2026-02-09", true}, "WITHIN": {"", "2026-02-15", false}, "LATER": {"", "2026-02-25", false}, // 沒有標明來源對話
		"FROMBEFORE": {before, "2026-02-09", true}, "FROMBEFOREEDITED": {before, "2026-02-25", false},
		"FROMDURING": {during, "2026-02-15", false}, "FROMDURINGEDITED": {during, "2026-02-25", false},
		"FROMAFTER": {after, "2026-02-25", true}, "FROMMIXED": {mixed, "2026-02-26", false},
		"FROMSTARTED": {started, "2026-02-26", true}, "FROMKNOWN": {unknown, "2026-02-26", false}, "FROMREVERSED": {reversed, "2026-02-26", false},
		"FROMTORN":    {torn, "2026-02-26", false},
		"FROMBROKEN":  {cut, "2026-02-25", false},
		"FROMMISSING": {"00000000-0000-4000-8000-000000000000", "2026-02-25", false},
	} {
		note(name, n.conversation, n.day)
		want["NOTE"+name+"。"] = n.want
	}
	c.must(AllowImportSource(c.runtimeRoot, ImportSource{Format: "claude-memory", Path: c.source.Path}, true))
	list := func() (text string, report *ImportReport) {
		r := c.request()
		r.Kind, r.DryRun = "", true
		report, err := Import(r)
		c.must(err)
		for _, offer := range report.Candidates {
			text += offer.Text + "\n"
		}
		return text, report
	}
	_, all := list()
	refs := map[string]string{} // 限制以前列出的代號
	for _, offer := range all.Candidates {
		for word := range want {
			if strings.Contains(offer.Text, word) {
				refs[word] = offer.Refs[0]
			}
		}
	}
	if len(refs) != len(want) {
		t.Fatalf("沒有限制時應全部列出：%v", refs)
	}
	c.periods(`[{"target":"ai:claude","from":"2026-02-10T00:00:00Z","to":"2026-02-20T00:00:00Z"}]`)
	text, report := list()
	for word, listed := range want {
		if strings.Contains(text, word) != listed {
			t.Errorf("%s 是否列出應為 %v：\n%s", word, listed, text)
		}
	}
	if report.Restricted == 0 || !strings.Contains(strings.Join(report.Gaps, "\n"), "授權受限的期間") {
		t.Errorf("應說明有內容沒有匯入：%+v", report)
	}
	for _, word := range []string{"CHATDURING", "NOTEFROMDURING。"} { // 以先前列出的代號也不能保存
		_, err := DecideImport(ImportDecision{WriteRequest: WriteRequest{RuntimeRoot: c.runtimeRoot, Context: c.request().Context}, Here: c.request().Here, Refs: []string{refs[word]}, Skip: true})
		if err == nil || !strings.Contains(err.Error(), "授權受限期間") {
			t.Errorf("%s：%v", word, err)
		}
	}
}

// 匯出檔的標題沒有時間，由對話與每一則訊息的時間得知是不是期間內取的，不論那一則有沒有匯入。
func TestExportedTitleOfALimitedPeriodIsNotUsed(t *testing.T) {
	const during, after = "2026-02-15T00:00:00Z", "2026-02-25T00:00:00Z"
	seconds := func(at string) int64 { return parseTime(at).Unix() }
	claude := func(created, blank string) any {
		return map[string]any{"uuid": "synthetic", "name": "EXPORTTITLE", "created_at": created, "chat_messages": []any{
			map[string]any{"sender": "human", "created_at": blank, "text": " "}, map[string]any{"sender": "human", "created_at": after, "text": "EXPORTTALK"}}}
	}
	chatgpt := func(created, other string) any {
		node := func(at, text string) any {
			return map[string]any{"message": map[string]any{"author": map[string]any{"role": "user"}, "create_time": seconds(at), "content": map[string]any{"content_type": "text", "parts": []any{text}}}}
		}
		return map[string]any{"conversation_id": "synthetic", "title": "EXPORTTITLE", "create_time": seconds(created), "current_node": "a",
			"mapping": map[string]any{"a": node(after, "EXPORTTALK"), "b": node(other, "另一個分支")}}
	}
	for name, x := range map[string]struct {
		format string
		chat   any
		want   bool
	}{
		"Claude 都在期間以後":     {"claude-export", claude(after, after), true},
		"Claude 對話在期間內建立":   {"claude-export", claude(during, after), false},
		"Claude 訊息在期間內":     {"claude-export", claude(after, during), false},
		"ChatGPT 都在期間以後":    {"chatgpt-export", chatgpt(after, after), true},
		"ChatGPT 對話在期間內建立":  {"chatgpt-export", chatgpt(during, after), false},
		"ChatGPT 另一個分支在期間內": {"chatgpt-export", chatgpt(after, during), false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommitCase(t)
			c.full()
			root := filepath.Join(t.TempDir(), "export")
			data, err := json.Marshal([]any{x.chat})
			c.must(err)
			c.write(filepath.Join(root, "conversations.json"), string(data))
			c.must(AllowImportSource(c.runtimeRoot, ImportSource{Format: x.format, Path: root}, true))
			c.periods(`[{"target":"ai:` + strings.TrimSuffix(x.format, "-export") + `","from":"2026-02-10T00:00:00Z","to":"2026-02-20T00:00:00Z"}]`)
			_, err = Import(c.request())
			c.must(err)
			record := c.read(filepath.Join(c.runtimeRoot, importRecordFile))
			if !strings.Contains(record, "EXPORT") || strings.Contains(record, "EXPORTTITLE") != x.want {
				t.Errorf("使用標題應為 %v：\n%s", x.want, record)
			}
		})
	}
}

// 會留下來的位置只看認定的證據：這裡的專案、登記通到這裡的，以及 Git 紀錄相連的。只有名稱相同的不算，除非另有登記通到這裡。
func TestOnlyEvidenceIsRemembered(t *testing.T) {
	p := Project{ID: "here", links: []location{{Project: "linked"}}, also: []string{"git", "linked", "named"}, maybe: []string{"undecided"}, alsoNamed: []string{"linked", "named"}}
	if got := p.known(); got != "git\nhere\nlinked\nundecided" {
		t.Errorf("認定的專案 %q", got)
	}
	one, two := LimitPeriod{Target: targetEphemeralDir, Places: []location{{Root: "/one"}}}, LimitPeriod{Target: targetEphemeralDir, Places: []location{{Root: "/two"}}}
	if one.key() == two.key() {
		t.Error("不同的隨拋目錄應分開")
	}
}

// 其他程序正在改寫設定時，等待後記下位置，因為之後不一定還有命令能補記。
func TestRememberingAPlaceWaits(t *testing.T) {
	c := newCommitCase(t)
	dir := t.TempDir()
	c.must(UpdateAccessSettings(c.runtimeRoot, true, func(s *AccessSettings) { s.EphemeralDirs = []string{dir} }))
	config := filepath.Join(c.runtimeRoot, configFile)
	open := func() []string {
		a, err := OpenAccess(c.runtimeRoot, Context{Dir: dir, AI: None, Account: None, Project: None, Environment: None})
		c.must(err)
		return a.Gaps
	}
	const gap = "無法記下這個工作目錄"
	unlock, err := Lock(config + ".lock")
	c.must(err)
	if gaps := strings.Join(open(), "\n"); !strings.Contains(gaps, gap) || strings.Contains(c.read(config), keyLimitedPlaces) {
		t.Errorf("一直等不到鎖時應說明而不停止：%s", gaps)
	}
	time.AfterFunc(250*time.Millisecond, unlock)
	if gaps := strings.Join(open(), "\n"); strings.Contains(gaps, gap) || !strings.Contains(c.read(config), keyLimitedPlaces) {
		t.Errorf("鎖釋放後應記下：%s", gaps)
	}
}

// 讀取來源的命令在它需要的那一次鎖中記下位置，被占用時最多等一次（10 秒），記不下來就停止。因授權而拒絕時也相同，並說明記不下來。
func TestRememberingASourceWaitsOnce(t *testing.T) {
	var both sync.WaitGroup
	for name, x := range map[string]struct {
		level  Level
		inside bool // 命令的工作目錄也是受限的位置
	}{"提供原文": {ReadOnly, false}, "因授權而拒絕": {Isolated, false}, "在唯讀的目錄中": {ReadOnly, true}, "在隔離的目錄中": {Isolated, true}} {
		c := newCommitCase(t)
		dir := t.TempDir()
		c.put(strings.Replace(c.line("user", "2026-02-15", "合成"), `"cwd":""`, `"cwd":`+strconv.Quote(dir), 1))
		c.must(UpdateAccessSettings(c.runtimeRoot, true, func(s *AccessSettings) { s.Ephemeral, s.EphemeralDirs = x.level, []string{dir} }))
		r, config, refusing := c.request(), filepath.Join(c.runtimeRoot, configFile), x.level == Isolated
		from := r.Context
		if x.inside {
			from.Dir = dir
		}
		read := func() (locked, refused bool, err error) {
			_, err = ReadHistory(HistoryRequest{RuntimeRoot: r.RuntimeRoot, Context: from, Here: r.Here, Item: c.item})
			var restricted *Restricted
			return errors.Is(err, ErrLocked), errors.As(err, &restricted), err
		}
		unlock, err := Lock(config + ".lock")
		c.must(err)
		both.Go(func() {
			start := time.Now()
			locked, refused, err := read()
			if waited := time.Since(start); !locked || waited > 15*time.Second || refused != refusing {
				t.Errorf("%s 等了 %v：%v", name, waited, err)
			}
			time.AfterFunc(250*time.Millisecond, unlock)
			if locked, refused, err := read(); locked || refused != refusing {
				t.Errorf("%s 鎖釋放後：%v", name, err)
			}
			if !strings.Contains(c.read(config), keyLimitedPlaces) {
				t.Errorf("%s 應記下", name)
			}
		})
	}
	both.Wait()
}

// 匯入的預檢不寫入任何檔案，也不記下讀到的位置。實際匯入時才記下。
func TestPreviewRemembersNoPlace(t *testing.T) {
	c := newCommitCase(t)
	dir := t.TempDir()
	c.put(strings.Replace(c.line("user", "2026-02-15", "合成"), `"cwd":""`, `"cwd":`+strconv.Quote(dir), 1))
	c.must(UpdateAccessSettings(c.runtimeRoot, true, func(s *AccessSettings) { s.EphemeralDirs = []string{dir} }))
	for _, preview := range []bool{true, false} {
		r := c.request()
		r.DryRun = preview
		_, err := Import(r)
		c.must(err)
		if kept := strings.Contains(c.read(filepath.Join(c.runtimeRoot, configFile)), keyLimitedPlaces); kept == preview {
			t.Errorf("預檢 %v 時記下位置為 %v", preview, kept)
		}
	}
}

// 匯入在取得設定的鎖以前就停止時，例如記憶庫的鎖無法使用，仍記下已經認定的位置。
func TestStoppedImportRemembersItsPlaces(t *testing.T) {
	c := newCommitCase(t)
	dir := t.TempDir()
	c.put(strings.Replace(c.line("user", "2026-02-15", "合成"), `"cwd":""`, `"cwd":`+strconv.Quote(dir), 1))
	c.must(UpdateAccessSettings(c.runtimeRoot, true, func(s *AccessSettings) { s.EphemeralDirs = []string{dir} }))
	c.write(filepath.Join(c.source.Path, "x", "00000000-0000-4000-8000-000000000002.jsonl"), strings.Replace(c.line("user", "2026-02-16", "一般"), `"cwd":""`, `"cwd":`+strconv.Quote(t.TempDir()), 1)) // 有內容要寫入
	lock := filepath.Join(c.runtimeRoot, "library.lock")
	if err := os.Remove(lock); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	c.must(os.Mkdir(lock, 0o700))
	if _, err := Import(c.request()); err == nil {
		t.Error("記憶庫的鎖無法使用時應停止")
	}
	if !strings.Contains(c.read(filepath.Join(c.runtimeRoot, configFile)), keyLimitedPlaces) {
		t.Error("應記下位置")
	}
}
