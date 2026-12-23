package memory

import (
	"cmp"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"milktea-munin/templates"
)

// RulesCaution 要求 AI 在必要規則不完整時先說明並確認。
const RulesCaution = "必要規則不完整。涉及高風險操作前，先向使用者說明缺少的部分並取得確認，不要推測過去的決定。"

var levelNamesZH = map[string]string{"red": "紅燈", "orange": "橘燈", "yellow": "黃燈"}
var statusNamesZH = map[string]string{"active": "有效", "pending": "待確認", "archived": "已封存"}

// EstimateTokens 是固定的估算方式，不是任何平台的實測值：
// 連續英文字母每 4 個、連續數字每 3 個各計 1（不足進位），空白不計，其他每個字元計 1，包含換行。
func EstimateTokens(text string) int {
	total, run, per := 0, 0, 0
	flush := func() {
		if run > 0 {
			total += (run + per - 1) / per
		}
		run = 0
	}
	for _, c := range text {
		size := 0
		switch {
		case 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z':
			size = 4
		case '0' <= c && c <= '9':
			size = 3
		}
		if size != per {
			flush()
			per = size
		}
		switch {
		case size > 0:
			run++
		case c != ' ' && c != '\t' && c != '\r':
			total++
		}
	}
	flush()
	return total
}

// String 是送入對話的完整文字，額度以它計算。
func (r *ReadResult) String() string {
	var b strings.Builder
	name := map[ReadStage]string{Background: "共同記憶", BeforeAction: "操作前檢查", Lookup: "記憶查找"}[r.stage]
	project := map[string]string{"": "無法辨識", None: "無"}[r.Project]
	fmt.Fprintf(&b, "%s（本專案：%s）\n", name, cmp.Or(project, r.Project))
	if r.RulesMissing {
		b.WriteString(RulesCaution + "\n")
	}
	for _, gap := range r.Gaps {
		b.WriteString("- 缺口：" + gap + "\n")
	}
	for _, f := range r.Items {
		b.WriteString("\n" + r.describe(f))
	}
	if len(r.Items) == 0 && r.known == 0 && len(r.Omitted) == 0 {
		switch r.stage {
		case Lookup:
			b.WriteString("沒有找到相符的有效記憶。不要推測過去的決定，需要時詢問使用者。\n")
		case BeforeAction:
			b.WriteString("沒有適用的紅燈或橘燈。\n")
		default:
			b.WriteString("沒有適用的背景。\n")
		}
	}
	b.WriteString(r.notes())
	return b.String()
}

// notes 說明沒有供應的部分與取得方式。
func (r *ReadResult) notes() string {
	var notes []string
	if n := len(r.Omitted); n > 0 {
		var titles []string
		for _, f := range r.Omitted[:min(n, 5)] {
			titles = append(titles, cmp.Or(f.Title, f.Path))
		}
		list := strings.Join(titles, "、")
		if r.stage == Background && r.Omitted[0].Kind == "rule" { // 規則排在最前
			notes = append(notes, plural(n, "未載入，其中含共同規則，高風險操作前先以 munin memory-search 補讀："+list))
		} else if r.stage == Background {
			notes = append(notes, plural(n, "未載入，需要時以 munin memory-search 查找："+list))
		} else if r.stage == BeforeAction {
			notes = append(notes, plural(n, "未顯示，操作前以相同命令加上 --known <版本> 續讀完："+list))
		} else {
			notes = append(notes, plural(n, "未顯示，需要時以相同命令加上 --known <版本> 續讀："+list))
		}
	}
	if r.known > 0 {
		notes = append(notes, plural(r.known, "已在對話中，未重送"))
	}
	if r.partial > 0 {
		notes = append(notes, plural(r.partial, "只符合部分關鍵詞，未顯示"))
	}
	if r.hidden > 0 {
		notes = append(notes, plural(r.hidden, "在封存、待確認或歷史索引中相符，需要追溯時加上 --deep"))
	}
	if len(notes) == 0 {
		return ""
	}
	return "\n" + strings.Join(notes, "\n") + "\n"
}

