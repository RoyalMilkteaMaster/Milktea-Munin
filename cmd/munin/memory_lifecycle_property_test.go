package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 這份檔案以固定種子產生操作序列，驗證封存、遺忘、復原與徹底刪除在每一步都成立的性質。
//
// 預期結果由操作歷史推導：life 自行記錄每一行由誰寫入、在哪一筆、是否隔離中，
// 只透過命令操作，並自行解析檔案、復原紀錄與計算版本，不使用正式的解析器與歸屬判定。
//   - P1 遺忘後，Munin 寫入的進度與其衍生內容停止供應。
//   - P2 使用者寫的行、順序、縮排與次數不變，沒有要處理的條目逐位元組不變。
//   - P3 期間沒有變動時復原後整個記憶庫逐位元組相同，有變動時雙方內容都在。
//   - P4 沒有追加的內容不取得歸屬，更正與採用候選後仍維持正確的歸屬。
//   - P5 預覽不變更資料，實際清除與預覽相同，範圍改變後舊代碼無效。
//   - P7 歸屬資訊不能跨條目比對，內容移除後不留下。
//
// 歸屬方式尚待使用者決定，模型依目前的暫行規則：正文恰有一行與寫入時相同才算 Munin 寫的。
// 手動刪除後又寫回同一行，以及手動改標題，現在無法分辨，不在操作之內。
//
// 單一種子重現：go test ./cmd/munin -run 'TestLifecycleKeepsItsPromises/seed=7$'。
// 更多種子：MUNIN_LIFE_SEEDS=2000 go test ./cmd/munin -run TestLifecycleKeepsItsPromises。
const (
	lifeSeeds = 80
	lifeSteps = 24
)

var lifeTexts = []string{"已完成", "進行中", "完成 API ✓ 第二階段"}

func TestLifecycleKeepsItsPromises(t *testing.T) {
	seeds := lifeSeeds
	if n, err := strconv.Atoi(os.Getenv("MUNIN_LIFE_SEEDS")); err == nil {
		seeds = n
	}
	for seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			checkLife(t, lifeOps(rand.New(rand.NewSource(int64(seed)))))
		})
	}
}

// 任意兩種操作相鄰時也都成立。之前先備妥摘要、候選與隔離中的內容，每種操作才有對象。
func TestLifecycleKeepsItsPromisesForEveryPair(t *testing.T) {
	for i, first := range lifeKinds {
		for j, second := range lifeKinds {
			t.Run(first.name+"/"+second.name, func(t *testing.T) {
				spare := lifeKind("封存切換")
				if first.name == "復原" && second.name == "復原" { // 多備一批
					spare = lifeKind("遺忘")
				}
				for try := range 40 { // 選到沒有適用對象的參數時換一組，兩種操作都須實際執行
					r := rand.New(rand.NewSource(int64(try*1000 + i*len(lifeKinds) + j)))
					var ops []lifeOp
					for _, kind := range []int{0, 0, lifeKind("保存摘要"), lifeKind("建立候選"), spare, 0, lifeKind("遺忘"), i, j,
						lifeKind("遺忘概覽"), lifeKind("復原"), lifeKind("徹底刪除概覽")} {
						ops = append(ops, lifeOp{kind, r.Intn(1 << 16), r.Intn(1 << 16), r.Intn(1<<15)*2 + 1}) // 遺忘後留在隔離中
					}
					trail := checkLife(t, ops)
					if t.Failed() || strings.HasPrefix(trail[7]+" ", first.name+" ") && strings.HasPrefix(trail[8]+" ", second.name+" ") {
						return
					}
				}
				t.Errorf("沒有照指定執行：%s／%s", first.name, second.name)
			})
		}
	}
}

// checkLife 執行一條序列，失敗時縮減成最小的操作序列。
func checkLife(t *testing.T, ops []lifeOp) []string {
	w, failed := playLife(t, ops)
	if failed == nil {
		return w.trail
	}
	for fewest := 0; fewest != len(ops); { // 重複拿掉不影響失敗的操作，直到不能再少
		fewest = len(ops)
		for i := len(ops) - 1; i >= 0; i-- {
			fewer := slices.Delete(slices.Clone(ops), i, i+1)
			if other, again := playLife(t, fewer); again != nil && again.rule == failed.rule {
				ops, w, failed = fewer, other, again
			}
		}
	}
	t.Errorf("%s 違反 %s：%s\n最小操作序列：\n  %s\n最後一步的檔案差異：\n%s", t.Name(), failed.rule, failed.text, strings.Join(w.trail, "\n  "), w.diff())
	return w.trail
}

type lifeOp struct {
	kind    int
	a, b, c int
}

var lifeKinds = []struct {
	name   string
	weight int
	play   func(w *life, a, b, c int) bool // 沒有適用的對象時為 false
}{
	{"更新進度", 7, (*life).progress},
	{"保存摘要", 4, (*life).note},
	{"保存偏好", 1, (*life).preference},
	{"更正", 5, (*life).correct},
	{"建立候選", 3, (*life).propose},
	{"決定候選", 3, (*life).decide},
	{"手動修改", 9, (*life).hand},
	{"封存切換", 2, (*life).archive},
	{"遺忘", 5, (*life).forget},
	{"遺忘概覽", 5, (*life).forgetOverview},
	{"復原", 6, (*life).restore},
	{"徹底刪除", 2, (*life).purge},
	{"徹底刪除概覽", 2, (*life).purgeOverview},
	{"重新匯入", 1, (*life).reimport},
	{"撤回授權", 1, (*life).restricted},
	{"概覽移到本機限定", 1, (*life).local},
	{"隔天", 1, (*life).nextDay},
	{"期滿", 1, (*life).expire},
}

func lifeKind(name string) int {
	for i, k := range lifeKinds {
		if k.name == name {
			return i
		}
	}
	panic("沒有操作 " + name)
}

func lifeOps(r *rand.Rand) (ops []lifeOp) {
	total := 0
	for _, k := range lifeKinds {
		total += k.weight
	}
	for i := range lifeSteps {
		op := lifeOp{0, r.Intn(1 << 16), r.Intn(1 << 16), r.Intn(1 << 16)}
		for n := r.Intn(total); n >= lifeKinds[op.kind].weight; op.kind++ {
			n -= lifeKinds[op.kind].weight
		}
		switch i { // 每條序列都有兩次遺忘與復原的週期，最後徹底刪除
		case 0:
			op.kind = lifeKind("更新進度")
		case lifeSteps / 3, 2 * lifeSteps / 3:
			op.kind = lifeKind("遺忘概覽")
		case lifeSteps/3 + 3, 2*lifeSteps/3 + 3:
			op.kind = lifeKind("復原")
		case lifeSteps - 1:
			op.kind = lifeKind("徹底刪除概覽")
		}
		ops = append(ops, op)
	}
	return ops
}

// lifeFailure 是一次違反性質。序列以 panic 中止，縮減時才能重跑。
type lifeFailure struct{ rule, text string }

func playLife(t *testing.T, ops []lifeOp) (w *life, failed *lifeFailure) {
	w = newLife(t)
	defer func() {
		switch r := recover().(type) {
		case nil:
		case lifeFailure:
			failed = &r
		default:
			failed = &lifeFailure{"P6", fmt.Sprintf("panic：%v\n%s", r, debug.Stack())}
		}
	}()
	for _, op := range ops {
		w.before = w.files()
		w.trail = append(w.trail, lifeKinds[op.kind].name)
		if !lifeKinds[op.kind].play(w, op.a, op.b, op.c) { // 沒有適用的對象，改為更新進度
			w.trail[len(w.trail)-1] = lifeKinds[0].name
			w.progress(op.a, op.b, op.c)
		}
		w.always()
	}
	if w.shared != "" {
		return w, &lifeFailure{"P7", w.shared}
	}
	return w, nil
}

// lifeLine 是正文的一行。own 是由實際追加觀察到的 Munin 進度，unsure 是手動修改後已分不出是誰寫的。
// seq 是這一行每次出現的識別，文字相同的另一行與另一次寫入都不同。
type lifeLine struct {
	text        string
	own, unsure bool
	seq         int
}

var lifeSeq int

// number 為新出現的各行編號。
func number(lines []lifeLine) []lifeLine {
	for i := range lines {
		if lines[i].seq == 0 {
			lifeSeq++
			lines[i].seq = lifeSeq
		}
	}
	return lines
}

type lifeEntry struct {
	id, path, kind, project, status, replaces, title string
	raw                                              string
	lines                                            []lifeLine
	lost                                             map[string]bool // 手動改掉、Munin 還沒有再寫入這一筆以前的進度行
	source                                           bool            // 來自唯一的匯入來源
	fields                                           bool            // 註解有 project-update 不會寫入的來源或欄位
}

func (e *lifeEntry) clone() *lifeEntry {
	c := *e
	c.lines, c.lost = slices.Clone(e.lines), maps.Clone(e.lost)
	return &c
}

type lifeCut struct {
	from string
	line string
	seq  int
	home *lifeEntry // 移出以前的條目
	left string     // 移出以後的原文
}

// lifeBatch 是一次遺忘。entries 的第一筆是遺忘的對象。
type lifeBatch struct {
	id            string
	at            time.Time
	entries       []*lifeEntry
	cuts          []lifeCut
	unsure        bool // 有分不出歸屬的行，實作可以保留或移出
	before, after map[string]string
	model         []*lifeEntry // 遺忘前的條目，之後的清除影響到這一批時為 nil
	beside        []string     // 曾與遺忘的對象同時使用的同名條目
}

type life struct {
	t       *testing.T
	f       importFixture
	at      time.Time
	entries []*lifeEntry
	batches []*lifeBatch
	written map[string]string // 各檔案的手寫段落
	serial  int
	trail   []string
	before  map[string]string // 這一步以前的檔案
	shared  string            // 違反 P7，留到最後才回報，不遮住其他失敗
	barred  bool              // 來源的內容已徹底刪除或期滿，之後一直排除
	expired string            // 最近一次期滿的遺忘
}

