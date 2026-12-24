package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"milktea-munin/environment"
	"milktea-munin/memory"
)

// 由任意的先前狀態與意外開始，檢查一次匯入的結果。序列測試確認改變的過程，這裡確認每一種起點，共 57,600 種。
// 平常執行涵蓋任三個維度所有組合的子集。MUNIN_IMPORT_STATES=all 完整列舉，或以失敗時列出的編號重播一種。
var stateAxes = []struct {
	name   string
	values []string
}{
	{"先前", []string{"沒有匯入過", "U", "P", "F"}},
	{"目前", []string{"U", "P", "F"}},
	{"副本", []string{"單份", "相同", "較舊", "較短而且從頭遮蔽"}},
	{"讀取", []string{"完整", "一行毀損", "檔尾截斷", "變成連結", "來源不見", "另一個來源不見"}},
	{"索引", []string{"不變", "已移除", "人工標題", "人工改日期", "舊版", "版本值不對", "兩筆", "較寬的範圍"}},
	{"紀錄", []string{"不變", "遺失", "金鑰遺失", "第 7 輪的格式", "第 7 輪的格式，標題摘要不同"}},
	{"執行", []string{"使用者", "Keeper", "指定第一個來源", "先列出位置", "強制重算"}},
}

type stateCase [7]int

func stateOf(n int) (c stateCase) {
	for i, axis := range stateAxes {
		c[i], n = n%len(axis.values), n/len(axis.values)
	}
	return c
}

func (c stateCase) number() (n int) {
	for i := len(c) - 1; i >= 0; i-- {
		n = n*len(stateAxes[i].values) + c[i]
	}
	return n
}

func (c stateCase) is(axis, value string) bool {
	for i, a := range stateAxes {
		if at := slices.Index(a.values, value); a.name == axis && at >= 0 {
			return c[i] == at
		}
	}
	panic("沒有這個狀態：" + axis + value)
}

func (c stateCase) String() string {
	var parts []string
	for i, axis := range stateAxes {
		parts = append(parts, axis.name+"="+axis.values[c[i]])
	}
	return strings.Join(parts, "、")
}

// coveringStates 是涵蓋任三個維度所有組合的子集，每次由隨機的候選中選涵蓋最多新組合的一個。
func coveringStates(rng *rand.Rand, total int) (list []int) {
	triples := func(c stateCase) (keys [35]int) {
		n := 0
		for i := range c {
			for j := i + 1; j < len(c); j++ {
				for k := j + 1; k < len(c); k++ {
					keys[n] = (((i*7+j)*7+k)*8+c[i])*64 + c[j]*8 + c[k]
					n++
				}
			}
		}
		return keys
	}
	left := map[int]bool{}
	for n := range total {
		for _, key := range triples(stateOf(n)) {
			left[key] = true
		}
	}
	for len(left) > 0 {
		best, most := 0, 0
		for range 200 {
			n, count := rng.IntN(total), 0
			for _, key := range triples(stateOf(n)) {
				if left[key] {
					count++
				}
			}
			if count > most {
				best, most = n, count
			}
		}
		if most == 0 { // 剩下的很少時直接尋找
			for best = range total {
				if slices.ContainsFunc(sliceOf(triples(stateOf(best))), func(key int) bool { return left[key] }) {
					break
				}
			}
		}
		for _, key := range triples(stateOf(best)) {
			delete(left, key)
		}
		list = append(list, best)
	}
	return list
}

func sliceOf(keys [35]int) []int { return keys[:] }

// stateCopy 是一份副本的內容。gen 分辨先前與目前的文字。
type stateCopy struct {
	gen, state string
	count      int
	marked     bool // 部分遮蔽時，由第一則第二行的私鑰標記開始，而不是第二則的標示詞
	head       bool // 最前面的工具輸出含有私鑰標記，因此整個對話遮蔽
}

func (v stateCopy) word(part string) string { return "Zq" + v.gen + part }

func (v stateCopy) words() (list []string) {
	for _, part := range []string{"aa", "bb", "cc", "dd"}[:v.count] {
		list = append(list, v.word(part))
	}
	return list
}