func plural(n int, text string) string { return fmt.Sprintf("另有 %d 筆%s", n, text) }

func (r *ReadResult) describe(f Found) string {
	var b strings.Builder
	if level := levelNamesZH[f.Level]; level != "" {
		b.WriteString("[" + level + "] ")
	}
	b.WriteString(cmp.Or(f.Title, f.Path) + "\n")
	if f.Body != "" {
		b.WriteString(f.Body + "\n")
	}
	if f.Excerpt {
		advice := "全文見 "
		if f.Kind == "rule" {
			advice = "高風險操作前先讀全文："
		}
		b.WriteString("（節錄，" + advice + filepath.Join(r.dataRoot, filepath.FromSlash(f.Path)) + "）\n")
	}

	var scope, sources []string
	for _, tag := range f.Scope {
		switch kind, id := splitTag(tag); {
		case kind == "global":
			scope = append(scope, "全域")
		case kind == "project" && id == r.Project:
			scope = append(scope, "本專案")
		default:
			scope = append(scope, tag)
		}
	}
	for _, source := range f.Sources {
		if rel, ok := strings.CutPrefix(source, scopeProject+r.Project+"/"); ok {
			source = "本專案/" + rel
		}
		if !strings.HasPrefix(source, "git-") { // 只供辨識專案
			sources = append(sources, source)
		}
	}
	field := func(label, value string) { b.WriteString("；" + label + " " + cmp.Or(value, "未記錄")) }
	b.WriteString("（範圍 " + cmp.Or(strings.Join(scope, "、"), "全域"))
	if f.ID == "" {
		b.WriteString("；手寫，未標示來源")
	} else {
		field("來源", strings.Join(sources, "、"))
	}
	if f.ID != "" && (f.Kind == "lesson" || f.Level != "") {
		field("原因", f.Reason)
		field("時間", f.Time)
		field("例外", cmp.Or(strings.Join(f.Exceptions, "、"), "無"))
	}
	if f.Kind == "lesson" || r.stage == Lookup {
		field("狀態", cmp.Or(statusNamesZH[f.Status], f.Status))
	}
	version := f.Version()
	if r.stage == Lookup { // 寫入須附識別與完整版本
		field("檔案", f.Path)
		if f.ID != "" {
			field("識別", f.ID)
		}
	} else {
		version = version[:8]
	}
	field("版本", version)
	b.WriteString("）\n")
	return b.String()
}

// excerpt 將正文縮成額度內的連續片段，從第一個關鍵詞所在的行開始。
func (f *Found) excerpt(terms []string, fits func(Found) bool) bool {
	start, lower := len(f.Body), strings.ToLower(f.Body)
	for _, term := range terms {
		if i := termIndex(lower, term); i >= 0 {
			start = min(start, utf8.RuneCountInString(lower[:i])) // 轉小寫可能改變位元組長度
		}
	}
	body := []rune(f.Body)
	if start >= len(body) {
		start = 0
	}
	hit := start
	for start > 0 && body[start-1] != '\n' && hit-start < 40 {
		start--
	}
	whole := *f
	cut := func(n int) Found {
		part := whole
		part.Excerpt = true
		text := string(body[start : start+n])
		if whole.Kind == "rule" && start+n < len(body) { // 規則截在半行可能改變意思
			text = text[:strings.LastIndex(text, "\n")+1]
		}
		part.Body = strings.Trim(text, blank)
		return part
	}
	n := sort.Search(len(body)-start, func(n int) bool { return !fits(cut(n + 1)) })
	*f = cut(n)
	return f.Body != ""
}

// isDefaultIndex 表示索引仍是空白範本，沒有值得載入的內容。
func (f Found) isDefaultIndex() bool {
	if f.Kind != "index" || f.ID != "" {
		return false
	}
	data, _ := fs.ReadFile(templates.AgentsMemory, "agents-memory/MEMORY.md")
	_, _, body := handwritten(string(data))
	return !slices.ContainsFunc(strings.Split(f.Body, "\n"), func(line string) bool {
		return strings.TrimSpace(line) != "" && !strings.Contains(body, strings.TrimSpace(line))
	})
}