func newLife(t *testing.T) *life {
	f, target := chatDecision(t)
	w := &life{t: t, f: f, at: time.Date(2026, 3, 2, 9, 0, 0, 0, time.Local), written: map[string]string{}}
	now = func() time.Time { return w.at }
	t.Cleanup(func() { now = time.Now })
	sections, hand := w.sections()
	w.written = hand
	for _, id := range slices.Sorted(maps.Keys(sections)) {
		e := w.adopt(sections[id])
		e.source = id == target[1] || e.kind == "history"
		w.entries = append(w.entries, e)
	}
	slices.SortStableFunc(w.entries, func(a, b *lifeEntry) int { return strings.Compare(a.kind+a.path, b.kind+b.path) })
	return w
}

func (w *life) fail(rule, format string, args ...any) {
	panic(lifeFailure{rule, fmt.Sprintf(format, args...)})
}

func (w *life) did(format string, args ...any) {
	w.trail[len(w.trail)-1] += " " + fmt.Sprintf(format, args...)
}

func (w *life) run(args ...string) (int, string) {
	var out bytes.Buffer
	code := run(args, &out, &out)
	return code, out.String()
}

func (w *life) must(want int, args ...string) string {
	code, out := w.run(args...)
	if code != want {
		w.fail("既有行為", "munin %q 結束碼 %d，預期 %d\n%s", args, code, want, out)
	}
	return out
}

func (w *life) files() map[string]string {
	files := snapshot(w.t, w.f.library)
	maps.DeleteFunc(files, func(name, _ string) bool { return strings.HasSuffix(name, "/") }) // 只比較檔案
	return files
}

func (w *life) quarantine() string {
	data, _ := os.ReadFile(forgottenFile(w.f.library))
	return string(data)
}

func (w *life) diff() string {
	var out strings.Builder
	after := w.files()
	for _, name := range slices.Sorted(maps.Keys(maps.Collect(func(yield func(string, bool) bool) {
		for _, files := range []map[string]string{w.before, after} {
			for name := range files {
				if !yield(name, true) {
					return
				}
			}
		}
	}))) {
		if w.before[name] != after[name] {
			fmt.Fprintf(&out, "--- %s\n前：\n%s\n後：\n%s\n", name, w.before[name], after[name])
		}
	}
	return out.String()
}

// sameFiles 比較整個記憶庫的檔案清單與原始位元組。
func (w *life) sameFiles(rule, when string, want map[string]string) {
	if got := w.files(); !maps.Equal(want, got) {
		for name := range maps.Keys(want) {
			if want[name] != got[name] {
				w.fail(rule, "%s：%s 應為\n%q\n實際\n%q", when, name, want[name], got[name])
			}
		}
		w.fail(rule, "%s：檔案清單應為 %v，實際 %v", when, names(want), names(got))
	}
}

// lifeSection 是檔案中的一筆條目，由測試自行解析。
type lifeSection struct {
	id, path, title, comment, body, raw string
	fields                              map[string]json.RawMessage
}

var (
	lifeHeading = regexp.MustCompile(`(?m)^##(?:[ \t]|\r*$)`)
	lifeComment = regexp.MustCompile(`^\s*<!-- munin (.*) -->\s*$`)
)

