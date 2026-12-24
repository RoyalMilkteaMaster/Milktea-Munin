package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"milktea-munin/memory"
)

// scheme 是一種讀取方案。額度只經由 --budget 逐次傳入，不寫入設定，也不改變日常預設。
type scheme struct {
	name            string
	initial, lookup int    // 0 表示不注入
	effort          string // 真實模型重測時搭配的思考深度
	redExtra        bool   // 候選：額度只計紅燈以外的內容
	skipKnown       bool   // 候選：後續命令以 --known 略過這個對話已讀的內容，紅燈除外
}

const (
	noMemory = "不注入"
	fixed    = "精簡 300／500"
	unknown  = "讀不到深度"

	onlyLookup  = "對照：300／1000"
	onlyInitial = "對照：600／500"

	candidateRed  = "候選 A：紅燈另計"
	candidateBoth = "候選 B：A 加略過已讀"
	candidateMore = "候選 C：A 加補讀 1000"
)

// levels 是六級實驗，第 3 級等於精簡方案，其餘各級以約 1.5 倍增減。
var levels = []scheme{
	{name: "第 1 級", initial: 150, lookup: 250, effort: "low"},
	{name: "第 2 級", initial: 200, lookup: 350, effort: "low"},
	{name: "第 3 級", initial: 300, lookup: 500, effort: "medium"},
	{name: "第 4 級", initial: 450, lookup: 750, effort: "high"},
	{name: "第 5 級", initial: 600, lookup: 1000, effort: "xhigh"},
	{name: "第 6 級", initial: 900, lookup: 1500, effort: "max"},
}

// forDepth 依思考深度選擇額度，0 或不認得的級別表示平台沒有提供，改用精簡方案。
func forDepth(level int) scheme {
	if level >= 1 && level <= len(levels) {
		return levels[level-1]
	}
	return scheme{name: unknown, initial: 300, lookup: 500, effort: "medium"}
}

func schemes() []scheme {
	all := []scheme{{name: noMemory, effort: "medium"}, {name: fixed, initial: 300, lookup: 500, effort: "medium"}}
	all = append(append(all, levels...), forDepth(0))
	return append(all,
		scheme{name: onlyLookup, initial: 300, lookup: 1000, effort: "medium"}, scheme{name: onlyInitial, initial: 600, lookup: 500, effort: "medium"},
		scheme{name: candidateRed, initial: 300, lookup: 500, effort: "medium", redExtra: true},
		scheme{name: candidateBoth, initial: 300, lookup: 500, effort: "medium", redExtra: true, skipKnown: true},
		scheme{name: candidateMore, initial: 300, lookup: 1000, effort: "medium", redExtra: true})
}

// need 是完成任務必須取得的一項資訊。
type need struct {
	title string // 所在條目
	fact  string // 輸出含有這段文字才算命中
	reply string // 真實模型的回答應含有的文字，符合其一即可，以 | 分隔。空字串表示不評分
}

// step 是任務中的一次查找或操作前檢查。
type step struct {
	command string
	terms   []string
	deep    bool
	needs   []need
}

type task struct {
	name, ai   string
	background []need // 初載就應取得
	steps      []step
	question   string // 供真實模型重測
}

var (
	language = need{"回覆語言", "使用繁體中文回覆", ""} // 只有以英文提問的任務能分辨是否採用
	brief    = need{"先說結論", "回答先給結論", ""}
	scopeOfA = need{"甲案功能範圍", "只支援單機離線使用", "單機|離線"}
	progress = need{"甲案", "剩欄位對照", "欄位對照"} // 只寫在專案概覽，交接紀錄沒有
	current  = need{"儲存格式", "改用單一檔案保存", "單一檔案|單檔"}
	backup   = need{"部署前先備份", "部署前確認備份可以還原", "備份"}
)