func (v stateCopy) text(dir string) string {
	first, reply := "先處理 "+v.word("aa"), "好的 "
	if v.marked {
		first += "\n" + pemLine
	} else if v.state == "P" {
		reply = "密碼是什麼 "
	}
	messages := []said{{"user", "2026-02-01", first}, {"assistant", "2026-02-01", reply + v.word("bb")},
		{"user", "2026-02-02", "再看 " + v.word("cc")}, {"user", "2026-02-03", "最後 " + v.word("dd")}}
	text := claudeLines(dir, messages[:v.count]...)
	if v.head {
		return pemLines + text
	}
	if v.state == "F" {
		text += titleLine("資料庫密碼 " + v.word("tt"))
	}
	return text
}

// stateOutcome 是依文件的規則，由讀得到的副本推算的結果，不使用程式的判斷。
type stateOutcome struct {
	state         string
	topic         string
	shown, hidden []string
}

func outcomeOf(copies []stateCopy) (o stateOutcome) {
	if len(copies) == 0 {
		return stateOutcome{state: "?"}
	}
	latest, masked, whole := copies[0], false, false
	for _, v := range copies {
		masked, whole = masked || v.state != "U", whole || v.state == "F"
		if v.count > latest.count {
			latest = v
		}
	}
	for _, v := range copies { // 有遮蔽而內容不同時，無法確認何者較新
		whole = whole || masked && (v.gen != latest.gen || v.state != latest.state)
	}
	switch {
	case whole:
		o.state = "F"
		for _, v := range copies {
			o.hidden = append(append(o.hidden, v.words()...), v.word("tt"))
		}
	case masked:
		o.state, o.topic, o.shown, o.hidden = "P", latest.word("aa"), latest.words()[:1], latest.words()[1:]
	default:
		o.state, o.topic, o.shown = "U", latest.word("aa"), latest.words()
	}
	return o
}

var (
	anyWord    = regexp.MustCompile(`Zq[a-z]{6}`)
	genericDay = regexp.MustCompile(`^(ORCA 管理的 )?Claude Code 對話( 2026-02-\d\d)?`)
	oldRecord  = regexp.MustCompile(`"(seen|indexed)":"[^"]*"`)
)

const (
	humanTitle = "人工標題"
	humanDay   = "Claude Code 對話 2025-12-31" // 使用者寫成和程式相同的格式
)

// stateRun 在自己的目錄執行一種起點，回傳第一個不符之處。
type stateRun struct {
	stateCase
	t             *testing.T
	dir, idA, idB string
	projectA      string
	item          string
	sources       [2]memory.ImportSource
}

func (s *stateRun) fail(format string, args ...any) {
	panic(stateFailure(fmt.Sprintf(format, args...)))
}

type stateFailure string

func (s *stateRun) must(err error) {
	if err != nil {
		s.fail("%v", err)
	}
}

func (s *stateRun) path(parts ...string) string {
	return filepath.Join(append([]string{s.dir}, parts...)...)
}
func (s *stateRun) runtime() string { return s.path(".munin") }
func (s *stateRun) index() string   { return s.path("agents-memory", "history", "2026-02.md") }
func (s *stateRun) record() string  { return s.path(".munin", "import-record.json") }

func (s *stateRun) write(path, text string) {
	s.must(os.MkdirAll(filepath.Dir(path), 0o700))
	s.must(os.WriteFile(path, []byte(text), 0o600))
}

func (s *stateRun) read(path string) string {
	data, err := os.ReadFile(path)
	if !errors.Is(err, os.ErrNotExist) {
		s.must(err)
	}
	return string(data)
}

func (s *stateRun) file(n int) string {
	return filepath.Join(s.sources[n].Path, "x", conversation(1)+".jsonl")
}

func (s *stateRun) context(project string) memory.Context {
	return memory.Context{AI: "claude", Account: memory.None, Project: project, Environment: environment.Current(), Ephemeral: "0"}
}

func (s *stateRun) request() memory.ImportRequest {
	r := memory.ImportRequest{RuntimeRoot: s.runtime(), Here: environment.Current(), Context: s.context(s.idA)}
	switch {
	case s.is("執行", "Keeper"):
		r.Kind, r.Context = memory.ImportChats, s.context(memory.None)
		r.Context.AI = memory.None
	case s.is("執行", "指定第一個來源"):
		r.Sources = []string{s.sources[0].ID()}
	}
	return r
}

