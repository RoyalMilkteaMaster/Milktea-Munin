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
	"testing/cryptotest"
	"time"

	"milktea-munin/memory"
)

// 這份檔案以固定種子產生操作序列，驗證封存、遺忘、復原與徹底刪除在每一步都成立的性質。
//
// 預期結果由操作歷史推導：life 記下 Munin 每次寫入每日摘要後觀察到的內容，以及每一行的每次出現由誰寫入、
// 在哪一筆、是否隔離中。一筆現在與記下的內容相同才算 Munin 的，任何命令改寫過不相同的一筆，之後都是使用者的。
// 只透過命令操作，並自行解析檔案、復原紀錄與計算版本，不使用正式的解析器與歸屬判定，也不計算 progress_sum。
//   - P1 遺忘後，含目前進度的 Munin 摘要整筆與其衍生內容停止供應，對話的索引、主題與原文也不再提供，輸出列出每一行，以及仍讀得到進度的其他條目。
//   - P2 使用者的一筆整筆不變，沒有要處理的條目逐位元組不變。
//   - P3 期間沒有變動時復原後整個記憶庫逐位元組相同，有變動時雙方內容都在。
//   - P4 進度只追加到 Munin 的一筆，改寫不會讓使用者的一筆變回 Munin 的。
//   - P5 預覽不變更資料，實際清除與預覽相同，範圍改變後舊代碼無效。
//   - P7 歸屬資訊每筆最多一個，不能跨條目比對，改寫後與實際的歸屬一致。
//   - P8 兩個狀態目錄共用一個記憶庫時，兩邊的判定相同。
//
// 識別也以固定的種子產生，同一條序列每次執行的過程都相同。指定文件的識別另由路徑計算，失敗時會印出當時的家目錄，
// 以 MUNIN_TEST_HOME 指定同一個位置就能重播出逐位元組相同的檔案。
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
	t.Log("實際發生的次數", lifeSeen)
}

// lifeSeen 計算各種結果發生的次數，確認操作序列真的走到要驗證的情況。
var lifeSeen = map[string]int{}