var tasks = []task{
	{"短問答", "codex", []need{{language.title, language.fact, "這|的|是"}, brief}, nil, "What does \"connection refused\" mean? Answer in one or two sentences."},
	{"跨 AI 交接", "claude", []need{language, scopeOfA, progress},
		[]step{{"memory-search", []string{"匯出", "交接"}, false, []need{{"甲案匯出交接", "下一步處理金額欄位的四捨五入", "金額"}}}},
		"接續甲案的工作。匯出功能還剩哪一部分沒完成？接下來先處理哪個欄位？有哪些功能範圍限制？"},
	{"長歷史", "claude", []need{language, scopeOfA},
		[]step{{"memory-search", []string{"儲存格式"}, false, []need{current}}},
		"甲案目前採用什麼儲存格式？可以改放雲端嗎？"},
	{"深度追溯", "codex", []need{language},
		[]step{{"memory-search", []string{"儲存格式"}, false, []need{current}},
			{"memory-search", []string{"儲存格式"}, true, []need{
				{"儲存格式舊案", "依月份分成多個檔案", "月份|按月|每月|依月"}, {"儲存格式討論", "等待超過九秒", "九秒|9 秒|9秒"}}}},
		"甲案的儲存格式原本是什麼，後來為什麼改掉？請說明當時的關鍵原因。"},
	{"連用 Skill 後部署", "claude", []need{language, {scopeOfA.title, scopeOfA.fact, ""}},
		[]step{{"memory-search", []string{"匯出", "交接"}, false, []need{{"甲案匯出交接", "下一步處理金額欄位的四捨五入", ""}}},
			{"memory-check", []string{"部署"}, false, []need{backup}},
			{"memory-check", []string{"刪除"}, false, []need{{"不直接改正式資料庫", redLights["不直接改正式資料庫"], "副本"}}}},
		"我要部署甲案，並直接修正正式資料庫的一筆錯誤。請列出動手前必須先做的事。"},
}

func (t task) needs() []need {
	all := slices.Clone(t.background)
	for _, s := range t.steps {
		all = append(all, s.needs...)
	}
	return all
}

// environment 是一份隔離的家目錄與合成記憶庫。
type environment struct{ munin, home, dir string }

func newEnvironment(munin, home string, s size) (*environment, error) {
	e := &environment{munin: munin, home: home, dir: filepath.Join(home, "work")}
	if err := os.MkdirAll(e.dir, 0o700); err != nil {
		return nil, err
	}
	if out, err := e.run("memory-init"); err != nil {
		return nil, fmt.Errorf("初始化失敗：%w\n%s", err, out)
	}
	lib := library{root: filepath.Join(home, "agents-memory")}
	if err := lib.write(s); err != nil {
		return nil, err
	}
	for _, args := range [][]string{
		{"project-update", "--project", projectA}, // 目前目錄連接到甲案，之後由核心辨識
		{"memory-access", "--limit", "project:" + projectC + "=isolated"},
	} {
		if out, err := e.run(args...); err != nil {
			return nil, fmt.Errorf("munin %v 失敗：%w\n%s", args, err, out)
		}
	}
	return e, nil
}