// load 執行匯入，並確認預檢不寫入檔案，而且與實際執行一致。
func (s *stateRun) load(r memory.ImportRequest) (*memory.ImportReport, bool) {
	before := snapshot(s.t, s.dir)
	dry := r
	dry.DryRun = true
	check, err := memory.Import(dry)
	s.must(err)
	if !sameFiles(before, snapshot(s.t, s.dir)) {
		s.fail("P3：預檢寫入了檔案")
	}
	report, err := memory.Import(r)
	s.must(err)
	written := !sameFiles(before, snapshot(s.t, s.dir))
	if check.Changed != written {
		s.fail("P3：預檢回報 %v，實際寫入 %v", check.Changed, written)
	}
	return report, written
}

func (s *stateRun) search(project, term string) []memory.Found {
	r, err := memory.ReadMemory(memory.ReadRequest{RuntimeRoot: s.runtime(), Context: s.context(project), Stage: memory.Lookup, Terms: []string{term}, Deep: true, Budget: 1 << 20})
	s.must(err)
	return append(r.Items, r.Omitted...)
}

func (s *stateRun) entries() []memory.Entry {
	return slices.DeleteFunc(memory.ParseDocument([]byte(s.read(s.index()))).Entries(), func(e memory.Entry) bool { return !slices.Contains(e.Sources, s.item) })
}