// textLines 是正文的各行，不含前後的空白行。
func textLines(body string) []string {
	empty := func(line string) bool { return strings.Trim(line, " \t\r") == "" }
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	for len(lines) > 1 && empty(lines[0]) {
		lines = lines[1:]
	}
	for len(lines) > 1 && empty(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	if empty(lines[0]) {
		return []string{""}
	}
	return lines
}

func (s lifeSection) text(key string) (value string) {
	_ = json.Unmarshal(s.fields[key], &value)
	return value
}

// marks 是註解中不屬於既有格式與使用者自訂欄位的值，也就是歸屬資訊。
func (s lifeSection) marks() (found []string) {
	var walk func(value any)
	walk = func(value any) {
		switch v := value.(type) {
		case []any:
			for _, x := range v {
				walk(x)
			}
		case map[string]any:
			for _, x := range v {
				walk(x)
			}
		default:
			found = append(found, fmt.Sprint(v))
		}
	}
	known := []string{"id", "kind", "scope", "sources", "status", "level", "reason", "time", "exceptions", "replaces"}
	known = append(known, lifeCustom...)
	for _, key := range slices.Sorted(maps.Keys(s.fields)) {
		if !slices.Contains(known, key) {
			var value any
			_ = json.Unmarshal(s.fields[key], &value)
			walk(value)
		}
	}
	return found
}

// lifeCustom 是使用者的自訂欄位。任何文字都是合法的欄名，包含空字串。
var lifeCustom = []string{"custom", "note", "", " ", strings.Repeat("長", 300)}

// lifeName 是註解中的已知欄位。
var lifeName = regexp.MustCompile(`"(?:id|kind|scope|sources|status|level|reason|time|exceptions|replaces|progress_marks)"\s*:`)

func parseSections(path, text string) (entries []lifeSection, hand string) {
	text = strings.TrimPrefix(text, "\ufeff")
	starts := lifeHeading.FindAllStringIndex(text, -1)
	if len(starts) == 0 {
		return nil, text
	}
	hand = text[:starts[0][0]]
	for i, at := range starts {
		end := len(text)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		s := lifeSection{path: path, raw: text[at[0]:end]}
		rest := s.raw
		for first := true; rest != ""; first = false {
			line, after, _ := strings.Cut(rest, "\n")
			rest = after
			if first {
				s.title = strings.TrimSpace(line[2:])
				continue
			}
			if m := lifeComment.FindStringSubmatch(line); m != nil {
				if json.Unmarshal([]byte(m[1]), &s.fields) == nil {
					for name, value := range s.fields {
						if lower := strings.ToLower(name); lower != name && lifeName.MatchString(`"`+lower+`":`) { // 已知欄位不分大小寫
							delete(s.fields, name)
							s.fields[lower] = value
						}
					}
					s.comment, s.body, s.id = m[1], rest, s.text("id")
				}
			}
			if strings.TrimSpace(line) != "" {
				break
			}
		}
		if s.id == "" {
			hand += s.raw
			continue
		}
		entries = append(entries, s)
	}
	return entries, hand
}

func (w *life) sections() (entries map[string]lifeSection, hand map[string]string) {
	entries, hand = map[string]lifeSection{}, map[string]string{}
	files := w.files()
	for _, path := range names(files) {
		if !strings.HasSuffix(path, ".md") {
			continue
		}
		found, own := parseSections(path, files[path])
		for _, s := range found {
			if other, twice := entries[s.id]; twice {
				w.fail("P2", "識別 %s 重複：%s、%s", s.id, other.path, path)
			}
			entries[s.id] = s
		}
		if own = strings.TrimRight(own, "\r\n"); own != "" {
			hand[path] = own
		}
	}
	return entries, hand
}

func (w *life) adopt(s lifeSection) *lifeEntry {
	e := &lifeEntry{id: s.id, kind: strings.ToLower(s.text("kind")), replaces: s.text("replaces"), lost: map[string]bool{}}
	var scope []string
	_ = json.Unmarshal(s.fields["scope"], &scope)
	for _, tag := range scope {
		if id, ok := strings.CutPrefix(tag, "project:"); ok {
			e.project = id
		}
	}
	for _, line := range textLines(s.body) {
		e.lines = append(e.lines, lifeLine{text: line})
	}
	number(e.lines)
	e.see(s)
	return e
}

func (e *lifeEntry) see(s lifeSection) {
	e.path, e.raw, e.status, e.title = s.path, s.raw, s.text("status"), s.title
}

func (e *lifeEntry) texts() (lines []string) {
	for _, l := range e.lines {
		lines = append(lines, l.text)
	}
	return lines
}

func (e *lifeEntry) count(text string) (n int, own, unsure bool) {
	for _, l := range e.lines {
		if l.text == text {
			n, own, unsure = n+1, own || l.own, unsure || l.unsure
		}
	}
	return n, own, unsure
}

func (e *lifeEntry) version() string {
	lines := strings.Split(strings.ReplaceAll(e.raw, "\r\n", "\n"), "\n")
	for strings.Trim(lines[len(lines)-1], " \t\r") == "" {
		lines = lines[:len(lines)-1]
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

func (e *lifeEntry) name() string { return e.kind + "「" + e.title + "」" }

// rewritten 是 Munin 以 texts 改寫正文之後各行的歸屬。原本由 Munin 追加的一行仍恰有一行時維持，其餘是使用者寫的。
func (e *lifeEntry) rewritten(texts []string) (lines []lifeLine) {
	old := slices.Clone(e.lines)
	for _, text := range texts {
		had, own, unsure := e.count(text)
		now := len(slices.DeleteFunc(slices.Clone(texts), func(s string) bool { return s != text }))
		l := lifeLine{text: text, own: own}
		if i := slices.IndexFunc(old, func(l lifeLine) bool { return l.text == text }); i >= 0 { // 依出現的順序對應
			l.seq = old[i].seq
			old = slices.Delete(old, i, i+1)
		}
		if own && (had > 1 || now > 1) || unsure || e.lost[text] {
			l.own, l.unsure = false, true
		}
		lines = append(lines, l)
	}
	return number(lines)
}

// automatic 表示 e 仍是自動的摘要：每一行都由 Munin 寫入，也沒有它不會寫入的來源或欄位。
// sure 為否時，手動修改使目前的規則可能有不同的結果。
func (e *lifeEntry) automatic() (automatic, sure bool) {
	if e.fields || slices.ContainsFunc(e.lines, func(l lifeLine) bool { return !l.own && !l.unsure }) {
		return false, true
	}
	return true, len(e.lost) == 0 && !slices.ContainsFunc(e.lines, func(l lifeLine) bool { return l.unsure })
}

// clashes 表示更正 e 以後，同一天有兩份使用者的同名摘要，須另取標題。更正過的都是使用者的。
// 標題沒有改變，原本也不含 Munin 的行時，兩份早就並存，仍可以更正。
func (w *life) clashes(e *lifeEntry, title string) (clash, sure bool) {
	own := slices.ContainsFunc(e.lines, func(l lifeLine) bool { return l.own })
	doubt := len(e.lost) > 0 || slices.ContainsFunc(e.lines, func(l lifeLine) bool { return l.unsure })
	sure = true
	for _, x := range w.entries {
		if x == e || !usable(x) || x.title != title || filepath.Base(x.path) != filepath.Base(e.path) {
			continue
		}
		automatic, known := x.automatic()
		if !known || title == e.title && !own && doubt {
			sure = false
		} else if !automatic && (title != e.title || own) {
			return true, true
		}
	}
	return false, sure
}

// amend 執行一次更正或採用。應拒絕時確認沒有變更並回傳否。
func (w *life) amend(e *lifeEntry, title string, args ...string) bool {
	clash, sure := w.clashes(e, title)
	code, out := w.run(args...)
	if code != exitOK && code != exitUsage || sure && clash != (code == exitUsage) {
		w.fail("既有行為", "munin %q 結束碼 %d，應拒絕 %v（確定 %v）\n%s", args, code, clash, sure, out)
	}
	if code == exitOK {
		return true
	}
	if !strings.Contains(out, "使用不同標題") {
		w.fail("既有行為", "拒絕時應提示另取標題：\n%s", out)
	}
	w.did("（同名而拒絕）")
	w.unchanged("P2", "被拒絕的更正")
	return false
}

func (w *life) byID(id string) *lifeEntry {
	for _, e := range w.entries {
		if e.id == id {
			return e
		}
	}
	return nil
}

func (w *life) pick(n int, match func(e *lifeEntry) bool) *lifeEntry {
	found := slices.DeleteFunc(slices.Clone(w.entries), func(e *lifeEntry) bool { return !match(e) })
	if len(found) == 0 {
		return nil
	}
	return found[n%len(found)]
}

func (w *life) overview(project string) *lifeEntry {
	return w.pick(0, func(e *lifeEntry) bool { return e.kind == "overview" && e.project == project })
}

func (e *lifeEntry) progressLine() string {
	for _, l := range e.lines {
		if value, ok := strings.CutPrefix(l.text, "- 進度："); ok {
			return "- " + value
		}
	}
	return ""
}

// settle 讀取這一步之後的記憶庫並更新紀錄。gone 必須消失，changed 可以改變並由函式核對，
// fresh 接受新出現的條目，其他條目與手寫段落都必須逐位元組不變。
func (w *life) settle(gone []string, changed map[string]func(e *lifeEntry, s lifeSection), fresh func(s lifeSection) *lifeEntry) {
	found, hand := w.sections()
	if !maps.Equal(hand, w.written) {
		w.fail("P2", "手寫段落改變：\n前 %q\n後 %q", w.written, hand)
	}
	var kept []*lifeEntry
	for _, e := range w.entries {
		s, ok := found[e.id]
		delete(found, e.id)
		switch check := changed[e.id]; {
		case slices.Contains(gone, e.id):
			if ok {
				w.fail("P1", "%s 應已移出記憶庫：\n%s", e.name(), s.raw)
			}
			continue
		case !ok:
			w.fail("P2", "%s 不應消失，原文：\n%s", e.name(), e.raw)
		case check != nil:
			check(e, s)
			e.see(s)
		case strings.TrimRight(s.raw, "\r\n") != strings.TrimRight(e.raw, "\r\n") || s.path != e.path:
			w.fail("P2", "%s 不應改變：\n前 %s\n%s\n後 %s\n%s", e.name(), e.path, e.raw, s.path, s.raw)
		default:
			e.raw = s.raw
		}
		kept = append(kept, e)
	}
	w.entries = kept
	for _, id := range slices.Sorted(maps.Keys(found)) {
		var e *lifeEntry
		if fresh != nil {
			e = fresh(found[id])
		}
		if e == nil {
			w.fail("P2", "不應出現新的條目：\n%s", found[id].raw)
		}
		w.entries = append(w.entries, e)
	}
}

func (w *life) unchanged(rule, when string) {
	w.sameFiles(rule, when, w.before)
	w.settle(nil, nil, nil)
}

// lines 要求正文恰為 want。
func (w *life) lines(rule string, e *lifeEntry, s lifeSection, want []string) {
	if got := textLines(s.body); !slices.Equal(got, want) {
		w.fail(rule, "%s 的正文應為\n%q\n實際\n%q", e.name(), want, got)
	}
}

// onlyCut 要求 s 與 e 的原文只差移除的一行與歸屬資訊，其他位元組都相同。
func (w *life) onlyCut(e *lifeEntry, s lifeSection, line string) {
	old, _ := parseSections(e.path, e.raw)
	was := old[0]
	bare := func(s lifeSection) map[string]string {
		known := map[string]string{}
		for _, key := range []string{"id", "kind", "scope", "sources", "status", "level", "reason", "time", "exceptions", "replaces", "custom", "note"} {
			if value, ok := s.fields[key]; ok {
				known[key] = string(value)
			}
		}
		return known
	}
	if !maps.Equal(bare(was), bare(s)) {
		w.fail("P4", "%s 的其他欄位改變：\n前 %s\n後 %s", e.name(), was.comment, s.comment)
	}
	head := 0
	for head < len(s.comment) && head < len(was.comment) && s.comment[head] == was.comment[head] {
		head++
	}
	if !strings.HasSuffix(was.comment, s.comment[head:]) || len(s.comment) > len(was.comment) {
		w.fail("P2", "%s 的註解不只移除一段：\n前 %s\n後 %s", e.name(), was.comment, s.comment)
	}
	want := []string{was.body}
	if line != "" {
		want = nil
		at := 0
		for part := range strings.SplitAfterSeq(was.body, "\n") {
			if strings.TrimRight(part, "\r\n") == line {
				rest := was.body[:at] + was.body[at+len(part):]
				want = append(want, strings.TrimRight(rest, "\r\n"))
			}
			at += len(part)
		}
	}
	if line != "" && strings.TrimRight(s.body, "\r\n") == strings.TrimRight(was.body, "\r\n") {
		w.fail("P1", "%s 的 %q 確定來自 Munin，應停止供應：\n%s", e.name(), line, s.raw)
	}
	if !slices.ContainsFunc(want, func(body string) bool { return strings.TrimRight(body, "\r\n") == strings.TrimRight(s.body, "\r\n") }) {
		w.fail("P2", "%s 除了移除的一行，正文應逐位元組不變：\n前 %q\n後 %q", e.name(), was.body, s.body)
	}
}

// always 核對與操作無關、每一步都須成立的性質。
func (w *life) always() {
	sections, _ := w.sections()
	owners := map[string]string{}
	for _, e := range w.entries {
		own := 0
		for _, l := range e.lines {
			if l.own || l.unsure {
				own++
			}
		}
		marks := sections[e.id].marks()
		if len(marks) > own+len(e.lost) && w.shared == "" {
			w.shared = fmt.Sprintf("%s 有 %d 個歸屬標記，但只有 %d 行來自 Munin：\n%s", e.name(), len(marks), own, e.raw)
		}
		for _, mark := range marks {
			if other, ok := owners[mark]; ok && other != e.id && w.shared == "" {
				w.shared = fmt.Sprintf("歸屬標記 %s 同時出現在 %s 與 %s，可以跨條目比對內容", mark, other, e.id)
			}
			owners[mark] = e.id
		}
	}

	w.reads(lifeTexts[len(w.trail)%len(lifeTexts)])

	// 沒有任何一處仍有這段文字時，讀取都不能取得。
	for _, text := range lifeTexts {
		if slices.ContainsFunc(w.entries, func(e *lifeEntry) bool { return strings.Contains(e.raw, text) }) {
			continue
		}
		for _, args := range [][]string{{"memory-search", "--deep", "--project", w.f.idA, text}, {"memory-read", "--project", w.f.idA}} {
			if _, out := w.run(args...); strings.Contains(out, "- "+text) || strings.Contains(out, "："+text+"\n") {
				w.fail("P1", "%q 仍可由 %v 取得：\n%s", text, args, out)
			}
		}
	}

	// 只要還有一筆來自這個來源的內容在遺忘中，就維持排除，全部復原後才解除。
	barred := w.barred
	for _, b := range w.batches {
		barred = barred || slices.ContainsFunc(b.entries, func(e *lifeEntry) bool { return e.source })
	}
	record, _ := os.ReadFile(w.f.path(".munin", "import-record.json"))
	if strings.Contains(string(record), `"excluded":true`) != barred {
		w.fail("P3", "來源排除應為 %v：\n%s", barred, record)
	}

	// 每一行的每次出現只在一個地方，不同時存在於記憶庫與隔離中。
	where := map[int]string{}
	place := func(at string, lines []lifeLine) {
		for _, l := range lines {
			if old, twice := where[l.seq]; twice {
				w.fail("P5", "同一行 %q（第 %d 次出現）同時在 %s 與 %s", l.text, l.seq, old, at)
			}
			where[l.seq] = at
		}
	}
	for _, e := range w.entries {
		place(e.name(), e.lines)
	}

	// 隔離中的內容與紀錄一致，不多也不少。
	stored := w.quarantined()
	for _, b := range w.batches {
		for _, e := range b.entries {
			place("隔離中的"+e.name(), e.lines)
		}
		for _, c := range b.cuts {
			place("由 "+c.from+" 移出的一行", []lifeLine{{text: c.line, seq: c.seq}})
		}
	}
	w.checkBatches(stored)
	for _, text := range lifeTexts {
		line, got, least, most := "- "+text, 0, 0, 0
		for _, f := range stored {
			for _, item := range f.Items {
				found, _ := parseSections("", item.Text)
				for _, s := range found {
					for _, l := range textLines(s.body) {
						if l == line {
							got++
						}
					}
				}
			}
		}
		for _, b := range w.batches {
			for _, e := range b.entries {
				n, _, unsure := e.count(line)
				most += n
				if !unsure {
					least += n
				}
			}
			for _, c := range b.cuts {
				if c.line == line {
					least, most = least+1, most+1
				}
			}
			if b.unsure {
				most += len(b.model) + 1
			}
		}
		if got < least || got > most {
			w.fail("P5", "隔離中的 %q 應有 %d 至 %d 行，實際 %d", line, least, most, got)
		}
	}
}

// lifeStored 是復原紀錄中的一次遺忘。
type lifeStored struct {
	ID       string
	At       time.Time
	Excluded []string
	Items    []struct {
		Path, Text, From, Rest string
		At                     int
		Cuts                   []lifeStoredCut
	}
}

type lifeStoredCut struct {
	At   int
	Text string
}

func (w *life) quarantined() (stored []lifeStored) {
	if data := w.quarantine(); data != "" {
		if err := json.Unmarshal([]byte(data), &stored); err != nil {
			w.fail("P6", "復原內容無法讀取：%v", err)
		}
	}
	return stored
}

// checkBatches 逐批核對復原紀錄的對象、時間、內容與順序。之後沒有再變動的一批，
// 另以紀錄中的位置與片段由移出後的檔案自行重建，須與遺忘前逐位元組相同。
func (w *life) checkBatches(stored []lifeStored) {
	if len(stored) != len(w.batches) {
		w.fail("P5", "應有 %d 批復原內容，實際 %d 批", len(w.batches), len(stored))
	}
	for i, b := range w.batches {
		f := stored[i]
		if f.ID != b.id || !f.At.Equal(b.at) {
			w.fail("P5", "第 %d 批應為 %s（%v），實際 %s（%v）", i+1, b.id, b.at, f.ID, f.At)
		}
		if len(f.Items) == 0 || f.Items[0].From != "" && len(b.entries) > 0 {
			w.fail("P5", "第 %d 批沒有遺忘的對象：%+v", i+1, f)
		}
		var whole, lines, wantWhole, wantLines []string
		for _, item := range f.Items {
			found, _ := parseSections(item.Path, item.Text)
			if len(found) != 1 {
				w.fail("P5", "復原紀錄的一項應恰為一筆：%q", item.Text)
			}
			if body := textLines(found[0].body); item.From == "" {
				whole = append(whole, item.Path+" "+found[0].id+" "+strings.Join(body, "\n"))
			} else if body[0] != "" { // 只有失效的標記時沒有內容
				lines = append(lines, item.Path+" "+item.From+" "+body[0])
			}
		}
		for _, e := range b.entries {
			wantWhole = append(wantWhole, e.path+" "+e.id+" "+strings.Join(e.texts(), "\n"))
		}
		for _, c := range b.cuts {
			wantLines = append(wantLines, c.home.path+" "+c.from+" "+c.line)
		}
		for _, items := range [][]string{whole[1:], lines, wantWhole[1:], wantLines} { // 對象在最前，其他的順序由下面的重建核對
			slices.Sort(items)
		}
		if !slices.Equal(whole, wantWhole) || !b.unsure && !slices.Equal(lines, wantLines) {
			w.fail("P5", "第 %d 批的內容應為\n%q\n%q\n實際\n%q\n%q", i+1, wantWhole, wantLines, whole, lines)
		}
		if b.model == nil {
			continue
		}
		files := maps.Clone(b.after)
		for _, item := range slices.Backward(f.Items) {
			text, cuts := files[item.Path], item.Cuts
			at := 0
			if item.From == "" {
				text = text[:item.At] + item.Text + text[item.At:]
			} else {
				found, _ := parseSections(item.Path, text)
				for _, s := range found {
					if s.id == item.From {
						at = strings.Index(text, s.raw)
					}
				}
			}
			for _, c := range slices.Backward(cuts) {
				text = text[:at+c.At] + c.Text + text[at+c.At:]
			}
			files[item.Path] = text
		}
		if !maps.Equal(files, b.before) {
			w.fail("P5", "第 %d 批的紀錄不能重建遺忘前的檔案：\n%q\n應為\n%q", i+1, files, b.before)
		}
	}
}

var lifeShown = regexp.MustCompile(`識別 (m-[0-9a-f]{16})；版本 ([0-9a-f]{64})）`)

// reads 確認由公開命令取得的識別、版本與內容，和模型中的條目相同。
func (w *life) reads(text string) {
	args, shown, out := []string{"memory-search", "--deep", "--project", w.f.idA}, map[string]bool{}, "未顯示"
	for strings.Contains(out, "未顯示") { // 超過讀取額度時續讀
		before := len(shown)
		_, out = w.run(append(slices.Clone(args), text)...)
		for _, version := range w.read(out, shown) {
			args = append(args, "--known", version)
		}
		if len(shown) == before {
			break
		}
	}
	for _, e := range w.entries {
		if n, _, _ := e.count("- " + text); n > 0 && (e.project == w.f.idA || e.kind == "preference") && !shown[e.id] {
			w.fail("既有行為", "查找不到%s：\n%s\n%s", e.name(), e.raw, out)
		}
	}
}

func (w *life) read(out string, shown map[string]bool) (versions []string) {
	for _, m := range lifeShown.FindAllStringSubmatch(out, -1) {
		e := w.byID(m[1])
		if e == nil {
			w.fail("P1", "查找到已移出的 %s：\n%s", m[1], out)
		}
		if shown[e.id] = true; e.version() != m[2] {
			w.fail("既有行為", "%s 的版本應為 %s，實際 %s", e.name(), e.version(), m[2])
		}
		if want := strings.TrimSuffix(e.title+"\n"+strings.Join(e.texts(), "\n"), "\n") + "\n（"; e.kind != "history" && !strings.Contains(out, want) {
			w.fail("既有行為", "%s 的內容應為\n%s\n實際\n%s", e.name(), want, out)
		}
		versions = append(versions, m[2])
	}
	return versions
}

func (w *life) project(n int) (id, dir string) {
	if n%4 == 0 {
		return w.f.idB, w.f.b
	}
	return w.f.idA, w.f.a
}

// today 是專案當日摘要的位置，跟著概覽留在本機或可同步的位置。
func (w *life) today(project string) string {
	path := "daily/" + w.at.Format(time.DateOnly) + ".md"
	if o := w.overview(project); o != nil && strings.HasPrefix(o.path, "private/") {
		return "private/" + path
	}
	return path
}

func (w *life) local(a, _, _ int) bool {
	project, _ := w.project(a)
	o := w.overview(project)
	if o == nil || strings.HasPrefix(o.path, "private/") {
		return false
	}
	w.did("%s", o.name())
	path := filepath.Join(w.f.library, filepath.FromSlash(o.path))
	write(w.t, filepath.Join(w.f.library, "private", filepath.FromSlash(o.path)), readFile(w.t, path))
	if err := os.Remove(path); err != nil {
		w.t.Fatal(err)
	}
	found, _ := w.sections()
	o.see(found[o.id])
	return true
}

func (w *life) progress(a, b, _ int) bool {
	project, dir := w.project(a)
	text := lifeTexts[b%len(lifeTexts)]
	line := "- " + text
	w.did("%s：%s", filepath.Base(dir), text)
	args := []string{"project-update", "--dir", dir, "--progress", text}
	overview := w.overview(project)
	if overview != nil {
		args = append(args, "--seen", overview.version())
	}
	same, today := overview != nil && overview.progressLine() == line, w.today(project)
	already := slices.ContainsFunc(w.entries, func(e *lifeEntry) bool {
		n, _, _ := e.count(line)
		return e.kind == "daily" && e.project == project && e.status == "active" && e.path == today && n > 0
	})
	w.must(exitOK, args...)

	added := 0
	changed := map[string]func(e *lifeEntry, s lifeSection){}
	for _, e := range w.entries {
		if e == overview {
			changed[e.id] = func(e *lifeEntry, s lifeSection) { e.lines = w.adopt(s).lines }
		} else if e.kind == "daily" && e.project == project && e.status == "active" && e.path == today {
			changed[e.id] = func(e *lifeEntry, s lifeSection) {
				if slices.Equal(textLines(s.body), e.texts()) {
					w.onlyCut(e, s, "")
					return
				}
				w.lines("P2", e, s, append(e.texts(), line))
				added++
				e.lines, e.lost = number(append(e.rewritten(e.texts()), lifeLine{text: line, own: true})), map[string]bool{}
				if n, _, _ := e.count(line); n > 1 {
					w.fail("P4", "%s 已有相同的一行，不應再追加", e.name())
				}
			}
		}
	}
	w.settle(nil, changed, func(s lifeSection) *lifeEntry {
		e := w.adopt(s)
		if e.kind == "daily" && e.project == project && s.path == today {
			w.lines("P2", e, s, []string{line})
			added++
			e.lines[0].own = true
			return e
		}
		if e.kind == "overview" && overview == nil {
			return e
		}
		return nil
	})
	if added > 1 || added == 0 && !same && !already || added == 1 && (same || already) {
		w.fail("P4", "進度 %q 追加了 %d 行。原本相同 %v，當日已有 %v", line, added, same, already)
	}
	if _, out := w.run("memory-search", "--project", project, text); !strings.Contains(out, line) && !same {
		w.fail("既有行為", "更新進度後讀取不到 %q：\n%s", line, out)
	}
	return true
}

// userBody 是使用者自己寫的正文。x 是可能與進度相同的一行。
func (w *life) userBody(n int, x string) string {
	w.serial++
	mine := fmt.Sprintf("- 記錄%d", w.serial)
	return []string{
		mine + "\n- 介面  ",
		mine + "\n  " + x + "\n- 介面\n\t" + x,
		"  " + x + "\n  - 使用者的細項\n" + mine,
		"### API\n" + x + "\n### UI\n" + x + "\n\n" + mine,
		"*" + x[1:] + "\n" + x + "  \n\n" + mine + "\n1. 有序",
		"```text\n" + x + "\n```\n" + mine,
		mine + "\n" + x + "  ",
		"English note " + mine + "\n\n\n日本語のメモ",
	}[n%8]
}

func (w *life) line(n int) string { return "- " + lifeTexts[n%len(lifeTexts)] }

// current 是專案目前進度的一行，最容易與 Munin 追加的混淆。沒有時任選。
func (w *life) current(project string, n int) string {
	if o := w.overview(project); o != nil && o.progressLine() != "" && n%4 != 0 {
		return o.progressLine()
	}
	return w.line(n)
}

func (w *life) write(kind, scope, project string, a, b int) bool {
	body := w.userBody(a, w.current(project, b))
	title := fmt.Sprintf("使用者%d", w.serial)
	w.did("%s %q", title, body)
	w.must(exitOK, "memory-write", "--basis", "requested", "--confirm", "--kind", kind, "--scope", scope, "--title", title, "--body", body)
	w.settle(nil, nil, func(s lifeSection) *lifeEntry {
		e := w.adopt(s)
		w.lines("P2", e, s, textLines(body))
		return e
	})
	return true
}

func (w *life) note(a, b, c int) bool {
	project, _ := w.project(c)
	return w.write("daily", "project:"+project, project, a, b)
}

func (w *life) preference(a, b, _ int) bool { return w.write("preference", "global", w.f.idA, a, b) }

// revised 是更正後的正文：保留全部並補充、拿掉 Munin 的行，或在開頭寫一行自己的清單。
func (w *life) revised(e *lifeEntry, b, c int) []string {
	w.serial++
	x := w.current(e.project, c)
	var texts []string
	switch b % 4 {
	case 0:
		texts = append(e.texts(), fmt.Sprintf("- 補充%d", w.serial))
	case 1, 2:
		for _, l := range e.lines {
			if !l.own && !l.unsure {
				texts = append(texts, l.text)
			}
		}
		if b%4 == 2 {
			texts = append([]string{x, "  - 使用者的細項"}, texts...)
		}
		texts = append(texts, fmt.Sprintf("- 改寫%d", w.serial))
	case 3:
		texts = append([]string{fmt.Sprintf("前言%d", w.serial)}, e.texts()...)
	}
	return textLines(strings.Join(texts, "\n"))
}

func usable(e *lifeEntry) bool { return e.kind == "daily" && e.status == "active" }

func (w *life) correct(a, b, c int) bool {
	e := w.pick(a, usable)
	if e == nil {
		return false
	}
	args := []string{"memory-write", "--id", e.id, "--seen", e.version(), "--basis", "requested", "--confirm"}
	texts, title := e.texts(), e.title
	if b%5 == 4 {
		w.serial++
		title = fmt.Sprintf("新標題%d", w.serial)
		args = append(args, "--title", title)
		w.did("%s 只改標題", e.name())
	} else {
		texts = w.revised(e, b, c)
		args = append(args, "--body", strings.Join(texts, "\n"))
		w.did("%s 為 %q", e.name(), texts)
	}
	if !w.amend(e, title, args...) {
		return true
	}
	w.settle(nil, map[string]func(e *lifeEntry, s lifeSection){e.id: func(e *lifeEntry, s lifeSection) {
		w.lines("P2", e, s, texts)
		e.lines, e.lost, e.fields = e.rewritten(texts), map[string]bool{}, true // 更正加入日期來源
	}}, nil)
	return true
}

func (w *life) propose(a, b, c int) bool {
	target := w.pick(a, usable)
	if target == nil {
		return false
	}
	texts, change := target.texts(), []string{}
	if b%5 == 4 {
		w.serial++
		change = []string{"--title", fmt.Sprintf("候選標題%d", w.serial)}
	} else {
		texts = w.revised(target, b, c)
		change = []string{"--body", strings.Join(texts, "\n")}
	}
	w.did("更正%s %q", target.name(), change)
	w.must(exitNeedsConfirm, append([]string{"memory-write", "--id", target.id, "--seen", "0", "--basis", "requested", "--confirm"}, change...)...)
	w.settle(nil, nil, func(s lifeSection) *lifeEntry {
		e := w.adopt(s)
		w.lines("P2", e, s, texts)
		copied := target.clone()
		for i := range copied.lines { // 候選是另一份副本
			copied.lines[i].seq = 0
		}
		e.lines, e.fields = copied.rewritten(texts), true
		return e
	})
	return true
}

func (w *life) decide(a, b, _ int) bool {
	p := w.pick(a, func(e *lifeEntry) bool { return e.status == "pending" })
	if p == nil {
		return false
	}
	target := w.byID(p.replaces)
	args := []string{"memory-pending", "--id", p.id, "--seen", p.version()}
	if p.replaces == "" && b%4 != 0 { // 復原時另成一筆的候選，沒有要更新的條目
		w.did("另存一筆")
		w.must(exitOK, append(args, "--accept")...)
		w.settle(nil, map[string]func(e *lifeEntry, s lifeSection){p.id: func(e *lifeEntry, s lifeSection) {
			w.lines("P2", e, s, e.texts())
			e.lines, e.lost, e.fields = e.rewritten(e.texts()), map[string]bool{}, true
		}}, nil)
		return true
	}
	if b%4 == 0 {
		w.did("捨棄")
		w.must(exitOK, append(args, "--discard")...)
		w.settle([]string{p.id}, nil, nil)
		return true
	}
	if target == nil || target.status != "active" {
		w.did("採用，但原條目已不在使用")
		w.must(exitUsage, append(args, "--accept")...)
		w.unchanged("P2", "不能採用時")
		return true
	}
	w.did("採用到%s", target.name())
	args = append(args, "--current", target.version(), "--accept")
	from := p // 正文整份換成候選的
	if p.texts()[0] == "" {
		from = target // 候選的正文已隨進度停用，只更正其他欄位
	}
	extra, clash := p.extra(), false
	for key, value := range target.extra() {
		other, ok := extra[key]
		clash = clash || ok && other != value
		extra[key] = value
	}
	if clash {
		w.did("（自訂欄位衝突）")
		if out := w.must(exitUsage, args...); !strings.Contains(out, "自訂欄位") {
			w.fail("既有行為", "應說明自訂欄位衝突：\n%s", out)
		}
		w.unchanged("P2", "自訂欄位衝突時")
		return true
	}
	after := from.rewritten(from.texts())
	if !w.amend(target, p.title, args...) {
		return true
	}
	w.settle(append(w.twins(target, p), p.id), map[string]func(e *lifeEntry, s lifeSection){target.id: func(e *lifeEntry, s lifeSection) {
		w.lines("P2", e, s, from.texts())
		e.lines, e.lost, e.fields = after, map[string]bool{}, true
		if e.see(s); !maps.Equal(e.extra(), extra) {
			w.fail("P2", "採用後的自訂欄位應為 %v，實際 %v", extra, e.extra())
		}
	}}, nil)
	return true
}

// extra 是使用者在註解中另加的欄位，值不含排版。
func (e *lifeEntry) extra() map[string]string {
	found, _ := parseSections(e.path, e.raw)
	extra := map[string]string{}
	for _, key := range lifeCustom {
		if value, ok := found[0].fields[key]; ok {
			var out bytes.Buffer
			_ = json.Compact(&out, value)
			extra[key] = out.String()
		}
	}
	return extra
}

// hand 是使用者直接編輯檔案。
func (w *life) hand(a, b, c int) bool {
	e := w.pick(a, func(e *lifeEntry) bool { return e.kind == "daily" })
	if e == nil {
		return false
	}
	path := filepath.Join(w.f.library, filepath.FromSlash(e.path))
	file := readFile(w.t, path)
	section, _ := parseSections(e.path, e.raw)
	s := section[0]
	newline := "\n"
	if strings.Contains(e.raw, "\r\n") {
		newline = "\r\n"
	}
	own := slices.IndexFunc(e.lines, func(l lifeLine) bool { return l.own })
	x := lifeLine{text: w.current(e.project, c)}
	comment, lines := s.comment, slices.Clone(e.lines)
	if len(lines) == 1 && lines[0].text == "" { // 空的正文沒有任何一行
		lines = nil
	}
	w.serial++
	mine := lifeLine{text: fmt.Sprintf("- 手寫%d", w.serial)}
	kind := b % 19
	what := []string{"結尾加一行", "結尾加兩個小標題與相同的行", "開頭加一行", "刪除 Munin 的行", "縮排 Munin 的行", "移動 Munin 的行",
		"註解加空白", "註解換欄位順序並加自訂欄位", "換行格式", "檔案開頭手寫", "改寫 Munin 的行", "複製 Munin 的行到另一筆", "格式化註解並加自訂欄位",
		"檔案開頭加 BOM", "檔案結尾去掉換行", "標題後加空行", "混合換行", "Munin 的行尾加空白", "註解欄名改大小寫"}[kind]
	w.did("%s：%s", e.name(), what)
	lose := func() { e.lost[e.lines[own].text] = true }
	switch kind {
	case 0:
		lines = append(lines, mine)
	case 1:
		lines = append(lines, lifeLine{text: "### API"}, x, lifeLine{text: "### UI"}, x, mine)
	case 2:
		lines = append([]lifeLine{mine}, lines...)
	case 3, 4, 5, 10, 17:
		if own < 0 || kind == 3 && len(lines) == 1 {
			return false
		}
		moved := lines[own]
		switch kind {
		case 3:
			lose()
			lines = slices.Delete(lines, own, own+1)
		case 4:
			lose()
			lines = append([]lifeLine{mine}, lines...)
			lines[own+1] = lifeLine{text: "  " + moved.text}
		case 17:
			lose()
			lines[own] = lifeLine{text: moved.text + "  "}
		case 5:
			lines = append([]lifeLine{moved, mine}, slices.Delete(lines, own, own+1)...)
		case 10:
			lines[own] = lifeLine{text: w.line(slices.Index(lifeTexts, moved.text[2:]) + 1)}
			if e.lost[lines[own].text] { // 同上
				return false
			}
			lose()
		}
	case 6:
		comment = spaced(comment)
	case 7:
		comment = shuffled(s)
	case 12:
		comment = spaced(shuffled(s))
	case 18:
		comment = lifeName.ReplaceAllStringFunc(comment, strings.ToUpper)
	case 8:
		file = strings.ReplaceAll(file, "\r\n", "\n")
		if newline == "\n" {
			file = strings.ReplaceAll(file, "\n", "\r\n")
		}
	case 9:
		file = "手寫前言" + newline + newline + strings.TrimPrefix(file, "\ufeff")
	case 13:
		file = "\ufeff" + strings.TrimPrefix(file, "\ufeff")
	case 14:
		file = strings.TrimRight(file, "\r\n")
	case 15:
		title, rest, _ := strings.Cut(e.raw, "\n")
		file = strings.Replace(file, e.raw, title+"\n"+newline+rest, 1)
	case 16:
		title, rest, _ := strings.Cut(e.raw, "\n")
		file = strings.Replace(file, e.raw, strings.TrimSuffix(title, "\r")+"\r\n"+rest, 1)
	case 11:
		other := w.pick(c, func(x *lifeEntry) bool { return x.kind == "daily" && x != e && x.path == e.path })
		if own < 0 || other == nil || other.lost[e.lines[own].text] { // 已知限制，見 TestALineWrittenBackByHandCannotBeToldApart
			return false
		}
		raw := strings.TrimRight(other.raw, "\r\n") + newline + e.lines[own].text
		file = strings.Replace(file, other.raw, raw+other.raw[len(strings.TrimRight(other.raw, "\r\n")):], 1)
		other.lines = number(append(other.lines, lifeLine{text: e.lines[own].text}))
		doubt(other)
	}
	e.fields = e.fields || kind == 7 || kind == 12
	if kind < 8 || kind == 10 || kind == 12 || kind >= 17 {
		if len(lines) == 0 {
			lines = []lifeLine{{}}
		}
		e.lines = number(lines)
		if doubt(e); kind == 6 || kind == 7 || kind == 12 || kind == 18 { // 只改註解，正文逐位元組不變
			file = strings.Replace(file, s.comment, comment, 1)
		} else {
			tail := e.raw[len(strings.TrimRight(e.raw, "\r\n")):]
			front := e.raw[:strings.Index(e.raw, s.comment)]
			raw := front + comment + " -->" + newline + strings.Join(e.texts(), newline) + tail
			file = strings.Replace(file, e.raw, raw, 1)
		}
	}
	write(w.t, path, file)
	found, hand := w.sections()
	w.written = hand
	for _, e := range w.entries {
		s, ok := found[e.id]
		if !ok || !slices.Equal(textLines(s.body), textLines(strings.Join(e.texts(), "\n"))) {
			w.t.Fatalf("測試的手動修改有誤：%s 應為 %q\n%s", e.name(), e.texts(), s.raw)
		}
		e.see(s)
		for i, text := range textLines(s.body) { // 首尾空白不算
			e.lines[i].text = text
		}
	}
	return true
}

// doubt 把手動修改後與 Munin 的行相同的其他行標為分不出歸屬。
func doubt(e *lifeEntry) {
	for i, l := range e.lines {
		n, own, unsure := e.count(l.text)
		if own && n > 1 || unsure || e.lost[l.text] {
			for j := i; j < len(e.lines); j++ {
				if e.lines[j].text == l.text {
					e.lines[j].own, e.lines[j].unsure = false, true
				}
			}
		}
	}
}

// spaced 在 JSON 的符號前後加上空白，值不變。
func spaced(comment string) string {
	var out bytes.Buffer
	if json.Indent(&out, []byte(comment), "", " ") != nil {
		return comment
	}
	return strings.ReplaceAll(out.String(), "\n", " ")
}

// shuffled 反轉欄位順序，並加上內容與歸屬資訊相同的自訂欄位。
func shuffled(s lifeSection) string {
	fields := maps.Clone(s.fields)
	decoy, _ := json.Marshal(map[string]any{"b": []any{1, "x"}, "a": s.marks(), "progress_marks": s.marks(), "appended": s.marks()})
	fields["custom"] = decoy
	for i, name := range lifeCustom[2:] {
		fields[name] = json.RawMessage(fmt.Sprintf(`"特殊欄名 %d"`, i))
	}
	fields["note"], _ = json.Marshal("使用者的欄位 <>& " + strings.Join(s.marks(), ","))
	var parts []string
	for _, key := range slices.Backward(slices.Sorted(maps.Keys(fields))) {
		parts = append(parts, fmt.Sprintf("%q:%s", key, fields[key]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func (w *life) archive(a, _, _ int) bool {
	e := w.pick(a, func(e *lifeEntry) bool { return (e.kind == "daily" || e.kind == "preference") && e.status != "pending" })
	if e == nil {
		return false
	}
	args := []string{"memory-archive", "--id", e.id, "--seen", e.version()}
	if e.status == "archived" {
		args = append(args, "--undo")
	}
	w.did("%s（%s）", e.name(), e.status)
	code, out := w.run(args...)
	if code == exitUsage && e.status == "archived" && slices.ContainsFunc(w.entries, func(x *lifeEntry) bool {
		return x != e && x.status == "active" && x.kind == e.kind && x.title == e.title && filepath.Base(x.path) == filepath.Base(e.path)
	}) {
		w.unchanged("P2", "同主題而不能恢復時")
		return true
	}
	if code != exitOK {
		w.fail("既有行為", "封存或解除封存失敗：%s", out)
	}
	w.settle(w.twins(e, e), map[string]func(e *lifeEntry, s lifeSection){e.id: func(e *lifeEntry, s lifeSection) {
		w.lines("P2", e, s, e.texts())
		e.lines, e.lost = e.rewritten(e.texts()), map[string]bool{}
	}}, nil)
	return true
}

// twins 是保存 e 時一併結案的待確認內容：沒有要更新的條目，內容與保存的 saved 完全相同，不會遺失資訊。
func (w *life) twins(e, saved *lifeEntry) (ids []string) {
	for _, p := range w.entries {
		if p != saved && p.status == "pending" && p.replaces == "" && p.kind == e.kind && p.title == saved.title &&
			strings.Replace(e.path, "archive/", "", 1) == p.path && slices.Equal(p.texts(), saved.texts()) && len(p.extra()) == 0 &&
			slices.EqualFunc(p.lines, saved.lines, func(a, b lifeLine) bool { return a.own == b.own }) {
			ids = append(ids, p.id)
		}
	}
	return ids
}

// stopped 由操作歷史推導 target 停用後，pool 中的條目應整筆移出、移出一行，或不變。
type stopped struct {
	gone   []*lifeEntry
	cuts   []lifeCut
	unsure []*lifeEntry // 含有分不出歸屬的同一行，可以保留或只移出那一行
}

func stop(target *lifeEntry, pool []*lifeEntry) (r stopped) {
	for _, e := range pool {
		switch {
		case e == target:
			r.gone = append(r.gone, e)
		case e.status == "pending" && e.replaces == target.id, e.kind == "history" && e.source && target.source:
			r.gone = append(r.gone, e)
		case target.kind == "overview" && e.kind == "daily" && e.project == target.project:
			line := target.progressLine()
			n, own, unsure := e.count(line)
			switch {
			case unsure || e.lost[line]:
				r.unsure = append(r.unsure, e)
			case own && len(e.lines) == 1 && !e.fields:
				r.gone = append(r.gone, e)
			case own && n == 1:
				at := slices.IndexFunc(e.lines, func(l lifeLine) bool { return l.text == line })
				r.cuts = append(r.cuts, lifeCut{from: e.id, line: line, seq: e.lines[at].seq, home: e.clone()})
			}
		}
	}
	return r
}

// without 拿掉一行，沒有其他內容時正文是空的。
func (e *lifeEntry) without(seqs ...int) {
	e.lines = slices.DeleteFunc(e.lines, func(l lifeLine) bool { return slices.Contains(seqs, l.seq) })
	if len(e.lines) == 0 {
		e.lines = number([]lifeLine{{}})
	}
}

// apply 核對記憶庫符合 stop 的推導，回傳實際改變的條目。
func (w *life) apply(target *lifeEntry, r stopped) (touched []string) {
	var gone []string
	for _, e := range r.gone {
		gone = append(gone, e.id)
	}
	touched = slices.Clone(gone)
	changed := map[string]func(e *lifeEntry, s lifeSection){}
	for _, c := range r.cuts {
		changed[c.from] = func(e *lifeEntry, s lifeSection) {
			w.onlyCut(e, s, c.line)
			e.without(c.seq)
			e.lines = e.lines[:len(textLines(s.body))]
			touched = append(touched, e.id)
		}
	}
	for _, u := range r.unsure {
		changed[u.id] = func(e *lifeEntry, s lifeSection) {
			if s.raw == e.raw {
				return
			}
			touched = append(touched, e.id)
			line := target.progressLine()
			if len(textLines(s.body)) == len(e.lines) {
				line = ""
			}
			w.onlyCut(e, s, line)
			if delete(e.lost, target.progressLine()); line != "" {
				w.fail("P2", "%s 有多行相同或歸屬不明，不應移除其中一行", e.name())
			}
			for i := range e.lines {
				if e.lines[i].text == target.progressLine() {
					e.lines[i].own, e.lines[i].unsure = false, false // 已放棄歸屬，之後都視為使用者的
				}
			}
		}
	}
	w.settle(gone, changed, nil)
	return touched
}

func (w *life) forget(a, _, c int) bool {
	return w.stopUsing(w.pick(a, func(e *lifeEntry) bool { return e.kind != "overview" }), c)
}

func (w *life) forgetOverview(a, _, c int) bool {
	project, _ := w.project(a)
	return w.stopUsing(w.overview(project), c)
}

func (w *life) stopUsing(e *lifeEntry, c int) bool {
	if e == nil {
		return false
	}
	now := c%2 == 0
	w.did("%s（%s），%s", e.name(), e.status, map[bool]string{true: "立即復原", false: "留在隔離中"}[now])
	b := &lifeBatch{id: e.id, at: w.at, before: w.files()}
	for _, x := range w.entries {
		b.model = append(b.model, x.clone())
		if namesake(x, e) {
			b.beside = append(b.beside, x.id)
		}
	}
	for _, other := range w.batches {
		if slices.Contains(other.beside, e.id) {
			b.beside = append(b.beside, other.id)
		}
	}
	r := stop(e, w.entries)
	b.cuts, b.unsure = r.cuts, len(r.unsure) > 0
	b.entries = append(b.entries, e.clone())
	for _, x := range r.gone {
		if x != e {
			b.entries = append(b.entries, x.clone())
		}
	}
	slices.SortStableFunc(b.entries[1:], func(x, y *lifeEntry) int { // 依檔案中的順序，對象清除後由下一筆代表這一批
		return cmp.Or(cmp.Compare(x.path, y.path), cmp.Compare(strings.Index(b.before[x.path], x.raw), strings.Index(b.before[y.path], y.raw)))
	})
	out := w.must(exitOK, "memory-forget", "--id", e.id, "--seen", e.version())
	w.apply(e, r)
	for i, c := range b.cuts {
		b.cuts[i].left = w.byID(c.from).raw
	}
	if counted := regexp.MustCompile(`每日摘要 (\d+) 筆`).FindStringSubmatch(out); counted != nil {
		dailies := 0
		for _, x := range b.entries[1:] {
			if x.kind == "daily" && x.status != "pending" {
				dailies++
			}
		}
		if dailies += len(r.cuts); counted[1] != fmt.Sprint(dailies) {
			w.fail("P1", "應回報停用 %d 筆每日摘要，實際 %s：\n%s", dailies, counted[1], out)
		}
	}
	b.after = w.files()
	w.batches = append(w.batches, b)
	w.always()
	if now { // 說到做到：緊接著復原一定成功而且完整，除非遺忘時已說明要先復原哪一筆
		if back := w.bringBack(b); back == strings.Contains(out, "須先復原那一筆") {
			w.fail("P3", "遺忘時的說明與立即復原的結果不符，已復原 %v：\n%s", back, out)
		} else if back && !maps.Equal(w.files(), b.before) && !strings.Contains(out, "到那一筆也復原時才放回") {
			w.fail("P3", "立即復原後與遺忘前不同，遺忘時沒有說明：\n%s", out)
		}
	}
	return true
}

func (w *life) restore(a, _, _ int) bool {
	if len(w.batches) == 0 && w.expired != "" { // 期滿後不能復原，也不變更
		w.did("期滿的 %s", w.expired)
		w.must(exitUsage, "memory-restore", "--id", w.expired)
		w.unchanged("P6", "期滿後復原")
		return true
	}
	if len(w.batches) == 0 {
		return false
	}
	b := w.batches[a%len(w.batches)]
	for _, later := range w.batches { // 同一識別以最近一次為準
		if later.id == b.id {
			b = later
		}
	}
	w.did("%s", b.entries[0].name())
	w.bringBack(b)
	return true
}

// waits 找出 e 所依據、仍在其他批次中的內容。它復原以前 e 不能重新生效。
func (w *life) waits(b *lifeBatch, e *lifeEntry) (holder *lifeBatch, sure bool) {
	for _, other := range w.batches {
		if other.id == b.id {
			continue
		}
		for _, from := range other.entries {
			if from.id == e.id || from.kind == "history" {
				continue
			}
			if r := stop(from, []*lifeEntry{e}); len(r.gone)+len(r.cuts) > 0 {
				return other, true
			} else if len(r.unsure) > 0 {
				holder = other
			}
		}
	}
	return holder, false
}

// namesake 表示兩筆是同一個檔案中同名且使用中的內容。
func namesake(a, b *lifeEntry) bool {
	return a.id != b.id && a.status == "active" && b.status == "active" && a.kind == b.kind && a.title == b.title && filepath.Base(a.path) == filepath.Base(b.path)
}

// bringBack 復原 b，回傳是否接受。
func (w *life) bringBack(b *lifeBatch) bool {
	w.before = w.files()
	record := w.quarantine()
	target := b.entries[0]
	blocked, sure := w.waits(b, target)
	second := target.kind == "overview" && w.overview(target.project) != nil
	twin := slices.ContainsFunc(w.entries, func(e *lifeEntry) bool { // 期間另建或恢復的同名內容，須由使用者決定
		return namesake(e, target) && !slices.Contains(b.beside, e.id)
	})
	code, out := w.run("memory-restore", "--id", b.id)
	if code != exitOK {
		if code != exitUsage || blocked == nil && !second && !twin {
			w.fail("P3", "不應拒絕復原：結束碼 %d\n%s", code, out)
		}
		w.unchanged("P6", "拒絕復原時")
		if w.quarantine() != record {
			w.fail("P6", "拒絕復原時不應變更復原內容")
		}
		return false
	}
	if sure || second {
		w.fail("P3", "這筆仍依據遺忘中的內容，或專案已有另一份概覽，不應放回：\n%s", out)
	}
	w.batches = slices.DeleteFunc(w.batches, func(x *lifeBatch) bool { return x == b })

	var waiting []*lifeEntry
	for _, e := range b.entries[1:] {
		if holder, sure := w.waits(b, e); sure {
			waiting = append(waiting, e)
			holder.entries, holder.model = append(holder.entries, e), nil
		}
	}
	var cuts []lifeCut
	for _, c := range b.cuts {
		if holder, sure := w.waits(b, &lifeEntry{kind: "daily", project: c.home.project, status: c.home.status, replaces: c.home.replaces, lines: []lifeLine{{text: c.line, own: true}, {text: "其他"}}}); sure {
			holder.cuts, holder.model = append(holder.cuts, c), nil
			waiting = append(waiting, c.home)
			continue
		}
		cuts = append(cuts, c)
	}
	if b.model != nil && len(waiting) == 0 && maps.Equal(b.after, w.before) { // 期間沒有變動
		w.sameFiles("P3", "立即復原", b.before)
		w.entries = b.model
		_, w.written = w.sections()
		return true
	}

	// 期間另有變動。整筆的內容以原本的識別放回，移出的一行可以回到原處或自成一筆。
	expected := map[string]*lifeEntry{}
	for _, e := range b.entries {
		if !slices.Contains(waiting, e) {
			expected[e.id] = e
		}
	}
	changed := map[string]func(e *lifeEntry, s lifeSection){}
	need := map[string]int{}
	seqs := map[string][]int{}
	for _, c := range cuts {
		need[c.line]++
		seqs[c.line] = append(seqs[c.line], c.seq)
	}
	take := func(line string) lifeLine { // 放回的是移出的那一次出現
		need[line]--
		l := lifeLine{text: line, own: true}
		if len(seqs[line]) > 0 {
			l.seq, seqs[line] = seqs[line][0], seqs[line][1:]
		}
		return number([]lifeLine{l})[0]
	}
	for _, e := range w.entries {
		if e.kind != "daily" || e.project != target.project {
			continue
		}
		changed[e.id] = func(e *lifeEntry, s lifeSection) {
			got := textLines(s.body)
			for _, c := range cuts { // 原處沒有變動時，回到原本的位置
				if c.from == e.id && c.left == e.raw && strings.TrimRight(s.raw, "\r\n") != strings.TrimRight(c.home.raw, "\r\n") {
					w.fail("P3", "%s 應逐位元組放回：\n應為 %q\n實際 %q", e.name(), c.home.raw, s.raw)
				}
			}
			if slices.Equal(got, e.texts()) {
				if strings.TrimRight(s.raw, "\r\n") != strings.TrimRight(e.raw, "\r\n") {
					if !b.unsure {
						w.fail("P2", "%s 不應改變：\n前 %s\n後 %s", e.name(), e.raw, s.raw)
					}
					e.lost[target.progressLine()] = true // 失效的標記隨原文放回
					doubt(e)
				}
				return
			}
			for line, n := range need {
				for i, text := range got {
					if text == line && n > 0 && strings.Join(slices.Delete(slices.Clone(got), i, i+1), "\n") == strings.Join(e.texts(), "\n") {
						if len(got) == 1 { // 原本是空的正文
							e.lines = nil
						}
						e.lines = slices.Insert(e.lines, i, take(line))
						doubt(e)
						return
					}
				}
			}
			for id, back := range expected { // 併入同一天的另一筆時，使用者的行仍須完整相連
				var mine []string
				for _, l := range back.lines {
					if !l.own {
						mine = append(mine, l.text)
					}
				}
				if strings.Contains("\n"+strings.Join(got, "\n")+"\n", "\n"+strings.Join(mine, "\n")+"\n") {
					delete(expected, id)
					e.lines = w.adopt(s).lines
					for i := range e.lines {
						e.lines[i].unsure = strings.HasPrefix(e.lines[i].text, "- ")
					}
					return
				}
			}
			w.fail("P3", "復原後使用者的內容不完整：\n期間 %s\n復原後 %s\n隔離中 %s", e.raw, s.raw, target.raw)
		}
	}
	w.settle(nil, changed, func(s lifeSection) *lifeEntry {
		if e := expected[s.id]; e != nil {
			delete(expected, s.id)
			w.lines("P3", e, s, e.texts())
			if strings.TrimRight(s.raw, "\r\n") != strings.TrimRight(e.raw, "\r\n") && b.model != nil {
				w.fail("P3", "%s 應以原文放回：\n前 %s\n後 %s", e.name(), e.raw, s.raw)
			}
			e.see(s)
			return e
		}
		e := w.adopt(s)
		if line := e.texts()[0]; len(e.lines) == 1 && (need[line] > 0 || b.unsure) && e.project == target.project {
			e.lines[0] = take(line)
			return e
		}
		return nil
	})
	for _, e := range expected {
		w.fail("P3", "%s 沒有放回：\n%s", e.name(), e.raw)
	}
	for line, n := range need {
		if n > 0 && !slices.ContainsFunc(w.entries, func(e *lifeEntry) bool { _, own, _ := e.count(line); return own }) {
			w.fail("P3", "進度 %q 沒有放回", line)
		}
	}
	return true
}

func (w *life) purge(a, b, c int) bool {
	var ids []string
	for _, e := range w.entries {
		if e.kind != "overview" {
			ids = append(ids, e.id)
		}
	}
	for _, x := range w.batches {
		ids = append(ids, x.id)
	}
	return len(ids) > 0 && w.remove(ids[a%len(ids)], b, c)
}

func (w *life) purgeOverview(a, b, c int) bool {
	project, _ := w.project(a)
	if e := w.overview(project); e != nil {
		return w.remove(e.id, b, c)
	}
	for _, x := range w.batches {
		if x.entries[0].kind == "overview" && x.entries[0].project == project {
			return w.remove(x.id, b, c)
		}
	}
	return false
}

var clearedID = regexp.MustCompile(`(?m)^  - 記憶庫目前的內容：.*（識別 (m-[0-9a-f]{16})，版本`)

func (w *life) remove(id string, b, c int) bool {
	// 對象是這個識別在記憶庫與隔離中的所有版本。
	var targets []*lifeEntry
	if e := w.byID(id); e != nil {
		targets = append(targets, e)
	}
	for _, x := range w.batches {
		if x.id == id {
			targets = append(targets, x.entries[0])
		}
	}
	w.did("%s", targets[0].name())
	record := w.quarantine()
	out := w.must(exitNeedsConfirm, "memory-purge", "--id", id)
	w.sameFiles("P5", "預覽", w.before)
	if w.quarantine() != record {
		w.fail("P5", "預覽不應變更復原內容")
	}
	code := field(w.t, out, "範圍代碼：")
	if b%3 == 0 { // 預覽之後使用者又改了其中一筆
		if e := w.byID(id); e != nil && e.kind != "history" {
			path := filepath.Join(w.f.library, filepath.FromSlash(e.path))
			write(w.t, path, strings.Replace(readFile(w.t, path), e.raw, strings.Replace(e.raw, "## "+e.title, "## "+e.title+"改", 1), 1))
			found, _ := w.sections()
			e.see(found[id])
			w.before = w.files()
			w.did("預覽後又修改")
			out = w.must(exitNeedsConfirm, "memory-purge", "--id", id, "--confirm", code)
			w.sameFiles("P5", "舊代碼", w.before)
			if fresh := field(w.t, out, "範圍代碼："); fresh == code {
				w.fail("P5", "範圍改變後代碼仍相同")
			} else {
				code = fresh
			}
		}
	}
	w.must(exitOK, "memory-purge", "--id", id, "--confirm", code)

	var listed []string
	clear, _, _ := strings.Cut(out, "無法由 Munin 清除")
	for _, m := range clearedID.FindAllStringSubmatch(clear, -1) {
		listed = append(listed, m[1])
	}
	all := stopped{}
	add := func(r stopped) {
		for _, e := range r.gone {
			if !slices.Contains(all.gone, e) {
				all.gone = append(all.gone, e)
			}
		}
		for _, c := range r.cuts {
			if !slices.ContainsFunc(all.cuts, func(x lifeCut) bool { return x.from == c.from && x.line == c.line }) {
				all.cuts = append(all.cuts, c)
			}
		}
		all.unsure = append(all.unsure, r.unsure...)
	}
	for _, target := range targets {
		add(stop(target, w.entries))
	}
	for _, e := range append(slices.Clone(targets), all.gone...) {
		w.barred = w.barred || e.source
	}
	touched := w.purged(targets, all)
	slices.Sort(listed)
	slices.Sort(touched)
	if touched = slices.Compact(touched); !slices.Equal(listed, touched) {
		w.fail("P5", "預覽列出 %v，實際移除 %v\n%s", listed, touched, out)
	}

	// 隔離中的同一內容也已清除，其他內容留著。
	var kept []*lifeBatch
	for _, x := range w.batches {
		if x.id == id {
			continue
		}
		if x.unsure { // 失效的標記也是那一筆的一部分，可能一併清除
			x.model = nil
		}
		var entries []*lifeEntry
		for _, e := range x.entries {
			whole := false
			for _, target := range targets {
				r := stop(target, []*lifeEntry{e})
				whole = whole || len(r.gone) > 0
				if len(r.cuts) > 0 {
					e.without(r.cuts[0].seq)
					x.model = nil
				}
				if len(r.unsure) > 0 {
					x.unsure, x.model = true, nil
				}
			}
			if whole {
				x.model = nil
				continue
			}
			entries = append(entries, e)
		}
		cuts := slices.DeleteFunc(slices.Clone(x.cuts), func(c lifeCut) bool {
			return slices.ContainsFunc(targets, func(t *lifeEntry) bool {
				return t.kind == "overview" && t.project == c.home.project && t.progressLine() == c.line || c.from == t.id || c.home.replaces == t.id
			})
		})
		if len(cuts) != len(x.cuts) {
			x.model = nil
		}
		if len(entries) > 0 && entries[0] != x.entries[0] {
			x.id = entries[0].id
		}
		x.entries, x.cuts = entries, cuts
		if len(entries) > 0 {
			kept = append(kept, x)
		}
	}
	w.batches = kept
	if _, out := w.run("memory-restore", "--id", id); !strings.Contains(out, "沒有可復原的") {
		w.fail("P3", "徹底刪除後不應能復原：\n%s", out)
	}
	return true
}

// purged 與 apply 相同，但一筆摘要可能同時移出幾個版本的進度。
func (w *life) purged(targets []*lifeEntry, r stopped) (touched []string) {
	cuts := map[string][]int{}
	for _, c := range r.cuts {
		cuts[c.from] = append(cuts[c.from], c.seq)
	}
	var single []lifeCut
	changed := map[string]func(e *lifeEntry, s lifeSection){}
	for _, c := range r.cuts {
		if len(cuts[c.from]) == 1 {
			single = append(single, c)
		}
	}
	r.cuts = single
	for id, seqs := range cuts {
		if len(seqs) == 1 {
			continue
		}
		e := w.byID(id)
		if len(seqs) == len(e.lines) && !e.fields {
			r.gone = append(r.gone, e)
			continue
		}
		changed[id] = func(e *lifeEntry, s lifeSection) {
			e.without(seqs...)
			w.lines("P2", e, s, e.texts())
			touched = append(touched, id)
		}
	}
	for _, target := range targets {
		if target.kind != "overview" || len(targets) == 1 {
			continue
		}
		for _, e := range r.unsure {
			if changed[e.id] == nil {
				changed[e.id] = func(e *lifeEntry, s lifeSection) {
					if s.raw != e.raw {
						touched = append(touched, e.id)
						e.lines = w.adopt(s).lines
					}
				}
			}
		}
	}
	if len(changed) == 0 {
		return w.apply(targets[0], r)
	}
	var gone []string
	for _, e := range r.gone {
		gone = append(gone, e.id)
	}
	for _, c := range single {
		if changed[c.from] == nil {
			changed[c.from] = func(e *lifeEntry, s lifeSection) {
				w.onlyCut(e, s, c.line)
				e.without(c.seq)
				touched = append(touched, e.id)
			}
		}
	}
	w.settle(gone, changed, nil)
	return append(touched, gone...)
}

func (w *life) reimport(_, _, _ int) bool {
	w.did("")
	if out := w.must(exitOK, "memory-import"); !strings.Contains(out, "待分類：0 項") {
		w.fail("P1", "遺忘或已保存的來源項目再次等待匯入：\n%s", out)
	}
	w.unchanged("P1", "重新匯入")
	return true
}

func (w *life) restricted(a, b, _ int) bool {
	e := w.pick(a, func(e *lifeEntry) bool { return e.project == w.f.idA })
	if e == nil {
		return false
	}
	w.did("後操作%s", e.name())
	w.must(exitOK, "memory-access", "--limit", "project:"+w.f.idA+"=isolated")
	record := w.quarantine()
	args := [][]string{{"memory-forget", "--id", e.id, "--seen", e.version()}, {"memory-purge", "--id", e.id}, {"memory-archive", "--id", e.id, "--seen", e.version()}}
	for _, x := range w.batches {
		if x.entries[0].project == w.f.idA {
			args = append(args, []string{"memory-restore", "--id", x.id}, []string{"memory-purge", "--id", x.id})
		}
	}
	for _, args := range args {
		if code, out := w.run(append(args, "--project", w.f.idB)...); code == exitOK || code == exitNeedsConfirm {
			w.fail("P5", "授權撤回後 %v 不應執行：\n%s", args, out)
		}
	}
	w.sameFiles("P5", "授權撤回後", w.before)
	if w.quarantine() != record {
		w.fail("P5", "授權撤回後不應變更復原內容")
	}
	w.must(exitOK, "memory-access", "--limit", "project:"+w.f.idA+"=read-write", "--confirm")
	return true
}

func (w *life) nextDay(_, _, _ int) bool {
	w.at = w.at.AddDate(0, 0, 1)
	w.did("")
	return true
}

func (w *life) expire(_, _, _ int) bool {
	w.at = w.at.AddDate(0, 0, 31)
	w.did("%d 批", len(w.batches))
	for _, b := range w.batches {
		w.barred = w.barred || slices.ContainsFunc(b.entries, func(e *lifeEntry) bool { return e.source })
	}
	if len(w.batches) > 0 {
		w.expired = w.batches[0].id
	}
	w.batches = nil
	w.must(exitOK, "memory-restore")
	w.unchanged("P2", "期滿")
	if w.quarantine() != "" {
		w.fail("P1", "期滿後不應留下復原內容")
	}
	return true
}