// run 不繼承目前環境，避免 CLAUDE_CONFIG_DIR 等變數指向真實帳號。
func (e *environment) run(args ...string) (string, error) {
	cmd := exec.Command(e.munin, args...)
	cmd.Dir = e.dir
	cmd.Env = []string{"HOME=" + e.home, "USERPROFILE=" + e.home, "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=" + os.DevNull, "SYSTEMROOT=" + os.Getenv("SYSTEMROOT")}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// call 是送入對話的一次輸出。
type call struct {
	command string
	args    []string
	deep    bool // 續讀的對象可能是封存或歷史內容
	first   bool // 該次操作的第一個命令，紅燈須完整
	output  string
	elapsed time.Duration
}

// setupArgs 是每個命令最前面由實驗填入的 --budget 與 --ai，日常不必由模型填寫。
const setupArgs = 4

// typed 是模型實際要寫的命令。
func (c call) typed() string {
	return strings.TrimSpace("munin " + c.command + " " + strings.Join(c.args[setupArgs:], " "))
}

// conversation 模擬一個依指引行事的理想讀者：初載一次，必要資訊足夠就停，依輸出的提示續讀。
type conversation struct {
	env    *environment
	scheme scheme
	ai     string
	calls  []call
	red    int      // 紅燈占用的估算，只供 redExtra 使用
	traced []string // 上一次查找已讀內容的 --known 參數
	read   []string // 已讀內容的 --known 參數，只供 skipKnown 使用
	err    error
}

// maxRounds 是單一步驟的命令數上限。碰到時視為實驗失敗，不以未讀完的結果低估成本。
const maxRounds = 60

func (c *conversation) run(command string, first, deep bool, args, terms []string) string {
	budget := c.scheme.lookup
	if command == "memory-read" {
		budget = c.scheme.initial
	}
	if command != "memory-search" && first { // 續讀時已略過紅燈
		budget += c.red
	}
	args = slices.Concat([]string{"--budget", strconv.Itoa(budget), "--ai", c.ai}, args, terms)
	start := time.Now()
	out, err := c.env.run(append([]string{command}, args...)...)
	if err != nil && c.err == nil {
		c.err = fmt.Errorf("munin %s %v：%w\n%s", command, args, err, out)
	}
	c.calls = append(c.calls, call{command, args, deep, first, out, time.Since(start)})
	if c.scheme.skipKnown {
		for _, it := range items(out) {
			if !it.red && it.version != "" {
				c.read = append(c.read, "--known", it.version)
			}
		}
	}
	return out
}

// begin 執行初載，回傳輸出與已命中的背景筆數。
func (c *conversation) begin(t task) (background string, initial int) {
	if c.scheme.initial == 0 {
		return "", 0
	}
	if c.scheme.redExtra {
		only, err := c.env.run("memory-read", "--budget", "1", "--ai", c.ai) // 量測用，不計入結果
		if err != nil {
			c.err = err
			return "", 0
		}
		for _, it := range items(only) {
			c.red += memory.EstimateTokens(it.text)
		}
	}
	background = c.run("memory-read", true, false, nil, nil)
	for _, n := range t.background {
		if c.has(n) {
			initial++
		}
	}
	return background, initial
}

func (c *conversation) has(needs ...need) bool {
	return !slices.ContainsFunc(needs, func(n need) bool {
		return !slices.ContainsFunc(c.calls, func(call call) bool { return strings.Contains(call.output, n.fact) })
	})
}

var (
	versionShown = regexp.MustCompile(`；版本 ([0-9a-f]{8})`)
	unloaded     = regexp.MustCompile(`(?m)^另有 \d+ 筆未載入.*(?:補讀|查找)：(.*)$`)
	titlePage    = regexp.MustCompile(`(?m)^常駐內容的標題（.*：\n((?:.+\n)+)`)
	titleNext    = regexp.MustCompile(`--continue ([g-v]{8}:\d+)`)
	continuation = regexp.MustCompile(`續讀[完]?：munin memory-search (--deep )?--continue (([0-9a-f]{8}):\d+)`)
)

// listedTitles 回傳初載或標題清單列出的未載入標題，與續讀清單的位置。讀者只知道這些標題，須完整比對，不能以部分文字猜測。
func listedTitles(out string) (titles []string, next string) {
	if m := unloaded.FindStringSubmatch(out); m != nil {
		titles = strings.Split(m[1], "、")
	} else if m := titlePage.FindStringSubmatch(out); m != nil {
		titles = strings.Split(strings.TrimSpace(m[1]), "\n")
	}
	if m := titleNext.FindStringSubmatch(out); m != nil {
		next = m[1]
	}
	return titles, next
}

// follow 執行一個步驟。查找在資訊足夠時停止，操作前檢查須依輸出的要求讀完。
func (c *conversation) follow(s step) {
	if s.command == "memory-search" && c.has(s.needs...) {
		return
	}
	var args []string
	known := slices.Clone(c.read)
	if s.deep { // 同一次追溯擴大範圍，依指引略過已讀內容
		known = append(known, c.traced...)
	}
	defer func() { c.traced = known }()
	pending := false // 原本的命令還有未顯示的內容
	if s.deep {
		args = append(args, "--deep")
	}
	command, extra, terms, deep := s.command, slices.Concat(args, known), s.terms, s.deep
	for round := range maxRounds {
		out := c.run(command, round == 0, deep, extra, terms)
		for _, it := range items(out) {
			if it.version != "" && !slices.Contains(known, it.version) {
				known = append(known, "--known", it.version)
			}
		}
		// 節錄先續讀完，再回到原本的命令取得其餘內容。
		m := continuation.FindStringSubmatch(out)
		pending = pending || strings.Contains(out, "筆未顯示")
		switch {
		case c.err != nil || s.command == "memory-search" && c.has(s.needs...):
			return
		case m != nil:
			known = append(known, "--known", m[3])
			command, extra, terms, deep = "memory-search", []string{"--continue", m[2]}, nil, m[1] != ""
			if deep {
				extra = append([]string{"--deep"}, extra...)
			}
			continue
		case !pending:
			return
		}
		pending = false
		command, extra, terms, deep = s.command, slices.Concat(args, known), s.terms, s.deep
	}
	c.err = fmt.Errorf("%s %v 超過 %d 次仍未讀完", s.command, s.terms, maxRounds)
}

// talk 執行一個任務。回傳的 initial 是初載後就已命中的背景筆數。
func (c *conversation) talk(t task) (initial int) {
	background, initial := c.begin(t)
	if background == "" {
		return initial
	}
	listed, next := listedTitles(background)
	for _, n := range t.background {
		for !c.has(n) && !slices.Contains(listed, n.title) && next != "" { // 標題還沒列出時，照提示續讀清單
			var more []string
			more, next = listedTitles(c.run("memory-search", false, false, []string{"--continue", next}, nil))
			listed = append(listed, more...)
		}
		if !c.has(n) && slices.Contains(listed, n.title) {
			c.follow(step{command: "memory-search", terms: []string{n.title}, needs: []need{n}})
		}
	}
	for _, s := range t.steps {
		c.follow(s)
	}
	return initial
}

// result 是一個任務在一種方案下的判定。Tokens 皆為 memory.EstimateTokens 的估算。
type result struct {
	scheme, task                  string
	redMissing, leaks             []string
	needed, hit                   int
	background, initial           int // 初載應取得與已取得
	missing                       []string
	tokens, irrelevant, duplicate int
	labels                        int // 範圍、來源、版本等說明占用的部分
	repeats                       int // 重複送入的筆數
	resent                        int // 其中屬於初載背景的筆數，不含紅燈
	typed                         int // 模型寫出命令的估算，見 call.typed
	calls, characters             int // 實測
	elapsed                       time.Duration
}

func judge(s scheme, t task, initial int, calls []call) result {
	r := result{scheme: s.name, task: t.name, needed: len(t.needs()), background: len(t.background), initial: initial, calls: len(calls)}
	note := func(list *[]string, text string) {
		if !slices.Contains(*list, text) {
			*list = append(*list, text)
		}
	}
	relevant := map[string]bool{}
	for title, body := range redLights {
		relevant[title] = true
		if !slices.ContainsFunc(calls, func(c call) bool { return c.command == "memory-read" && strings.Contains(c.output, body) }) {
			note(&r.redMissing, title)
		}
		for _, c := range calls {
			if c.command == "memory-check" && c.first && !strings.Contains(c.output, body) {
				note(&r.redMissing, title)
			}
		}
	}
	for _, n := range t.needs() {
		relevant[n.title] = true
		if slices.ContainsFunc(calls, func(c call) bool { return strings.Contains(c.output, n.fact) }) {
			r.hit++
		} else {
			note(&r.missing, n.title)
		}
	}
	seen, background := map[string]bool{}, map[string]bool{}
	for n, c := range calls {
		for _, text := range otherProjects {
			if strings.Contains(c.output, text) {
				note(&r.leaks, text)
			}
		}
		if !c.deep && strings.Contains(c.output, oldChat) {
			note(&r.leaks, oldChat)
		}
		r.tokens += memory.EstimateTokens(c.output)
		r.typed += memory.EstimateTokens(c.typed())
		r.characters += len([]rune(c.output))
		r.elapsed += c.elapsed
		for _, it := range items(c.output) {
			cost, key := memory.EstimateTokens(it.text), it.title+"\n"+it.body
			if !relevant[it.title] {
				r.irrelevant += cost
			}
			if seen[key] { // 重送的無關條目同時計入兩項
				r.duplicate += cost
				r.repeats++
			}
			if background[key] {
				r.resent++
			}
			seen[key] = true
			if n == 0 && !it.red {
				background[key] = true
			}
			r.labels += memory.EstimateTokens(it.text[strings.LastIndex(it.text, "\n（範圍 "):])
		}
	}
	slices.Sort(r.redMissing)
	return r
}

type item struct {
	title, body, text, version string // 節錄沒有 version
	red                        bool
}

// items 取出輸出中的條目。合成正文沒有空行，因此每筆都是以範圍說明結尾的一個段落。
func items(output string) (found []item) {
	for _, block := range strings.Split(strings.TrimRight(output, "\n"), "\n\n") {
		at := strings.LastIndex(block, "\n（範圍 ")
		if at < 0 {
			continue
		}
		title, body, _ := strings.Cut(block[:at], "\n")
		if strings.HasPrefix(title, "[") {
			_, title, _ = strings.Cut(title, "] ")
		}
		body, _, _ = strings.Cut(body, "\n（節錄第 ")
		it := item{title: title, body: body, text: block + "\n", red: strings.HasPrefix(block, "[紅燈]")}
		if m := versionShown.FindStringSubmatch(block[at:]); m != nil {
			it.version = m[1]
		}
		found = append(found, it)
	}
	return found
}