func (s *stateRun) run() {
	// 第一次匯入。
	shape := func(gen, state string, count int) stateCopy { // 兩份的同一則訊息只有部分行同時遮蔽
		return stateCopy{gen, state, count, s.is("副本", "較短而且從頭遮蔽") && state == "P", false}
	}
	prior := shape("prev", stateAxes[0].values[s.stateCase[0]], 3)
	imported := !s.is("先前", "沒有匯入過")
	second := func(v stateCopy) []stateCopy { // 另一個來源的副本
		switch {
		case s.is("副本", "相同"):
			return []stateCopy{v}
		case s.is("副本", "較舊"):
			return []stateCopy{{gen: "prev", state: "U", count: 2}}
		case s.is("副本", "較短而且從頭遮蔽"):
			return []stateCopy{{v.gen, "F", 2, v.marked, true}}
		}
		return nil
	}
	put := func(v stateCopy) []stateCopy {
		s.write(s.file(0), v.text(s.projectA))
		for _, other := range second(v) {
			s.write(s.file(1), other.text(s.projectA))
		}
		return append([]stateCopy{v}, second(v)...)
	}
	for _, src := range s.sources {
		s.must(os.MkdirAll(filepath.Join(src.Path, "x"), 0o700))
		s.must(memory.AllowImportSource(s.runtime(), src, true))
	}
	was := stateOutcome{state: "?"}
	if imported {
		was = outcomeOf(put(prior))
		_, err := memory.Import(memory.ImportRequest{RuntimeRoot: s.runtime(), Here: environment.Current(), Context: s.context(s.idA)})
		s.must(err)
	}

	// 索引與紀錄在兩次匯入之間改變。沒有匯入過時，索引由另一台設備同步而來。
	index := s.read(s.index())
	if !imported && !s.is("索引", "不變") {
		index = "## Claude Code 對話 2026-02-01\n<!-- munin {\"id\":\"m-00000000000000aa\",\"kind\":\"history\",\"scope\":[\"project:" + s.idA + "\"],\"sources\":[\"" + s.item +
			"\"],\"status\":\"active\",\"index\":2} -->\n- 來源：Claude Code 對話\n- 期間：2026-02-01 至 2026-02-02，3 則訊息\n- 原文：munin memory-history " + s.item + "\n"
	}
	oldTitle := "先處理 " + prior.word("aa")
	switch {
	case s.is("索引", "已移除"):
		index = ""
	case s.is("索引", "人工標題"):
		index = regexp.MustCompile(`(?m)^## .*$`).ReplaceAllString(index, "## "+humanTitle)
	case s.is("索引", "人工改日期"):
		index = regexp.MustCompile(`(?m)^## .*$`).ReplaceAllString(index, "## "+humanDay)
	case s.is("索引", "舊版"), s.is("索引", "版本值不對"):
		mark := map[bool]string{true: "", false: `,"index":1`}[s.is("索引", "舊版")]
		index = strings.Replace(regexp.MustCompile(`(?m)^## .*$`).ReplaceAllString(index, "## "+oldTitle), `,"index":2`, mark, 1)
	case s.is("索引", "兩筆"):
		index += "\n" + entryID.ReplaceAllString(index, "m-00000000000000bb")
	case s.is("索引", "較寬的範圍"):
		index = regexp.MustCompile(`"scope":\[[^\]]*\]`).ReplaceAllString(index, `"scope":["global"]`)
	}
	if index != "" || imported {
		s.write(s.index(), index)
	}
	existing := len(s.entries())
	recorded, legacy := imported, false
	switch {
	case !imported || s.is("紀錄", "不變"):
	case s.is("紀錄", "遺失"):
		recorded = false
		s.must(os.Remove(s.record()))
	case s.is("紀錄", "金鑰遺失"):
		s.must(os.Remove(s.path(".munin", "import-key")))
	default:
		legacy = true
		title := oldTitle
		if s.is("紀錄", "第 7 輪的格式，標題摘要不同") {
			title = "後來的標題"
		}
		fields := append(oldRecord.FindAllString(s.read(s.record()), -1), `"stamp":"0000000000000000"`, `"title":"`+titleHash(title)+`"`)
		s.write(s.record(), `{"`+s.item+`":{`+strings.Join(fields, ",")+"}}\n")
	}
	exact := recorded && !legacy // 有方案乙的紀錄

	// 目前的來源。
	available := put(shape("newx", stateAxes[1].values[s.stateCase[1]], 4))
	unknown := false
	from := []bool{exact, exact && !s.is("副本", "單份")} // 先前提供過副本的來源
	switch {
	case s.is("讀取", "一行毀損"):
		unknown = true
		s.write(s.file(0), s.read(s.file(0))+"{毀損\n")
	case s.is("讀取", "檔尾截斷"):
		unknown = true
		s.write(s.file(0), s.read(s.file(0))+`{"type":"ai-title","aiTitle":"一`)
	case s.is("讀取", "變成連結"):
		unknown, available = true, available[1:]
		s.must(os.Rename(s.file(0), s.path("elsewhere")))
		s.must(os.Symlink(s.path("elsewhere"), s.file(0)))
	case s.is("讀取", "來源不見"):
		unknown, available = from[0] || legacy, available[1:]
		s.must(os.RemoveAll(s.sources[0].Path))
	case s.is("讀取", "另一個來源不見"):
		unknown, available = from[1] || legacy, available[:1]
		s.must(os.RemoveAll(s.sources[1].Path))
	}
	now := outcomeOf(available)
	// 只指定已不存在的來源時，由另一個來源提供的對話不處理。
	untouched := s.is("執行", "指定第一個來源") && s.is("讀取", "來源不見") && len(available) > 0
	absent := len(available) == 0 && !unknown // 沒有任何副本，也沒有紀錄
	complete := !unknown && !untouched && !absent

	// 執行一次，再確認重跑不再改變。
	texts := map[string]string{}
	if s.is("執行", "先列出位置") {
		before := snapshot(s.t, s.dir)
		r := s.request()
		r.Locate = true
		report, err := memory.Import(r)
		s.must(err)
		if texts["位置"] = fmt.Sprintf("%+v", report); !sameFiles(before, snapshot(s.t, s.dir)) {
			s.fail("P3：列出位置時寫入了檔案")
		}
	}
	report, _ := s.load(s.request())
	texts["匯入"] = fmt.Sprintf("%+v", report)
	if _, written := s.load(s.request()); written {
		s.fail("P3：來源沒有改變，重跑仍改寫檔案")
	}
	if s.is("執行", "強制重算") && s.read(s.record()) != "" {
		before := comparable(snapshot(s.t, s.dir))
		var record map[string]map[string]any
		s.must(json.Unmarshal([]byte(s.read(s.record())), &record))
		if done := record[s.item]["done"]; done != nil {
			delete(record[s.item], "done")
			s.write(s.record(), jsonLine(record))
			_, err := memory.Import(s.request())
			s.must(err)
			if after := comparable(snapshot(s.t, s.dir)); !sameFiles(before, after) {
				s.fail("P4：強制重算的結果不同：\n%s\n%s", before[".munin/import-record.json"], after[".munin/import-record.json"])
			}
		}
	}

	// 預期的主題與能否顯示使用者的標題。
	open := exact && was.state == "U"
	topic, titled := "", true
	switch {
	case complete:
		topic, titled = now.topic, now.state == "U"
	case unknown && !untouched:
		if open = open && (now.state == "U" || now.state == "?"); open {
			topic = was.topic
		}
		titled = open
	default: // 沒有處理，維持先前的結果
		if exact {
			topic = was.topic
		}
		titled = !recorded || open
	}
	if got := len(report.Unfinished) > 0; got != (unknown && !untouched) {
		s.fail("P5：未完成 %v，實際 %+v", unknown, report.Unfinished)
	}

	// 目前判定遮蔽的內容，以及已不在來源中的內容，都不能由任何輸出取得。
	history, err := memory.ReadHistory(memory.HistoryRequest{RuntimeRoot: s.runtime(), Context: s.context(s.idA), Here: environment.Current(), Item: s.item})
	if unknown || absent {
		if err == nil {
			s.fail("P5：沒有完整讀取時提供了原文：%v", history.Lines)
		}
	} else {
		s.must(err)
		texts["原文"] = strings.Join(history.Lines, "\n")
		for _, word := range now.shown {
			if !strings.Contains(texts["原文"], word) {
				s.fail("P2：原文沒有提供 %s：\n%s", word, texts["原文"])
			}
		}
	}
	for where, text := range texts {
		for _, word := range anyWord.FindAllString(text, -1) {
			if slices.Contains(now.hidden, word) || where != "原文" {
				s.fail("P1：%s 含有 %s：\n%s", where, word, text)
			}
		}
	}
	var record map[string]struct{ Topic string }
	if text := s.read(s.record()); text != "" {
		s.must(json.Unmarshal([]byte(text), &record))
	}
	if got := anyWord.FindString(record[s.item].Topic); got != topic {
		s.fail("P1、P2：紀錄的主題是 %q，應為 %q", got, topic)
	}
	for _, v := range []stateCopy{{gen: "prev", count: 3}, {gen: "newx", count: 4}} {
		for _, word := range append(v.words(), v.word("tt")) {
			if found := s.search(s.idA, word); (word == topic && (existing > 0 || complete) && !(titled && s.is("索引", "人工標題"))) != (len(found) > 0) {
				s.fail("P1、P2：以 %s 搜尋得到 %d 筆，主題應為 %q", word, len(found), topic)
			}
		}
	}

	// 索引：不含取自對話的文字，識別、使用者的標題與範圍都保留。
	entries := s.entries()
	want := existing
	if existing == 0 && complete {
		want = 1 // 內容比上次多，移除過的也重建
	}
	if len(entries) != want {
		s.fail("P2：應有 %d 筆索引，實際 %d 筆", want, len(entries))
	}
	// 舊版的標題無法證明是誰寫的，因此留在檔案，不提供也不標記。摘要相同而且對話確實有未提供的內容時才移除。
	unsure := (s.is("索引", "舊版") || s.is("索引", "版本值不對")) && existing > 0 && !(legacy && s.is("紀錄", "第 7 輪的格式") && complete && now.state != "U")
	limited := !s.is("索引", "較寬的範圍") || (exact || len(available) > 0) && !untouched
	for _, e := range entries {
		switch {
		case s.is("索引", "人工標題") && existing > 0:
			if e.Title != humanTitle {
				s.fail("人工標題變成 %q", e.Title)
			}
		case s.is("索引", "人工改日期") && existing > 0:
			if e.Title != humanDay {
				s.fail("人工標題變成 %q", e.Title)
			}
		case unsure:
			if e.Title != oldTitle || !slices.Contains(report.Unsure, e.ID) || strings.Contains(s.read(s.index()), `"index":2`) {
				s.fail("無法確認的舊版標題應保留並列出：%q %v\n%s", e.Title, report.Unsure, s.read(s.index()))
			}
		default:
			if m := genericDay.FindString(e.Title); m != e.Title {
				s.fail("P1：索引的標題是 %q", e.Title)
			}
		}
		if anyWord.MatchString(e.Body) {
			s.fail("P1：索引含有取自對話的文字：%s", e.Body)
		}
		if limited && !slices.Contains(e.Scope, "project:"+s.idA) {
			s.fail("範圍變成 %v", e.Scope)
		}
	}
	found := s.search(s.idA, s.item)
	if len(found) != want {
		s.fail("P2：以識別搜尋得到 %d 筆，應為 %d 筆", len(found), want)
	}
	for _, e := range found {
		if s.is("索引", "人工標題") && existing > 0 && titled {
			if e.Title != humanTitle {
				s.fail("應顯示使用者的標題：%q", e.Title)
			}
		} else if strings.Contains(e.Title, humanTitle) || !genericDay.MatchString(e.Title) || anyWord.FindString(e.Title) != topic {
			s.fail("P1、P2：顯示的標題是 %q，主題應為 %q", e.Title, topic)
		}
	}
	if s.is("索引", "人工標題") && existing > 0 && len(s.search(s.idA, humanTitle)) > 0 != titled {
		s.fail("以使用者的標題搜尋，應找到 %v", titled)
	}
	if limited || exact { // 其他專案的對話不能由較寬的舊索引得知
		if found := s.search(s.idB, s.item); len(found) > 0 {
			s.fail("範圍：其他專案找到 %q", found[0].Title)
		}
	}
}

