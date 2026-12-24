package memory

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// 初載有固定的額度，常駐內容再多也不能無聲消失。放不下的先列標題，標題也放不下時提供續讀清單的命令。
// 清單不保存，每次都以初載的授權、適用範圍與排序重新產生，因此以代號確認內容沒有改變。

// titleReserve 是紅燈用完額度時，仍留給未載入標題的估算。
const titleReserve = 60

// titles 是一次初載中，尚未供應的標題與成本。
type titles struct {
	version string
	total   int            // 還沒供應、須列出的標題估算合計
	at      map[string]int // 清單中各筆的位置，以版本與檔案辨識
	every   *titles        // 另含無法確認是否相關的內容，它們被擠掉時才使用這份清單，平常不增加續讀的長度
}

// titlePage 是輸出要說明的清單狀態。
type titlePage struct {
	version string
	rules   bool     // 沒有供應的內容含共同規則
	from    int      // 續讀的起點
	left    int      // 還沒列出標題、需要續讀的筆數
	size    int      // 清單的總筆數
	shown   []string // 續讀時這一頁的標題
}

// standing 是始終適用的內容，紅燈一律供應，因此不在其中。
func (f Found) standing() bool { return f.Level != "red" && !f.contextual() }

func (f Found) key() string { return f.Path + "\n" + f.Version() }

// cost 是列出一個標題的估算。標題之間以「、」分開，因此可以相加。無法確認是否相關的內容不一定列出，不計。
func (t *titles) cost(f Found) int {
	if !f.standing() {
		return 0
	}
	return EstimateTokens("、" + f.name())
}

func newTitles(found []Found, background bool) *titles {
	if !background {
		return &titles{}
	}
	t := indexTitles(found, Found.standing)
	t.every = indexTitles(found, Found.titled)
	for _, f := range found {
		t.total += t.cost(f)
	}
	return t
}

// titled 是可以列出標題的內容，紅燈一律供應全文。
func (f Found) titled() bool { return f.Level != "red" }

func indexTitles(found []Found, included func(Found) bool) *titles {
	t := &titles{at: map[string]int{}}
	sum := sha256.New()
	for _, f := range found {
		if included(f) {
			t.at[f.key()] = len(t.at)
			fmt.Fprintln(sum, f.name())
		}
	}
	// 只用 g 到 v，不會與條目版本的十六進位混淆。
	t.version = strings.Map(func(c rune) rune {
		if c <= '9' {
			return c - '0' + 'g'
		}
		return c - 'a' + 'q'
	}, fmt.Sprintf("%x", sum.Sum(nil)[:4]))
	return t
}

func isTitleList(version string) bool {
	return len(version) == 8 && strings.Trim(version, "ghijklmnopqrstuv") == ""
}

// frame 估算供應 f 之後，內容以外的文字。規則與概覽只須留下續讀命令的位置，其他內容須讓出全部標題的位置。
// 前幾筆中無法確認是否相關的內容原本就會列出，因此連同排在它前面的標題留下位置。
func (t *titles) frame(r ReadResult, f Found) int {
	first, unsure := r.first, 0
	for i, f := range slices.Backward(first) {
		if f.standing() || f.Level == "red" {
			continue
		}
		if unsure == 0 {
			first = first[:i+1]
		}
		unsure += EstimateTokens("、" + f.name())
	}
	if unsure == 0 {
		first = nil
	}
	r.first, r.titles.left = nil, 0
	all := EstimateTokens(r.header()+r.notes()) + t.total - t.cost(f) + unsure
	if f.Kind != "rule" && f.Kind != "overview" {
		return all
	}
	r.first, r.titles.left = first, r.left
	return min(all, EstimateTokens(r.header()+r.notes()))
}

// list 在剩餘額度內依優先順序列出完整標題，其餘以續讀命令代替。
func (t *titles) list(r *ReadResult, used, red, budget int) {
	r.titles.rules = len(r.Omitted) > 0 && r.Omitted[0].Kind == "rule"
	var listed []Found
	for i, f := range r.Omitted {
		if i < titlesShown || f.standing() {
			listed = append(listed, f)
		}
	}
	show := func(n int) int {
		r.first, r.titles.left = listed[:n], len(listed)-n
		if n < len(listed) {
			from := t
			if slices.ContainsFunc(listed[n:], Found.contextual) {
				from = t.every
			}
			r.titles.version, r.titles.from = from.version, from.at[listed[n].key()]
		}
		return used + EstimateTokens(r.header()+r.notes())
	}
	limit := max(budget, show(0)-used+red+titleReserve)
	most := min(len(listed), limit) // 每個標題至少 1 個 Token
	if show(most) > limit {
		show(sort.Search(most, func(n int) bool { return show(n+1) > limit }))
	}
}

// listTitles 續讀標題清單。每次至少列出一筆，照著輸出的命令一定能讀到最後。
func (r *ReadResult) listTitles(found []Found, q ReadRequest, budget int) {
	included := Found.standing
	if q.Continue == indexTitles(found, Found.titled).version {
		included = Found.titled
	}
	t := indexTitles(found, included)
	found = slices.DeleteFunc(found, func(f Found) bool { return !included(f) })
	r.titles = titlePage{version: t.version, from: q.Offset, size: len(found)}
	if q.Continue != t.version || q.Offset >= len(found) {
		return
	}
	show := func(n int) int {
		r.titles.shown, r.titles.from, r.titles.left = nil, q.Offset+n, len(found)-q.Offset-n
		for _, f := range found[q.Offset : q.Offset+n] {
			r.titles.shown = append(r.titles.shown, f.name())
		}
		return EstimateTokens(r.header() + r.notes())
	}
	most := min(len(found)-q.Offset, budget)
	if show(most) > budget {
		show(max(1, sort.Search(most, func(n int) bool { return show(n+1) > budget })))
	}
}

// more 是取得其餘標題的命令。
func (p titlePage) more() string {
	return fmt.Sprintf("munin memory-search --continue %s:%d", p.version, p.from)
}

// unloaded 是初載中未載入內容的說明。
func (r *ReadResult) unloaded(list string) string {
	when, verb := "需要時", "查找"
	if r.titles.rules {
		when, verb = "其中含共同規則，高風險操作前先", "補讀"
	}
	switch {
	case list == "" && r.titles.left > 0:
		return plural(r.left, "未載入，"+when+"以 "+r.titles.more()+" 列出標題")
	case list == "":
		return plural(r.left, "未載入，"+when+"以 munin memory-search "+verb)
	}
	text := plural(r.left, "未載入，"+when+"以 munin memory-search "+verb+"："+list)
	if r.titles.left > 0 {
		text += fmt.Sprintf("\n其餘 %d 筆的標題：%s", r.titles.left, r.titles.more())
	}
	return text
}

func (p titlePage) String() string {
	text := fmt.Sprintf("常駐內容的標題（第 %d–%d 筆，共 %d 筆），以 munin memory-search <標題> 查找內容：\n%s",
		p.from-len(p.shown)+1, p.from, p.size, strings.Join(p.shown, "\n"))
	if p.left > 0 {
		text += fmt.Sprintf("\n\n其餘 %d 筆的標題：%s", p.left, p.more())
	}
	return text
}