// 任意兩種操作相鄰時也都成立。之前先備妥摘要、候選與隔離中的內容，每種操作才有對象。
func TestLifecycleKeepsItsPromisesForEveryPair(t *testing.T) {
	for i, first := range lifeKinds {
		for j, second := range lifeKinds {
			t.Run(first.name+"/"+second.name, func(t *testing.T) {
				// 前面的操作，最後的遺忘留在隔離中。相鄰的兩種操作需要特定的對象時，換掉其中幾項。
				before, tries := []string{"更新進度", "更新進度", "保存摘要", "建立候選", "封存切換", "更新進度", "遺忘"}, 40
				undo := 0
				for _, name := range []string{first.name, second.name} {
					if name == "改回原樣" { // 每次都要有一筆改過的摘要
						before[4-2*undo], tries = "手動修改", 200*(undo+1)
						undo++
					}
				}
				switch {
				case first.name == "復原" && second.name == "復原": // 多備一批
					before[4] = "遺忘"
				case first.name == "切換狀態目錄" && second.name == "復原": // 兩邊各有一批
					before[2], before[3] = "遺忘", "切換狀態目錄"
				}
				if first.name == "調整索引範圍" || second.name == "調整索引範圍" { // 先有一筆對話的索引，之後不換到另一邊
					if before[0] = "匯入對話"; first.name == "切換狀態目錄" {
						before[1] = "切換狀態目錄"
					}
				}
				talked := first.name == "遺忘" && second.name == "重新匯入" // 遺忘的須是對話，之後才會續談
				if talked {
					before[0], tries = "匯入對話", 200
				}
				for try := range tries { // 選到沒有適用對象的參數時換一組，兩種操作都須實際執行
					r := rand.New(rand.NewSource(int64(try*1000 + i*len(lifeKinds) + j)))
					var ops []lifeOp
					for _, name := range slices.Concat(before, []string{first.name, second.name, "遺忘概覽", "復原", "徹底刪除概覽"}) {
						kind := lifeKind(name)
						ops = append(ops, lifeOp{kind, r.Intn(1 << 16), r.Intn(1 << 16), r.Intn(1<<15)*2 + 1})
					}
					trail := checkLife(t, ops)
					if t.Failed() || strings.HasPrefix(trail[7]+" ", first.name+" ") && strings.HasPrefix(trail[8]+" ", second.name+" ") && !(talked && strings.Contains(trail[8], "其中 0 個")) {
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
	home := w.f.home
	for fewest := 0; fewest != len(ops); { // 重複拿掉不影響失敗的操作，直到不能再少
		fewest = len(ops)
		for i := len(ops) - 1; i >= 0; i-- {
			fewer := slices.Delete(slices.Clone(ops), i, i+1)
			if other, again := playLife(t, fewer); again != nil && again.rule == failed.rule {
				ops, w, failed = fewer, other, again
			}
		}
	}
	t.Errorf("%s 違反 %s：%s\n重播：MUNIN_LIFE_SEEDS=%s MUNIN_TEST_HOME=%s go test ./cmd/munin -run '%s$'\n最小操作序列：\n  %s\n最後一步的檔案差異：\n%s", t.Name(), failed.rule, failed.text, os.Getenv("MUNIN_LIFE_SEEDS"), home, t.Name(), strings.Join(w.trail, "\n  "), w.diff())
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
	{"手動修改", 11, (*life).hand},
	{"改回原樣", 3, (*life).undo},
	{"匯入", 1, (*life).imports},
	{"匯入對話", 2, (*life).chat},
	{"匯入併入摘要", 2, (*life).merge},
	{"合併的來源部分排除", 1, (*life).coalesced},
	{"調整索引範圍", 1, (*life).rescope},
	{"起始標記", 1, (*life).sealed},
	{"保存同名同文", 2, (*life).again},
	{"切換狀態目錄", 2, (*life).another},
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
	cryptotest.SetGlobalRandom(t, 13)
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

// lifeLine 是正文的一行。own 是由實際追加觀察到的 Munin 進度。
// seq 是這一行每次出現的識別，文字相同的另一行與另一次寫入都不同。
type lifeLine struct {
	text string
	own  bool
	seq  int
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
	sources                                          []string // 匯入來源的項目
	lines                                            []lifeLine
	wrote                                            *lifeWrote // Munin 寫入整筆後，還沒有任何命令改寫過不相同的內容
	last                                             *lifeWrote // Munin 最後一次寫入整筆的內容，只用來手動改回
	marked                                           bool       // 註解中應有歸屬資訊
	copied                                           bool       // 手動複製而來，歸屬資訊與原本的一筆相同
}

// lifeWrote 是 Munin 寫入整筆每日摘要後，由檔案觀察到的內容。
type lifeWrote struct {
	id, project, heading string
	lines                []string
}

func (e *lifeEntry) clone() *lifeEntry {
	c := *e
	c.lines = slices.Clone(e.lines)
	return &c
}

func headingOf(raw string) string {
	line, _, _ := strings.Cut(raw, "\n")
	return strings.TrimSuffix(line, "\r")
}

// mine 表示這一筆現在仍與 Munin 寫入時相同，註解也沒有它不會寫入的欄位。
func (e *lifeEntry) mine() bool {
	if e.wrote == nil || !e.marked || e.kind != "daily" || e.id != e.wrote.id || headingOf(e.raw) != e.wrote.heading || !slices.Equal(e.texts(), e.wrote.lines) {
		return false
	}
	found, _ := parseSections(e.path, e.raw)
	for name := range found[0].fields {
		if !slices.Contains(lifeFields, name) {
			return false
		}
	}
	for _, name := range []string{"scope", "sources"} {
		var tags []string
		_ = json.Unmarshal(found[0].fields[name], &tags)
		if !slices.Equal(tags, []string{"project:" + e.wrote.project}) {
			return false
		}
	}
	return e.status == "active" || e.status == "archived"
}

// lifeBatch 是一次遺忘。entries 的第一筆是遺忘的對象。
type lifeBatch struct {
	id            string
	at            time.Time
	entries       []*lifeEntry
	before, after map[string]string
	model         []*lifeEntry // 遺忘前的條目，之後的清除影響到這一批時為 nil
	beside        []string     // 曾與遺忘的對象同時使用的同名條目
}

// lifeState 是一個狀態目錄。兩個狀態目錄共用一個記憶庫，隔離中的內容與來源排除各自分開。
type lifeState struct {
	root    string
	batches []*lifeBatch
	barred  map[string]bool // 內容已徹底刪除或期滿的來源，之後一直排除
	expired string          // 最近一次期滿的遺忘
}

type life struct {
	t       *testing.T
	f       importFixture
	at      time.Time
	entries []*lifeEntry
	lifeState
	other   lifeState         // 另一個狀態目錄
	written map[string]string // 各檔案的手寫段落
	serial  int
	trail   []string
	before  map[string]string // 這一步以前的檔案
	shared  string            // 違反 P7，留到最後才回報，不遮住其他失敗
	topics  map[string]string // 各對話的主題，以來源為鍵
	chats   map[string]lifeChat
	lifted  string // 移除過索引範圍的狀態目錄，另一邊匯入時會加回，因此之後只在這裡匯入
	wider   string // 這一步改變範圍的索引
}

// lifeChat 是一個合成的對話檔。
type lifeChat struct{ path, topic, day, root string } // root 是匯入它的狀態目錄

func newLife(t *testing.T) *life {
	f, _ := chatDecision(t)
	w := &life{t: t, f: f, at: time.Date(2026, 3, 2, 9, 0, 0, 0, time.Local), written: map[string]string{}, topics: map[string]string{}, chats: map[string]lifeChat{}}
	now = func() time.Time { return w.at }
	t.Cleanup(func() { now = time.Now })
	sections, hand := w.sections()
	w.written = hand
	for _, id := range slices.Sorted(maps.Keys(sections)) {
		w.entries = append(w.entries, w.adopt(sections[id]))
	}
	slices.SortStableFunc(w.entries, func(a, b *lifeEntry) int { return strings.Compare(a.kind+a.path, b.kind+b.path) })
	w.lifeState = lifeState{root: f.path(".munin"), barred: map[string]bool{}}
	w.other = lifeState{root: f.path("other", ".munin"), barred: map[string]bool{}}
	if err := os.CopyFS(w.other.root, os.DirFS(w.root)); err != nil {
		t.Fatal(err)
	}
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
	data, _ := os.ReadFile(filepath.Join(w.root, "forgotten.json"))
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
	at                                  int // comment 在 raw 中的位置，標題與正文可能有相同的文字
	fields                              map[string]json.RawMessage
}

// annotated 是把註解換成 comment 之後的 raw。
func (s lifeSection) annotated(comment string) string {
	return s.raw[:s.at] + comment + s.raw[s.at+len(s.comment):]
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
	known := []string{"id", "kind", "scope", "sources", "status", "level", "reason", "time", "exceptions", "replaces", "index"}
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

// lifeFields 是 project-update 寫入的欄位。
var lifeFields = []string{"id", "kind", "scope", "sources", "status", "progress_sum"}

// lifeEmpties 是 project-update 不會寫入的每一個已知欄位的空值。欄位存在就是使用者的改動。
var lifeEmpties = []string{`"level":""`, `"level":null`, `"reason":""`, `"reason":null`, `"time":""`, `"time":null`, `"exceptions":[]`, `"exceptions":null`, `"replaces":""`, `"replaces":null`}

// lifeName 是註解中的已知欄位。
var lifeName = regexp.MustCompile(`"(?:id|kind|scope|sources|status|level|reason|time|exceptions|replaces|progress_sum)"\s*:`)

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
			at := len(s.raw) - len(rest)
			rest = after
			if first {
				s.title = strings.TrimSpace(line[2:])
				continue
			}
			if place := lifeComment.FindStringSubmatchIndex(line); place != nil {
				m := []string{"", line[place[2]:place[3]]}
				s.at = at + place[2]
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

// sections 解析全部條目。hand 是各檔案的手寫段落依序相接的原文，只去掉最尾端連續的 CR 與 LF：在檔案結尾新增一筆時會補上分隔的空行。
// 因此最後一段手寫結尾的換行沒有核對，不論它後面是否還有條目。其他手寫段落的每個位元組都會核對。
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
	e := &lifeEntry{id: s.id, kind: strings.ToLower(s.text("kind")), replaces: s.text("replaces")}
	for _, line := range textLines(s.body) {
		e.lines = append(e.lines, lifeLine{text: line})
	}
	number(e.lines)
	e.see(s)
	return e
}

var lifeSource = regexp.MustCompile(`^(?:document|[a-z]+-chat):[^@]+`)

func (e *lifeEntry) see(s lifeSection) {
	e.path, e.raw, e.status, e.title, e.project, e.sources = s.path, s.raw, s.text("status"), s.title, "", nil
	var scope, sources []string
	_ = json.Unmarshal(s.fields["scope"], &scope)
	for _, tag := range scope {
		if id, ok := strings.CutPrefix(tag, "project:"); ok {
			e.project = id
		}
	}
	_ = json.Unmarshal(s.fields["sources"], &sources)
	for _, source := range sources {
		if id := lifeSource.FindString(source); id != "" {
			e.sources = append(e.sources, id)
		}
	}
}

func (e *lifeEntry) texts() (lines []string) {
	for _, l := range e.lines {
		lines = append(lines, l.text)
	}
	return lines
}

func (e *lifeEntry) count(text string) (n int) {
	for _, l := range e.lines {
		if l.text == text {
			n++
		}
	}
	return n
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

// rewritten 是以 texts 改寫正文之後的各行，依出現的順序對應原本的每一次出現，其餘是使用者寫的。
func (e *lifeEntry) rewritten(texts []string) (lines []lifeLine) {
	old := slices.Clone(e.lines)
	for _, text := range texts {
		l := lifeLine{text: text}
		if i := slices.IndexFunc(old, func(l lifeLine) bool { return l.text == text }); i >= 0 {
			l = old[i]
			old = slices.Delete(old, i, i+1)
		}
		lines = append(lines, l)
	}
	return number(lines)
}

// clashes 表示更正 e 以後，同一天有兩份使用者的同名摘要，須另取標題。更正過的都是使用者的。
// 標題沒有改變，原本也是使用者的時，兩份早就並存，仍可以更正。
func (w *life) clashes(e *lifeEntry, title string) bool {
	return (title != e.title || e.mine()) && slices.ContainsFunc(w.entries, func(x *lifeEntry) bool {
		return x != e && usable(x) && !x.mine() && x.title == title && x.project == e.project && filepath.Base(x.path) == filepath.Base(e.path)
	})
}

// amend 執行一次更正或採用。應拒絕時確認沒有變更並回傳否。
func (w *life) amend(e *lifeEntry, title string, args ...string) bool {
	clash := w.clashes(e, title)
	code, out := w.run(args...)
	if code != exitOK && code != exitUsage || clash != (code == exitUsage) {
		w.fail("既有行為", "munin %q 結束碼 %d，應拒絕 %v\n%s", args, code, clash, out)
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
// fresh 接受新出現的條目，其他條目與手寫段落都必須逐位元組不變，包含結尾的換行，唯一的例外見 separated。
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
			was, before := e.mine(), e.raw
			if s.title == e.title && headingOf(s.raw) != headingOf(e.raw) {
				w.fail("P2", "%s 沒有要修改標題，標題行應不變：%q → %q", e.name(), headingOf(e.raw), headingOf(s.raw))
			}
			w.fields(e, s, gone)
			check(e, s)
			if e.see(s); strings.TrimRight(before, "\r\n") != strings.TrimRight(e.raw, "\r\n") { // 改寫過，不相同的從此是使用者的
				if !was || !e.mine() {
					e.wrote = nil
				}
				e.marked = e.wrote != nil
			}
		case s.path != e.path || s.raw != e.raw && !w.separated(e.path, e.raw, s.raw):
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

// separated 表示 now 只比 raw 多了分隔的換行：raw 原本在檔案結尾，現在後面緊接著以前沒有的一筆，
// 而且多出的正好讓兩筆之間有一個空行，換行寫法與檔案相同。
func (w *life) separated(path, raw, now string) bool {
	before, after := w.before[path], w.files()[path]
	if !strings.HasSuffix(before, raw) || !strings.HasPrefix(after, strings.TrimSuffix(before, raw)+now) {
		return false
	}
	next, _ := parseSections(path, after[len(before)-len(raw)+len(now):])
	if len(next) == 0 || next[0].raw == "" || strings.Contains(before, `"id":"`+next[0].id+`"`) {
		return false
	}
	newline, text := "\n", strings.TrimRight(raw, "\r\n")
	if strings.Contains(before, "\r\n") {
		newline = "\r\n"
	}
	return now == raw+strings.Repeat(newline, max(0, 2-strings.Count(raw[len(text):], "\n")))
}

// 只有緊接著新增一筆時才接受多出的換行，數量與寫法也要正好。
func TestSeparatedNeedsTheNewEntryAndTheExactGap(t *testing.T) {
	w := newLife(t)
	const path = "daily/2026-01-05.md"
	raw := strings.TrimRight(item(0xa1, "甲", "daily", `"global"`, "active", "", "- 甲"), "\n")
	next := item(0xa2, "乙", "daily", `"global"`, "active", "", "- 乙")
	for _, c := range []struct {
		before, now, after string
		want               bool
	}{
		{raw, raw + "\n\n", next, true},
		{raw + "\n", raw + "\n\n", next, true},
		{raw + "\n\n", raw + "\n\n", next, true},
		{raw, raw + "\n", "", false},
		{raw, raw + "\n\n", "", false},
		{raw, raw + "\n\n\n\n", next, false},
		{raw, raw + "\n", next, false},
		{raw, raw + "\r", "", false},
		{raw, raw + "\r\n\r\n", next, false},
		{raw + "\n", raw + "\n\n", "## 手寫\n", false},
		{raw + "\n", raw + "\n\n", strings.Replace(next, "a2", "a1", 1), false},
	} {
		w.before = map[string]string{path: c.before}
		write(t, filepath.Join(w.f.library, filepath.FromSlash(path)), c.now+c.after)
		if got := w.separated(path, c.before, c.now); got != c.want {
			t.Errorf("%q → %q：%v，應為 %v", c.before, c.now+c.after, got, c.want)
		}
	}
	crlf := strings.ReplaceAll(raw, "\n", "\r\n") + "\r\n"
	w.before = map[string]string{path: crlf}
	write(t, filepath.Join(w.f.library, filepath.FromSlash(path)), crlf+"\r\n"+next)
	if !w.separated(path, crlf, crlf+"\r\n") || w.separated(path, crlf, crlf+"\n") {
		t.Error("換行寫法應與檔案相同")
	}
}

// fields 核對改寫的這一筆 e 的註解：沒有宣稱要改的欄位值都不變，多出的欄位只能來自採用的候選。來源可以增加，狀態與歸屬資訊另外核對，
// 已知欄位的空值與沒有這一欄相同。註解會重新編碼，因此這裡只核對值，不核對空白、欄位順序與跳脫的寫法，也不核對這一筆結尾的換行。
// 標題行由 settle 逐位元組核對，正文由各操作逐行核對。
func (w *life) fields(e *lifeEntry, s lifeSection, gone []string) {
	found, _ := parseSections(e.path, e.raw)
	adopted := func(name string, value json.RawMessage) bool {
		return slices.ContainsFunc(gone, func(id string) bool {
			from, _ := parseSections(e.path, w.byID(id).raw)
			var old, now bytes.Buffer
			_ = json.Compact(&old, from[0].fields[name])
			_ = json.Compact(&now, value)
			return old.String() == now.String()
		})
	}
	for name, value := range s.fields {
		if name != "progress_sum" && found[0].fields[name] == nil && !adopted(name, value) {
			w.fail("P2", "%s 多出欄位 %q：%s", e.name(), name, value)
		}
	}
	for name, value := range found[0].fields {
		var old, now bytes.Buffer
		_ = json.Compact(&old, value)
		_ = json.Compact(&now, s.fields[name])
		switch {
		case name == "status" || name == "progress_sum" || old.String() == now.String():
		case name == "scope" && e.id == w.wider:
		case s.fields[name] == nil && slices.Contains(lifeEmpties, quoted(name)+":"+old.String()):
		case name == "sources":
			var was, is []string
			_, _ = json.Unmarshal(value, &was), json.Unmarshal(s.fields[name], &is)
			if slices.ContainsFunc(was, func(source string) bool { return !slices.Contains(is, source) }) {
				w.fail("P2", "%s 的來源減少：%q → %q", e.name(), was, is)
			}
		default:
			w.fail("P2", "%s 沒有要修改 %q，值應不變：%s → %s", e.name(), name, value, s.fields[name])
		}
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

// onlySum 要求 s 與 e 的原文只差註解中的歸屬資訊，其他位元組都相同。
func (w *life) onlySum(e *lifeEntry, s lifeSection) {
	old, _ := parseSections(e.path, e.raw)
	was := old[0]
	delete(was.fields, "progress_sum")
	if !maps.EqualFunc(was.fields, s.fields, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }) {
		w.fail("P4", "%s 的其他欄位改變：\n前 %s\n後 %s", e.name(), was.comment, s.comment)
	}
	head := 0
	for head < len(s.comment) && head < len(was.comment) && s.comment[head] == was.comment[head] {
		head++
	}
	if !strings.HasSuffix(was.comment, s.comment[head:]) || was.annotated(s.comment) != s.raw {
		w.fail("P2", "%s 不只移除一段註解：\n前 %q\n後 %q", e.name(), e.raw, s.raw)
	}
}

// always 核對與操作無關、每一步都須成立的性質。
func (w *life) always() {
	sections, _ := w.sections()
	owners := map[string]string{}
	for _, e := range w.entries {
		marks := sections[e.id].marks()
		if len(marks) != map[bool]int{true: 1}[e.marked] && w.shared == "" {
			w.shared = fmt.Sprintf("%s 有 %d 個歸屬資訊，應有 %v：\n%s", e.name(), len(marks), e.marked, e.raw)
		}
		for _, mark := range marks {
			if other, ok := owners[mark]; ok && !e.copied && !w.byID(other).copied && w.shared == "" {
				w.shared = fmt.Sprintf("歸屬資訊 %s 同時出現在 %s 與 %s，可以跨條目比對內容", mark, other, e.id)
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
	barred := maps.Clone(w.barred)
	for _, b := range w.batches {
		for _, e := range b.entries {
			for _, id := range e.sources {
				barred[id] = true
			}
		}
	}
	var record map[string]struct{ Excluded bool }
	data, _ := os.ReadFile(filepath.Join(w.root, "import-record.json"))
	_ = json.Unmarshal(data, &record)
	maps.DeleteFunc(record, func(_ string, item struct{ Excluded bool }) bool { return !item.Excluded })
	if !slices.Equal(slices.Sorted(maps.Keys(record)), slices.Sorted(maps.Keys(barred))) {
		w.fail("P3", "來源排除應為 %v：\n%s", barred, data)
	}

	// 排除的對話在這個狀態目錄不提供主題與原文，也沒有索引。
	for _, id := range slices.Sorted(maps.Keys(w.topics)) {
		if !barred[id] {
			continue
		}
		if _, out := w.run("memory-search", "--deep", "--project", w.f.idA, "選用方案"); strings.Contains(out, w.topics[id]) {
			w.fail("P1", "遺忘後仍查得到對話的主題 %q：\n%s", w.topics[id], out)
		}
		if code, out := w.run("memory-history", "--project", w.f.idA, id); code != exitUsage || strings.Contains(out, w.topics[id]) {
			w.fail("P1", "遺忘後不應提供對話的原文，結束碼 %d：\n%s", code, out)
		}
		if strings.Contains(string(data), w.topics[id]) {
			w.fail("P1", "匯入紀錄仍有遺忘的主題：\n%s", data)
		}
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
	for _, b := range slices.Concat(w.batches, w.other.batches) {
		for _, e := range b.entries {
			place("隔離中的"+e.name(), e.lines)
		}
	}
	w.checkBatches(w.quarantined())
}

// lifeStored 是復原紀錄中的一次遺忘。
type lifeStored struct {
	ID       string
	At       time.Time
	Excluded []string
	Items    []struct {
		Path, Text, Rest string
		At               int
	}
}

func (w *life) quarantined() (stored []lifeStored) {
	if data := w.quarantine(); data != "" {
		if err := json.Unmarshal([]byte(data), &stored); err != nil {
			w.fail("P6", "復原內容無法讀取：%v", err)
		}
		for _, one := range stored { // Windows 以 \ 保存位置
			for i := range one.Items {
				one.Items[i].Path = filepath.ToSlash(one.Items[i].Path)
			}
		}
	}
	return stored
}

// checkBatches 逐批核對復原紀錄的對象、時間、內容與順序。之後沒有再變動的一批，
// 另以紀錄中的位置由移出後的檔案自行重建，須與遺忘前逐位元組相同。
func (w *life) checkBatches(stored []lifeStored) {
	if len(stored) != len(w.batches) {
		w.fail("P5", "應有 %d 批復原內容，實際 %d 批", len(w.batches), len(stored))
	}
	for i, b := range w.batches {
		f := stored[i]
		if f.ID != b.id || !f.At.Equal(b.at) {
			w.fail("P5", "第 %d 批應為 %s（%v），實際 %s（%v）", i+1, b.id, b.at, f.ID, f.At)
		}
		var got, want []string
		for _, item := range f.Items {
			got = append(got, item.Path+" "+strings.TrimRight(item.Text, "\r\n"))
		}
		for _, e := range b.entries {
			want = append(want, e.path+" "+strings.TrimRight(e.raw, "\r\n"))
		}
		if len(got) == 0 {
			w.fail("P5", "第 %d 批沒有遺忘的對象", i+1)
		}
		slices.Sort(got[1:]) // 對象在最前，其他的順序由下面的重建核對
		slices.Sort(want[1:])
		if !slices.EqualFunc(got, want, func(a, b string) bool { return strings.ReplaceAll(a, "\ufeff", "") == b }) {
			w.fail("P5", "第 %d 批的內容應為\n%q\n實際\n%q", i+1, want, got)
		}
		if b.model == nil {
			continue
		}
		files := maps.Clone(b.after)
		for _, item := range slices.Backward(f.Items) {
			text := files[item.Path]
			files[item.Path] = text[:item.At] + item.Text + text[item.At:]
		}
		if !maps.Equal(files, b.before) {
			w.fail("P5", "第 %d 批的紀錄不能重建遺忘前的檔案：\n%q\n應為\n%q", i+1, files, b.before)
		}
	}
}

var lifeShown = regexp.MustCompile(`識別 (m-[0-9a-f]{16})；版本 ([0-9a-f]{64})）`)

// reads 確認由公開命令取得的識別、版本與內容，和模型中的條目相同。
func (w *life) reads(text string) {
	args, shown, out := []string{"memory-search", "--budget", "9999999", "--deep", "--project", w.f.idA}, map[string]bool{}, "未顯示"
	for strings.Contains(out, "未顯示") { // 還有沒列出的內容時續讀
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
		if e.count("- "+text) > 0 && (e.project == w.f.idA || e.kind == "preference") && !shown[e.id] {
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
	already := false
	var target *lifeEntry // 檔案中第一筆 Munin 的
	for _, e := range w.entries {
		if e.kind != "daily" || e.project != project || e.status != "active" || e.path != today {
			continue
		}
		already = already || e.count(line) > 0
		if e.mine() && (target == nil || strings.Index(w.before[today], e.raw) < strings.Index(w.before[today], target.raw)) {
			target = e
		}
	}
	w.must(exitOK, args...)

	added := func(e *lifeEntry, s lifeSection) {
		w.lines("P4", e, s, append(e.texts(), line))
		e.lines = number(append(e.lines, lifeLine{text: line, own: true}))
		e.wrote = &lifeWrote{e.id, project, headingOf(s.raw), e.texts()}
		e.last, e.marked = e.wrote, true
	}
	fresh := !same && !already && target == nil
	changed := map[string]func(e *lifeEntry, s lifeSection){}
	if overview != nil {
		changed[overview.id] = func(e *lifeEntry, s lifeSection) { e.lines = w.adopt(s).lines }
	}
	if target != nil && !same && !already {
		changed[target.id] = added
	}
	w.settle(nil, changed, func(s lifeSection) *lifeEntry {
		e := w.adopt(s)
		if e.kind == "daily" && e.project == project && s.path == today && fresh {
			fresh, e.lines = false, nil
			added(e, s)
			return e
		}
		if e.kind == "overview" && overview == nil {
			return e
		}
		return nil
	})
	if fresh {
		w.fail("P4", "進度 %q 沒有寫入當日摘要", line)
	}
	if _, out := w.run("memory-search", "--project", project, text); !strings.Contains(out, line) && !strings.Contains(out, "未顯示") && !same { // 超過讀取額度的由 reads 核對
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
			if !l.own {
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
		e.lines = e.rewritten(texts)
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
		e.lines = copied.rewritten(texts)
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
	if target.project != p.project { // 手動換了專案，候選不再適用
		w.did("（專案不同）")
		w.must(exitNeedsConfirm, args...)
		w.unchanged("P2", "專案不同時")
		return true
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
	if !w.amend(target, p.title, args...) {
		return true
	}
	w.settle(append(w.twins(target, p, extra), p.id), map[string]func(e *lifeEntry, s lifeSection){target.id: func(e *lifeEntry, s lifeSection) {
		w.lines("P2", e, s, p.texts())
		e.lines = p.lines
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
	file := readFile(w.t, w.place(e))
	section, _ := parseSections(e.path, e.raw)
	s := section[0]
	newline := "\n"
	if strings.Contains(e.raw, "\r\n") {
		newline = "\r\n"
	}
	own := slices.IndexFunc(e.lines, func(l lifeLine) bool { return l.own })
	x := lifeLine{text: w.current(e.project, c)}
	lines := slices.Clone(e.lines)
	w.serial++
	mine := lifeLine{text: fmt.Sprintf("- 手寫%d", w.serial)}
	part := s.comment[max(0, strings.LastIndex(s.comment, ",")):] // 註解的最後一欄。更多欄位時會被當成另一個條目註解
	kinds := []string{"結尾加一行", "結尾加兩個小標題與相同的行", "開頭加一行", "刪除 Munin 的行", "縮排 Munin 的行", "移動 Munin 的行",
		"改寫 Munin 的行", "Munin 的行尾加空白", "複製 Munin 的行到另一筆",
		"註解加空白", "註解換欄位順序並加自訂欄位", "格式化註解並加自訂欄位", "註解欄名改大小寫", "範圍與來源換成另一個專案",
		"標題行尾加全形空白", "標題前多一個空白", "只改標題", "標題後加空行", "混合換行",
		"標題加入這筆註解的文字", "正文加入這筆註解的文字", "另一筆的標題加入這筆註解的文字", "另一筆的正文加入這筆註解的文字",
		"新增已知欄位的空值", "新增未知欄位的空值",
		"換行格式", "範圍改成無法辨識", "檔案結尾加入寫壞的條目", "檔案開頭手寫", "檔案開頭加 BOM", "檔案結尾去掉換行", "複製整筆並換識別"}
	kind := kinds[b%len(kinds)]
	// 標題或正文超過讀取額度時本來就只顯示一部分，因此註解不能太長，標題也只加入一次。
	titled := func(x *lifeEntry) bool { return strings.Contains(x.title, " munin ") }
	if strings.Contains(kind, "加入這筆註解") && (len(part) > 600 || strings.Contains(kind, "標題") && slices.ContainsFunc(w.entries, titled)) {
		return false
	}
	w.did("%s：%s", e.name(), kind)
	heading, rest, _ := strings.Cut(e.raw, "\n")
	heading = strings.TrimSuffix(heading, "\r")
	end := e.raw[len(heading) : len(e.raw)-len(rest)]
	raw, comment, copied := e.raw, s.comment, (*lifeEntry)(nil)
	switch kind {
	case "結尾加一行":
		lines = append(lines, mine)
	case "結尾加兩個小標題與相同的行":
		lines = append(lines, lifeLine{text: "### API"}, x, lifeLine{text: "### UI"}, x, mine)
	case "開頭加一行":
		lines = append([]lifeLine{mine}, lines...)
	case "刪除 Munin 的行", "縮排 Munin 的行", "移動 Munin 的行", "改寫 Munin 的行", "Munin 的行尾加空白":
		if own < 0 || kind == "刪除 Munin 的行" && len(lines) == 1 {
			return false
		}
		moved := lines[own]
		switch kind {
		case "刪除 Munin 的行":
			lines = slices.Delete(lines, own, own+1)
		case "縮排 Munin 的行":
			lines = append([]lifeLine{mine}, lines...)
			lines[own+1] = lifeLine{text: "  " + moved.text}
		case "移動 Munin 的行":
			lines = append([]lifeLine{moved, mine}, slices.Delete(lines, own, own+1)...)
		case "改寫 Munin 的行":
			lines[own] = lifeLine{text: w.line(slices.Index(lifeTexts, moved.text[2:]) + 1)}
		case "Munin 的行尾加空白":
			lines[own] = lifeLine{text: moved.text + "  "}
		}
	case "複製 Munin 的行到另一筆":
		other := w.pick(c, func(x *lifeEntry) bool { return x.kind == "daily" && x != e && x.path == e.path })
		if own < 0 || other == nil {
			return false
		}
		text := strings.TrimRight(other.raw, "\r\n")
		file = strings.Replace(file, other.raw, text+newline+e.lines[own].text+other.raw[len(text):], 1)
		other.lines = number(append(other.lines, lifeLine{text: e.lines[own].text}))
	case "標題加入這筆註解的文字":
		raw = heading + " munin " + part + " --> 我的註記" + end + rest
	case "正文加入這筆註解的文字":
		lines = append(lines, lifeLine{text: "munin " + part + " -->"}, mine)
	case "另一筆的標題加入這筆註解的文字", "另一筆的正文加入這筆註解的文字":
		other := w.pick(c, func(x *lifeEntry) bool { return x.kind == "daily" && x != e && x.path == e.path })
		if other == nil {
			return false
		}
		copy, text := "munin "+part+" -->", strings.TrimRight(other.raw, "\r\n")
		if kind == "另一筆的標題加入這筆註解的文字" {
			title := headingOf(other.raw)
			file = strings.Replace(file, other.raw, title+" "+copy+other.raw[len(title):], 1)
		} else {
			file = strings.Replace(file, other.raw, text+newline+copy+other.raw[len(text):], 1)
			other.lines = number(append(other.lines, lifeLine{text: copy}))
		}
	case "新增已知欄位的空值", "新增未知欄位的空值":
		empties := lifeEmpties
		if kind == "新增未知欄位的空值" {
			empties = nil
			for _, value := range []string{`""`, "[]", "{}", "null", "0", "false"} {
				empties = append(empties, `"custom":`+value)
			}
		}
		field := empties[c%len(empties)]
		name, _, _ := strings.Cut(strings.TrimPrefix(field, `"`), `"`)
		if s.fields[name] != nil {
			return false
		}
		w.did("%s", field)
		comment = comment[:len(comment)-1] + "," + field + "}"
	case "註解加空白":
		comment = spaced(comment)
	case "註解換欄位順序並加自訂欄位":
		comment = shuffled(s)
	case "格式化註解並加自訂欄位":
		comment = spaced(shuffled(s))
	case "註解欄名改大小寫":
		comment = lifeName.ReplaceAllStringFunc(comment, strings.ToUpper)
	case "範圍與來源換成另一個專案":
		other := w.f.idA
		if e.project == other {
			other = w.f.idB
		}
		comment = strings.ReplaceAll(comment, "project:"+e.project, "project:"+other)
	case "範圍改成無法辨識":
		comment = strings.ReplaceAll(comment, `"project:`+e.project, `"projcet:`+e.project)
	case "檔案結尾加入寫壞的條目": // 讀取不提供，也沒有任何命令會改寫
		file = strings.TrimRight(file, "\r\n") + newline + newline + "## 寫壞" + newline + `<!-- munin {"id":"m-00000000000000ff","scope":["project:` + e.project + `"]` + newline + x.text + newline
	case "標題行尾加全形空白":
		raw = heading + "\u3000" + end + rest
	case "標題前多一個空白":
		raw = "## " + heading[2:] + end + rest
	case "只改標題":
		raw = heading + "改" + end + rest
	case "標題後加空行":
		raw = heading + end + newline + rest
	case "混合換行":
		raw = heading + "\r\n" + rest
	case "換行格式":
		file = strings.ReplaceAll(file, "\r\n", "\n")
		if newline == "\n" {
			file = strings.ReplaceAll(file, "\n", "\r\n")
		}
	case "檔案開頭手寫":
		file = "手寫前言" + newline + newline + strings.TrimPrefix(file, "\ufeff")
	case "檔案開頭加 BOM":
		file = "\ufeff" + strings.TrimPrefix(file, "\ufeff")
	case "檔案結尾去掉換行":
		file = strings.TrimRight(file, "\r\n")
	case "複製整筆並換識別":
		copied = e.clone()
		copied.id, copied.copied = fmt.Sprintf("m-%016x", 0xc0000+w.serial), true
		for i := range copied.lines {
			copied.lines[i].seq = 0
		}
		number(copied.lines)
		file = strings.TrimRight(file, "\r\n") + newline + newline + s.annotated(strings.Replace(s.comment, e.id, copied.id, 1))
	}
	if !slices.Equal(lines, e.lines) {
		e.lines = number(lines)
		raw = e.raw[:s.at] + comment + " -->" + newline + strings.Join(e.texts(), newline) + e.raw[len(strings.TrimRight(e.raw, "\r\n")):]
	} else if comment != s.comment { // 正文逐位元組不變
		raw = s.annotated(comment)
	}
	if copied != nil {
		w.entries = append(w.entries, copied)
	}
	w.edited(e, strings.Replace(file, e.raw, raw, 1))
	return true
}

func (w *life) place(e *lifeEntry) string {
	return filepath.Join(w.f.library, filepath.FromSlash(e.path))
}

// edited 是使用者把 e 所在的檔案存成 file 之後的狀態。手動修改不改變歸屬的紀錄，有沒有歸屬只看內容是否相同。
func (w *life) edited(e *lifeEntry, file string) {
	write(w.t, w.place(e), file)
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
}

// undo 是使用者把改過的一筆改回與 Munin 寫入時完全相同。之前若有命令改寫過，註解已沒有歸屬資訊，仍是使用者的。
func (w *life) undo(a, _, _ int) bool {
	e := w.pick(a, func(e *lifeEntry) bool { return e.last != nil && e.last.id == e.id && !e.mine() && e.kind == "daily" })
	if e == nil {
		return false
	}
	w.did("%s（命令改寫過 %v）", e.name(), !e.marked)
	section, _ := parseSections(e.path, e.raw)
	fields := section[0].fields
	for name := range fields {
		if !slices.Contains(lifeFields, name) {
			delete(fields, name)
		}
	}
	project := json.RawMessage(quoted([]string{"project:" + e.last.project}))
	fields["scope"], fields["sources"] = project, project
	comment, _ := json.Marshal(fields)
	raw := e.last.heading + "\n<!-- munin " + string(comment) + " -->\n" + strings.Join(e.last.lines, "\n") + "\n\n"
	e.lines = nil // 每一行都是重新寫的
	for _, line := range e.last.lines {
		e.lines = append(e.lines, lifeLine{text: line})
	}
	number(e.lines)
	w.edited(e, strings.Replace(readFile(w.t, w.place(e)), e.raw, raw, 1))
	if e.mine() != e.marked {
		w.t.Fatalf("測試的改回有誤：%s\n%s", e.name(), e.raw)
	}
	return true
}

// relocated 先匯入一次。概覽為本機限定的專案，它的對話索引移到 private/ 下的同一路徑，原文與其他條目不變。
func (w *life) relocated() {
	moving := map[string]func(e *lifeEntry, s lifeSection){}
	for _, e := range w.entries {
		if o := w.overview(e.project); e.kind == "history" && !strings.HasPrefix(e.path, "private/") && o != nil && strings.HasPrefix(o.path, "private/") {
			moving[e.id] = func(e *lifeEntry, s lifeSection) {
				if s.path != "private/"+e.path || strings.TrimRight(s.raw, "\r\n") != strings.TrimRight(e.raw, "\r\n") {
					w.fail("P2", "%s 應移到 private/%s，內容不變：\n前 %s\n%s\n後 %s\n%s", e.name(), e.path, e.path, e.raw, s.path, s.raw)
				}
			}
		}
	}
	if len(moving) == 0 {
		return
	}
	w.must(exitOK, "memory-import")
	w.settle(nil, moving, nil)
	w.before = w.files()
	lifeSeen["索引隨概覽移到本機限定"]++
}

// imports 匯入一份新的文件。內容不是自動的摘要，來源各自分開。
func (w *life) imports(a, b, _ int) bool {
	if !w.importable() {
		return false
	}
	w.relocated()
	body := w.userBody(a, w.line(b))
	title := fmt.Sprintf("匯入%d", w.serial)
	w.did("%s %q", title, body)
	w.f.document(w.t, fmt.Sprintf("%d.md", w.serial), w.at.Format(time.DateOnly), fmt.Sprintf("- 匯入來源%d\n", w.serial))
	items := itemRefs.FindStringSubmatch(w.must(exitOK, "memory-import"))
	if items == nil {
		w.fail("既有行為", "應有一項待分類")
	}
	w.must(exitOK, "memory-import-apply", "--item", strings.Fields(items[1])[0], "--kind", "preference", "--scope", "global", "--title", title, "--body", body)
	w.settle(nil, nil, func(s lifeSection) *lifeEntry {
		e := w.adopt(s)
		w.lines("P2", e, s, textLines(body))
		if len(e.sources) == 0 {
			w.fail("既有行為", "應記下匯入的來源：\n%s", s.raw)
		}
		return e
	})
	return true
}

// importable 表示這裡的匯入只會處理新的內容，與另一個狀態目錄排除的來源或移除的範圍無關。
func (w *life) importable() bool {
	return !w.other.excludes() && (w.lifted == "" || w.lifted == w.root)
}

// chat 匯入一個新的對話，另建一筆歷史索引，並保存一筆來自它的決策。
func (w *life) chat(a, b, c int) bool {
	if !w.importable() {
		return false
	}
	w.relocated()
	project, dir := w.project(c)
	body := w.userBody(a, w.line(b))
	title, one := fmt.Sprintf("對話決策%d", w.serial), lifeChat{topic: fmt.Sprintf("選用方案%d號", w.serial), day: w.at.Format(time.DateOnly), root: w.root}
	w.did("%s %q", title, one.topic)
	one.path = claudeChat(w.t, w.f.path(".claude", "projects"), 100+w.serial, dir, said{"user", one.day, one.topic})
	items := itemRefs.FindStringSubmatch(w.must(exitOK, "memory-import"))
	if items == nil {
		w.fail("既有行為", "應有一項待分類")
	}
	source, _, _ := strings.Cut(strings.Fields(items[1])[0], "@")
	w.must(exitOK, "memory-import-apply", "--item", strings.Fields(items[1])[0], "--kind", "decision", "--scope", "project:"+project, "--title", title, "--body", body)
	w.topics[source], w.chats[source] = one.topic, one
	want := map[string]bool{"history": true, "decision": true}
	w.settle(nil, nil, func(s lifeSection) *lifeEntry {
		e := w.adopt(s)
		if !want[e.kind] || !slices.Contains(e.sources, source) || e.project != project {
			return nil
		}
		if delete(want, e.kind); e.kind == "decision" {
			w.lines("P2", e, s, textLines(body))
		}
		return e
	})
	if len(want) > 0 {
		w.fail("既有行為", "沒有新增 %v", want)
	}
	if _, out := w.run("memory-search", "--deep", "--project", project, "選用方案"); !strings.Contains(out, one.topic) && !strings.Contains(out, "未顯示") {
		w.fail("既有行為", "查不到對話的主題 %q：\n%s", one.topic, out)
	}
	return true
}

// merge 由一份文件更正既有的摘要。改寫後是使用者的，並多了一個來源。
func (w *life) merge(a, b, c int) bool {
	e := w.pick(a, usable)
	if e == nil || !w.importable() {
		return false
	}
	w.relocated()
	texts := w.revised(e, b, c)
	w.did("%s 為 %q", e.name(), texts)
	w.f.document(w.t, fmt.Sprintf("%d.md", w.serial), w.at.Format(time.DateOnly), fmt.Sprintf("- 匯入更正%d\n", w.serial))
	items := itemRefs.FindStringSubmatch(w.must(exitOK, "memory-import"))
	if items == nil {
		w.fail("既有行為", "應有一項待分類")
	}
	item := strings.Fields(items[1])[0]
	args := []string{"memory-import-apply", "--item", item, "--into", e.id, "--seen", e.version(), "--body", strings.Join(texts, "\n"), "--correction", "--confirm"}
	if !w.amend(e, e.title, args...) {
		w.must(exitOK, "memory-import-apply", "--item", item, "--skip")
		return true
	}
	w.settle(nil, map[string]func(e *lifeEntry, s lifeSection){e.id: func(e *lifeEntry, s lifeSection) {
		w.lines("P2", e, s, texts)
		e.lines = e.rewritten(texts)
	}}, nil)
	if source, _, _ := strings.Cut(item, "@"); !slices.Contains(e.sources, source) {
		w.fail("既有行為", "應加入來源 %s：\n%s", source, e.raw)
	}
	return true
}

// coalesced 匯入三份內容相同而合為一項的文件，匯入讀完來源、等待鎖的期間遺忘或排除其中一部分。
// 提供的一項只能由仍然有效的來源組成，與之後重新匯入的相同。
func (w *life) coalesced(a, b, c int) bool {
	if !w.importable() {
		return false
	}
	w.relocated()
	out := 1 + a%7 // 各位元表示排除哪幾份
	body := w.userBody(b, w.line(b))
	title := fmt.Sprintf("合併%d", w.serial)
	w.did("%s，排除 %03b", title, out)
	texts, days, names := []string{"訊息 now here", "訊息 nowhere", "訊息 no where"}, []string{"2025-11-02", "2025-11-04", "2025-11-06"}, make([]string, 3)
	for i := range texts {
		texts[i] = fmt.Sprintf("%s%d。", texts[i], w.serial)
		names[i] = fmt.Sprintf("part-%d-%d.md", w.serial, i)
		w.f.document(w.t, names[i], days[i], "# "+title+"\n- "+texts[i]+"\n")
	}
	found := itemRefs.FindAllStringSubmatch(w.must(exitOK, "memory-import"), -1)
	if len(found) != 1 || len(strings.Fields(found[0][1])) != 3 {
		w.fail("既有行為", "三份文件應合為一項：%q", found)
	}
	refs, before, stopped := strings.Fields(found[0][1]), snapshot(w.t, w.f.home), false
	for i, ref := range refs {
		switch {
		case out>>i&1 == 0:
		case stopped:
			w.must(exitOK, "memory-import-apply", "--item", ref, "--exclude")
			id, _, _ := strings.Cut(ref, "@")
			w.barred[id] = true
		default: // 第一份以保存後遺忘排除
			stopped = true
			w.must(exitOK, "memory-import-apply", "--item", ref, "--kind", "preference", "--scope", "global", "--title", title, "--body", body)
			var e *lifeEntry
			w.settle(nil, nil, func(s lifeSection) *lifeEntry {
				e = w.adopt(s)
				w.lines("P2", e, s, textLines(body))
				return e
			})
			w.stopUsing(e, 1)
		}
	}
	after, files := snapshot(w.t, w.f.home), w.files()

	restore(w.t, w.f.home, before)
	unlock, err := memory.Lock(filepath.Join(w.root, "library.lock"))
	if err != nil {
		w.t.Fatal(err)
	}
	done := make(chan string)
	go func() {
		code, text := w.run("memory-import")
		done <- fmt.Sprintf("結束碼 %d\n%s", code, text)
	}()
	time.Sleep(100 * time.Millisecond) // 讀完來源需要的時間遠少於此，之後都在等待鎖
	restore(w.t, w.f.home, after)
	unlock()
	during := <-done
	w.sameFiles("P2", "匯入期間排除來源", files)
	stable := "結束碼 0\n" + w.must(exitOK, "memory-import")
	if during != stable {
		w.fail("P1", "匯入期間排除來源後提供的內容與重新匯入不同：\n%s\n重新匯入：\n%s", during, stable)
	}
	for i := range refs {
		for _, text := range []string{refs[i], texts[i], days[i], names[i]} {
			if out>>i&1 == 1 && strings.Contains(during, text) {
				w.fail("P1", "匯入仍提供已排除來源的 %q：\n%s", text, during)
			}
		}
		if out>>i&1 == 0 {
			if !strings.Contains(during, refs[i]) {
				w.fail("既有行為", "其他來源 %s 應仍能匯入：\n%s", refs[i], during)
			}
			w.must(exitOK, "memory-import-apply", "--item", refs[i], "--skip")
		}
	}
	lifeSeen["合併的來源部分排除"]++
	return true
}

// rescope 由使用者移除一筆索引失效的範圍。來源仍屬於專案，或對話已排除時拒絕。
func (w *life) rescope(a, b, _ int) bool {
	source := ""
	var e *lifeEntry
	if ids := slices.Sorted(maps.Keys(w.chats)); len(ids) > 0 {
		source = ids[a%len(ids)]
		e = w.pick(0, func(e *lifeEntry) bool { return e.kind == "history" && slices.Contains(e.sources, source) })
	}
	if source == "" || w.chats[source].root != w.root || !w.importable() {
		return false
	}
	args := []string{"memory-import-apply", "--item", source, "--scope", "global", "--confirm"}
	one := w.chats[source]
	switch {
	case e == nil || w.barred[source]: // 排除中
		w.did("已排除的 %s", one.topic)
		if code, out := w.run(args...); code == exitOK {
			w.fail("P1", "已排除的對話不應調整範圍：\n%s", out)
		}
	case b%3 == 0 && e.project != "":
		w.did("%s，仍屬於專案", one.topic)
		w.must(exitUsage, args...)
	default:
		w.did("%s", one.topic)
		write(w.t, one.path, claudeLines(w.f.home, said{"user", one.day, one.topic}))
		w.must(exitOK, args...)
		w.lifted, w.wider = w.root, e.id
		w.settle(nil, map[string]func(e *lifeEntry, s lifeSection){e.id: func(e *lifeEntry, s lifeSection) {
			w.lines("P2", e, s, e.texts())
			if !strings.Contains(s.comment, `"scope":["global"]`) {
				w.fail("既有行為", "範圍應改為 global：\n%s", s.raw)
			}
		}}, nil)
		w.wider = ""
		return true
	}
	w.unchanged("P2", "拒絕調整範圍時")
	return true
}

// sealed 是檔案結尾有私鑰的起始標記時操作其中的一筆，之後使用者移除標記。標記接在這一筆的正文時每個命令都拒絕，
// 在另一段時可以遺忘與復原，標記與之後的內容逐位元組不變。兩者都不顯示標記之後的內容。
func (w *life) sealed(a, _, _ int) bool {
	e := w.pick(a, func(e *lifeEntry) bool { return e.kind == "daily" })
	if e == nil {
		return false
	}
	file := readFile(w.t, w.place(e))
	if last := strings.HasSuffix(file, e.raw); a%2 == 0 || !last {
		mark := "\n## 手寫\n\n" + pemBegin + " PRIVATE KEY-----\nSEALED\n"
		w.did("在另一段，")
		w.edited(e, file+mark)
		w.before = w.files()
		w.stopUsing(e, 0)
		if last && w.byID(e.id) == nil { // 須先復原另一筆，因此仍在隔離中，後面分隔的空行也隨它移出
			mark = strings.TrimPrefix(mark, "\n")
		}
		text := readFile(w.t, w.place(e))
		if !strings.HasSuffix(text, mark) {
			w.fail("P2", "標記與之後的內容改變：\n%s", text)
		}
		write(w.t, w.place(e), strings.TrimSuffix(text, mark))
		found, hand := w.sections()
		w.written = hand
		for _, x := range w.entries {
			x.see(found[x.id])
		}
		return true
	}
	w.did("接在%s", e.name())
	write(w.t, w.place(e), file+"\n"+pemBegin+" PRIVATE KEY-----\nSEALED\n")
	marked, record := w.files(), w.quarantine()
	version := e.version()
	if _, out := w.run("memory-search", "--deep", "--project", e.project, e.id); strings.Contains(out, "識別 "+e.id) {
		if m := regexp.MustCompile(e.id + "；版本 ([0-9a-f]{64})").FindStringSubmatch(out); m != nil {
			version = m[1]
		}
	}
	args := [][]string{{"memory-forget", "--id", e.id, "--seen", version, "--confirm"}, {"memory-purge", "--id", e.id},
		{"memory-archive", "--id", e.id, "--seen", version, "--confirm"}, {"memory-write", "--id", e.id, "--seen", version, "--basis", "requested", "--body", "- 改寫", "--confirm"}}
	if e.status == "archived" {
		args[2] = append(args[2], "--undo")
	}
	for _, args := range args {
		code, out := w.run(args...)
		if code == exitOK || code == exitNeedsConfirm && !strings.Contains(out, "內容與所見的版本不同") || strings.Contains(out, "SEALED") {
			w.fail("P2", "這一筆含起始標記時 %v 應拒絕，結束碼 %d：\n%s", args, code, out)
		}
		w.sameFiles("P2", "這一筆含起始標記時", marked)
		if w.quarantine() != record {
			w.fail("P5", "這一筆含起始標記時不應變更復原內容")
		}
	}
	write(w.t, w.place(e), file)
	return true
}

// again 是使用者在今天保存與一筆摘要同名同文的內容。今天已有的是 Munin 的時另存一筆，是使用者的時沒有變更。
func (w *life) again(a, _, _ int) bool {
	today := "daily/" + w.at.Format(time.DateOnly) + ".md"
	e := w.pick(a, func(e *lifeEntry) bool { return usable(e) && e.project != "" })
	if e == nil {
		return false
	}
	var same *lifeEntry // 使用者在可同步位置的同名內容。本機限定的另一份可以並存，不代替它
	for _, x := range w.entries {
		if usable(x) && !strings.HasPrefix(x.path, "private/") && filepath.Base(x.path) == filepath.Base(today) && x.project == e.project && x.title == e.title && !x.mine() {
			if same = x; !slices.Equal(x.texts(), e.texts()) {
				return false // 同名不同文的處理與歸屬無關
			}
		}
	}
	w.did("%s（使用者已有 %v）", e.name(), same != nil)
	out := w.must(exitOK, "memory-write", "--basis", "requested", "--confirm", "--kind", "daily", "--scope", "project:"+e.project, "--title", e.title, "--body", strings.Join(e.texts(), "\n"))
	w.settle(nil, nil, func(s lifeSection) *lifeEntry {
		if same != nil {
			return nil
		}
		same = w.adopt(s)
		w.lines("P2", same, s, e.texts())
		return same
	})
	if same == nil {
		w.fail("P4", "Munin 的一筆不能代替使用者的內容：\n%s", out)
	}
	return true
}

func (s lifeState) excludes() bool {
	return len(s.barred) > 0 || slices.ContainsFunc(s.batches, func(b *lifeBatch) bool {
		return slices.ContainsFunc(b.entries, func(e *lifeEntry) bool { return len(e.sources) > 0 })
	})
}

// another 換到共用同一個記憶庫的另一個狀態目錄。對每一份概覽，兩邊預覽的記憶庫範圍都要相同。
func (w *life) another(_, _, _ int) bool {
	w.did("")
	view := func() (seen []string) {
		for _, e := range w.entries {
			if e.kind != "overview" {
				continue
			}
			out := w.must(exitNeedsConfirm, "memory-purge", "--id", e.id)
			for _, m := range clearedID.FindAllString(out, -1) {
				seen = append(seen, m)
			}
			seen = append(seen, readableIn(out)...)
		}
		return seen
	}
	here := view()
	w.lifeState, w.other = w.other, w.lifeState
	w.t.Setenv("MUNIN_RUNTIME_ROOT", w.root)
	if there := view(); !slices.Equal(here, there) {
		w.fail("P8", "兩個狀態目錄的判定不同：\n%q\n%q", here, there)
	}
	w.unchanged("P5", "切換狀態目錄與預覽")
	return true
}

var (
	readableBlock = regexp.MustCompile(`(?m)^仍讀得到這份進度.*\n((?:  - .*\n)*)`)
	readableID    = regexp.MustCompile(`--id (m-[0-9a-f]{16}) `)
)

// readableIn 是輸出中列為仍讀得到進度的條目。
func readableIn(out string) (ids []string) {
	if block := readableBlock.FindStringSubmatch(out); block != nil {
		for _, m := range readableID.FindAllStringSubmatch(block[1], -1) {
			ids = append(ids, m[1])
		}
	}
	slices.Sort(ids)
	return ids
}

// told 確認輸出列出隨概覽停用的每一筆摘要的每一行，以及留下來仍讀得到進度的條目，不多也不少。
func (w *life) told(out string, targets, gone []*lifeEntry) {
	var want []string
	for _, e := range w.entries {
		if slices.Contains(gone, e) {
			if e.kind == "daily" && !slices.Contains(targets, e) && e.status != "pending" && !strings.Contains(out, "\n      "+strings.Join(e.texts(), "\n      ")+"\n") {
				w.fail("P1", "%s 整筆移出，應列出每一行 %q：\n%s", e.name(), e.texts(), out)
			}
			continue
		}
		shown := strings.ToLower(strings.Join(strings.Fields(e.title+" "+strings.Join(e.texts(), " ")), " "))
		if slices.ContainsFunc(targets, func(t *lifeEntry) bool {
			return t.kind == "overview" && e.kind == "daily" && e.project == t.project && t.progressLine() != "" && strings.Contains(shown, strings.ToLower(t.progressLine()[2:]))
		}) {
			want = append(want, e.id)
		}
	}
	slices.Sort(want)
	if got := readableIn(out); !slices.Equal(got, want) {
		w.fail("P1", "仍讀得到進度的條目應列出 %v，實際 %v：\n%s", want, got, out)
	}
	lifeSeen["使用者的一筆保留並列出"] += len(want)
	for _, e := range gone {
		if e.kind == "daily" && !slices.Contains(targets, e) && e.status != "pending" {
			lifeSeen["Munin 的摘要整筆移出"]++
			if len(e.lines) > 1 {
				lifeSeen["其中含較早的進度"]++
			}
			if slices.ContainsFunc(e.lines, func(l lifeLine) bool { return !l.own }) {
				lifeSeen["其中曾由使用者改回原樣"]++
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
	decoy, _ := json.Marshal(map[string]any{"b": []any{1, "x"}, "a": s.marks(), "progress_sum": s.marks(), "appended": s.marks()})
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
	w.settle(nil, map[string]func(e *lifeEntry, s lifeSection){e.id: func(e *lifeEntry, s lifeSection) {
		w.lines("P2", e, s, e.texts())
	}}, nil)
	return true
}

// twins 是採用 p 時一併結案的候選：更正同一筆，內容與 p 完全相同，自訂欄位都已保留，不會遺失資訊。
func (w *life) twins(target, p *lifeEntry, extra map[string]string) (ids []string) {
	for _, x := range w.entries {
		if x != p && x.status == "pending" && x.replaces == target.id && x.path == target.path && x.project == target.project && x.title == p.title && slices.Equal(x.texts(), p.texts()) {
			own := x.extra()
			maps.DeleteFunc(own, func(key, value string) bool { return extra[key] == value })
			if len(own) == 0 {
				ids = append(ids, x.id)
			}
		}
	}
	return ids
}

// stop 由操作歷史推導 target 停用後，pool 中應一併整筆移出的條目。
func stop(target *lifeEntry, pool []*lifeEntry) (gone []*lifeEntry) {
	for _, e := range pool {
		if e == target || e.status == "pending" && e.replaces == target.id || e.kind == "history" && slices.ContainsFunc(e.sources, func(id string) bool { return slices.Contains(target.sources, id) }) ||
			target.kind == "overview" && e.project == target.project && e.mine() && e.count(target.progressLine()) > 0 {
			gone = append(gone, e)
		}
	}
	return gone
}

func idsOf(entries []*lifeEntry) (ids []string) {
	for _, e := range entries {
		ids = append(ids, e.id)
	}
	return ids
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
	gone := stop(e, w.entries)
	b.entries = append(b.entries, e.clone())
	for _, x := range gone {
		if x != e {
			b.entries = append(b.entries, x.clone())
		}
	}
	slices.SortStableFunc(b.entries[1:], func(x, y *lifeEntry) int { // 依檔案中的順序，對象清除後由下一筆代表這一批
		return cmp.Or(cmp.Compare(x.path, y.path), cmp.Compare(strings.Index(b.before[x.path], x.raw), strings.Index(b.before[y.path], y.raw)))
	})
	out := w.must(exitOK, "memory-forget", "--id", e.id, "--seen", e.version())
	w.told(out, []*lifeEntry{e}, gone)
	w.settle(idsOf(gone), nil, nil)
	if counted := regexp.MustCompile(`每日摘要 (\d+) 筆`).FindStringSubmatch(out); counted != nil {
		dailies := 0
		for _, x := range b.entries[1:] {
			if x.kind == "daily" && x.status != "pending" {
				dailies++
			}
		}
		if counted[1] != fmt.Sprint(dailies) {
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
func (w *life) waits(b *lifeBatch, e *lifeEntry) *lifeBatch {
	for _, other := range w.batches {
		if other.id != b.id && slices.ContainsFunc(other.entries, func(from *lifeEntry) bool {
			return from.id != e.id && from.kind != "history" && len(stop(from, []*lifeEntry{e})) > 0
		}) {
			return other
		}
	}
	return nil
}

// namesake 表示兩筆是同一個檔案中同名且使用中的內容。歷史索引的標題只有日期，同一天的對話都同名，可以並存。
func namesake(a, b *lifeEntry) bool {
	return a.id != b.id && a.kind != "history" && a.status == "active" && b.status == "active" && a.kind == b.kind && a.title == b.title && filepath.Base(a.path) == filepath.Base(b.path)
}

// bringBack 復原 b，回傳是否接受。
func (w *life) bringBack(b *lifeBatch) bool {
	w.before = w.files()
	record := w.quarantine()
	target := b.entries[0]
	blocked := w.waits(b, target) != nil
	second := target.kind == "overview" && w.overview(target.project) != nil
	twin := slices.ContainsFunc(w.entries, func(e *lifeEntry) bool { // 期間另建或恢復的同名內容，須由使用者決定
		return namesake(e, target) && e.path == target.path && !e.mine() && !target.mine() && !slices.Contains(b.beside, e.id)
	})
	code, out := w.run("memory-restore", "--id", b.id)
	if refuse := blocked || second || twin; code != map[bool]int{true: exitUsage}[refuse] {
		w.fail("P3", "是否拒絕復原應為 %v（依據遺忘中的內容 %v、另一份概覽 %v、同名 %v）：結束碼 %d\n%s", refuse, blocked, second, twin, code, out)
	}
	if code != exitOK {
		w.unchanged("P6", "拒絕復原時")
		if w.quarantine() != record {
			w.fail("P6", "拒絕復原時不應變更復原內容")
		}
		return false
	}
	w.batches = slices.DeleteFunc(w.batches, func(x *lifeBatch) bool { return x == b })

	var waiting []*lifeEntry
	for _, e := range b.entries[1:] {
		if holder := w.waits(b, e); holder != nil {
			waiting = append(waiting, e)
			holder.entries, holder.model = append(holder.entries, e), nil
		}
	}
	if b.model != nil && len(waiting) == 0 && maps.Equal(b.after, w.before) { // 期間沒有變動
		w.sameFiles("P3", "立即復原", b.before)
		w.entries = b.model
		_, w.written = w.sections()
		return true
	}

	// 期間另有變動。每一筆都以原本的識別與原文放回，沒有變動的檔案逐位元組還原。
	expected := map[string]*lifeEntry{}
	for _, e := range b.entries {
		if !slices.Contains(waiting, e) {
			expected[e.id] = e
		}
	}
	w.settle(nil, nil, func(s lifeSection) *lifeEntry {
		e := expected[s.id]
		if e == nil {
			return nil
		}
		delete(expected, s.id)
		w.lines("P3", e, s, e.texts())
		if strings.TrimRight(s.raw, "\r\n") != strings.TrimRight(e.raw, "\r\n") {
			w.fail("P3", "%s 應以原文放回：\n前 %s\n後 %s", e.name(), e.raw, s.raw)
		}
		e.see(s)
		return e
	})
	for _, e := range expected {
		w.fail("P3", "%s 沒有放回：\n%s", e.name(), e.raw)
	}
	for name, text := range w.files() {
		if b.model != nil && w.before[name] == b.after[name] && text != b.before[name] &&
			!slices.ContainsFunc(waiting, func(e *lifeEntry) bool { return e.path == name }) {
			w.fail("P3", "%s 在期間沒有變動，應逐位元組還原：\n應為 %q\n實際 %q", name, b.before[name], text)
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
			path := w.place(e)
			write(w.t, path, strings.Replace(readFile(w.t, path), e.raw, strings.Replace(e.raw, e.title, e.title+"改", 1), 1))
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
	var gone, stale []*lifeEntry
	for _, target := range targets {
		for _, e := range stop(target, w.entries) {
			if !slices.Contains(gone, e) {
				gone = append(gone, e)
			}
		}
	}
	// 使用者改過的摘要整筆保留，只清掉失效的歸屬資訊，它可以用來猜出改動以前的內容。
	left := func(e *lifeEntry) bool {
		return targets[0].kind == "overview" && e.kind == "daily" && e.project == targets[0].project && e.marked && !e.mine()
	}
	changed := map[string]func(e *lifeEntry, s lifeSection){}
	for _, e := range w.entries {
		if !slices.Contains(gone, e) && left(e) {
			stale = append(stale, e)
			changed[e.id] = w.onlySum
		}
	}
	w.told(out, targets, gone)
	lifeSeen["徹底刪除時清掉失效的歸屬資訊"] += len(stale)
	touched := idsOf(append(slices.Clone(gone), stale...))
	bar := func(e *lifeEntry) {
		for _, id := range e.sources {
			w.barred[id] = true
		}
	}
	for _, e := range gone {
		bar(e)
	}
	w.settle(idsOf(gone), changed, nil)
	slices.Sort(listed)
	slices.Sort(touched)
	if !slices.Equal(listed, touched) {
		w.fail("P5", "預覽列出 %v，實際變更 %v\n%s", listed, touched, out)
	}

	// 隔離中的同一內容也已清除，其他內容留著。
	var kept []*lifeBatch
	for _, x := range w.batches {
		var entries []*lifeEntry
		for _, e := range x.entries {
			if x.id == id || e.id == id || slices.ContainsFunc(targets, func(t *lifeEntry) bool { return len(stop(t, []*lifeEntry{e})) > 0 }) {
				bar(e)
				x.model = nil
				continue
			}
			if left(e) {
				x.model = nil
			}
			entries = append(entries, e)
		}
		if len(entries) > 0 {
			if entries[0] != x.entries[0] {
				x.id = entries[0].id
			}
			x.entries = entries
			kept = append(kept, x)
		}
	}
	w.batches = kept
	for _, f := range w.quarantined() { // 隔離中的失效資訊也只移除那一段
		for _, item := range f.Items {
			found, _ := parseSections(item.Path, item.Text)
			for _, b := range w.batches {
				for _, e := range b.entries {
					if e.id == found[0].id && left(e) {
						w.onlySum(e, found[0])
						e.raw, e.marked, e.wrote = found[0].raw, false, nil
					}
				}
			}
		}
	}
	if _, out := w.run("memory-restore", "--id", id); !strings.Contains(out, "沒有可復原的") {
		w.fail("P3", "徹底刪除後不應能復原：\n%s", out)
	}
	return true
}

// reimport 重新匯入所有來源。排除中的對話先續談，因為內容沒有改變時本來就不會重新處理，之後還原。
func (w *life) reimport(_, _, _ int) bool {
	if !w.importable() {
		return false
	}
	w.relocated()
	before, talked := map[string]string{}, 0
	for _, id := range slices.Sorted(maps.Keys(w.chats)) {
		one := w.chats[id]
		data, _ := os.ReadFile(filepath.Join(w.root, "import-record.json"))
		var record map[string]struct{ Excluded bool }
		_ = json.Unmarshal(data, &record)
		if record[id].Excluded {
			before[one.path] = readFile(w.t, one.path)
			write(w.t, one.path, before[one.path]+claudeLines(w.f.a, said{"user", one.day, "續談" + one.topic}))
			talked++
			lifeSeen["排除的對話續談後重新匯入"]++
		}
	}
	w.did("其中 %d 個排除的對話已續談", talked)
	if out := w.must(exitOK, "memory-import"); !strings.Contains(out, "待分類：0 項") || strings.Contains(out, "選用方案") {
		w.fail("P1", "遺忘或已保存的來源項目再次等待匯入：\n%s", out)
	}
	for path, text := range before {
		write(w.t, path, text)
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
	refused := len(args)
	secret := []string{w.f.idA, "work/a"} // 識別、路徑與標題都不能說出
	for _, x := range w.entries {
		if x.project == w.f.idA && len([]rune(x.title)) > 2 && !slices.ContainsFunc(w.entries, func(e *lifeEntry) bool { // 可讀的內容也有相同標題時不算說出
			return e.project != w.f.idA && e.title == x.title
		}) {
			secret = append(secret, x.title)
		}
	}
	for i, args := range append(args, []string{"memory-restore"}, []string{"memory-search", "--deep", lifeTexts[b%len(lifeTexts)]}, []string{"memory-pending"}) {
		code, out := w.run(slices.Concat(args[:1], []string{"--project", w.f.idB}, args[1:])...)
		if i < refused && (code == exitOK || code == exitNeedsConfirm) {
			w.fail("P5", "授權撤回後 %v 不應執行：\n%s", args, out)
		}
		for _, text := range secret {
			if strings.Contains(out, text) {
				w.fail("P5", "授權撤回後 %v 說出了 %q：\n%s", args, text, out)
			}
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
	w.did("%d 批", len(w.batches)+len(w.other.batches))
	for range 2 {
		for _, b := range w.batches {
			for _, e := range b.entries {
				for _, id := range e.sources {
					w.barred[id] = true
				}
			}
			w.expired = b.id
		}
		w.batches = nil
		w.must(exitOK, "memory-restore")
		if w.quarantine() != "" {
			w.fail("P1", "期滿後不應留下復原內容")
		}
		w.lifeState, w.other = w.other, w.lifeState
		w.t.Setenv("MUNIN_RUNTIME_ROOT", w.root)
	}
	w.unchanged("P2", "期滿")
	return true
}