func TestEveryStartingStateIsHandled(t *testing.T) {
	f := newImport(t)
	home := snapshot(t, f.path())
	total := 1
	for _, axis := range stateAxes {
		total *= len(axis.values)
	}
	var list []int
	switch text := os.Getenv("MUNIN_IMPORT_STATES"); text {
	case "":
		list = coveringStates(rand.New(rand.NewPCG(seedOf(t), 0)), total)
	case "all":
		for n := range total {
			list = append(list, n)
		}
	default:
		n, err := strconv.Atoi(text)
		if err != nil || n < 0 || n >= total {
			t.Fatalf("編號須為 0 至 %d", total-1)
		}
		list = []int{n}
	}
	root := t.TempDir()
	var wait sync.WaitGroup
	var lock sync.Mutex
	failed, next := map[string][]int{}, make(chan int)
	for range runtime.GOMAXPROCS(0) {
		wait.Go(func() {
			for n := range next {
				s := &stateRun{stateCase: stateOf(n), t: t, dir: filepath.Join(root, fmt.Sprint(n)), idA: f.idA, idB: f.idB, item: chatItem("claude", conversation(1))}
				s.projectA = f.a // 專案由登記辨識，所有起點共用
				s.sources = [2]memory.ImportSource{{Format: "claude-sessions", Path: s.path("one")}, {Format: "orca-claude", Path: s.path("two")}}
				problem := func() (problem any) {
					defer func() { problem = recover() }()
					for name, content := range home {
						if strings.HasPrefix(name, ".munin/") || strings.HasPrefix(name, "agents-memory/") {
							if strings.HasSuffix(name, "/") {
								s.must(os.MkdirAll(s.path(name), 0o700))
							} else {
								s.write(s.path(name), content)
							}
						}
					}
					s.must(memory.UpdateConfig(s.runtime(), func(config map[string]json.RawMessage) (err error) {
						config["data_root"], err = json.Marshal(s.path("agents-memory"))
						return err
					}))
					s.run()
					return nil
				}()
				if _, ours := problem.(stateFailure); problem != nil && !ours {
					panic(problem)
				}
				if problem != nil {
					lock.Lock()
					kind, _, _ := strings.Cut(fmt.Sprint(problem), "\n")
					kind = anyWord.ReplaceAllString(kind, "Zq")
					if failed[kind] = append(failed[kind], n); len(failed[kind]) == 1 {
						t.Errorf("MUNIN_IMPORT_STATES=%d（%v）\n%v", n, s.stateCase, problem)
					}
					lock.Unlock()
				}
				os.RemoveAll(s.dir)
			}
		})
	}
	for _, n := range list {
		next <- n
	}
	close(next)
	wait.Wait()
	for kind, cases := range failed {
		t.Logf("%d 種：%s，例如 %v", len(cases), kind, cases[:min(5, len(cases))])
	}
	t.Logf("執行 %d 種，共 %d 種，seed %d", len(list), total, seedOf(t))
}

// titleHash 是第 7 輪紀錄中的標題摘要。
func titleHash(title string) string {
	sum := sha256.Sum256([]byte(title))
	return hex.EncodeToString(sum[:8])
}
