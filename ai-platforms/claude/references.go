package claude

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"milktea-munin/memory"
)

const (
	maxHops = 4 // Claude Code 載入引用的層數上限
	// ownGuidance 只出現在 guidance.md，用來分辨 Codex 版的區段。後者要求附上 --ai codex，不能取代本平台的指引。
	ownGuidance = "Munin 啟動訊息"
)

var (
	muninPart = regexp.MustCompile(`(?s)` + regexp.QuoteMeta(memory.GuidanceMarker) + `.*?` + regexp.QuoteMeta(end))
	listItem  = regexp.MustCompile(`^(?:[-*+]|\d{1,9}[.)])(?: +|$)`)
	fence     = regexp.MustCompile("^(?:(`{3,})[^`]*|(~{3,}).*)$")
	backticks = regexp.MustCompile("`+")
	// 空白依 JavaScript 的定義，包含全形空白與 BOM。
	reference = regexp.MustCompile(`(?:^|[\s\pZ\x{FEFF}])@((?:[^\s\pZ\x{FEFF}\\]|\\ )+)`)
)

// loadsGuidance 判斷 Claude Code 載入 path 時，是否會經由引用帶入完整的 Claude Code 版指引。
// 逐層走訪，因此每個檔案都以最短的路徑計算層數。讀不到的檔案 Claude Code 也不會載入。
func loadsGuidance(home, path string) bool {
	seen := map[string]bool{}
	for hop, files := 0, []string{path}; hop <= maxHops; hop++ {
		var next []string
		for _, file := range files {
			file, err := filepath.EvalSymlinks(file)
			if err != nil || seen[file] {
				continue
			}
			seen[file] = true
			data, err := memory.ReadRegular(file)
			if err != nil {
				continue
			}
			text := lf(string(data))
			if hop > 0 && slices.ContainsFunc(muninPart.FindAllString(text, -1), func(part string) bool { return strings.Contains(part, ownGuidance) }) {
				return true
			}
			for _, target := range references(muninPart.ReplaceAllString(text, "")) {
				if rest, found := strings.CutPrefix(target, "~/"); found {
					target = filepath.Join(home, rest)
				} else if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(file), target)
				}
				next = append(next, target)
			}
		}
		files = next
	}
	return false
}

// references 列出 text 以 @路徑 引用的檔案，不計程式碼、註解、引言與 HTML 區塊。
// 判斷不出時不計：多一份指引只是重複，誤計則會讓對話沒有指引。
func references(text string) (targets []string) {
	for _, paragraph := range paragraphs(strings.TrimPrefix(text, "\ufeff")) {
		for _, m := range reference.FindAllStringSubmatch(withoutCode(paragraph), -1) {
			targets = append(targets, strings.ReplaceAll(m[1], `\ `, " "))
		}
	}
	return targets
}

// paragraphs 依 Markdown 的區塊結構取出一般段落。
func paragraphs(text string) []string {
	list := []string{""}
	var items []int         // 所在各層清單項的內容起始欄
	closer, within := "", 0 // 所在區塊的結尾符號，與該區塊所在清單項的內容起始欄
	skipping := false       // 在引言或 HTML 區塊內，到空白行為止
	for line := range strings.Lines(text) {
		line = strings.TrimRight(strings.ReplaceAll(line, "\t", "    "), " \n")
		body := strings.TrimLeft(line, " ")
		indent, base := len(line)-len(body), 0
		if body == "" {
			list, skipping = append(list, ""), false
			continue
		}
		for len(items) > 0 && indent < items[len(items)-1] {
			items = items[:len(items)-1]
		}
		if len(items) > 0 {
			base = items[len(items)-1]
		}
		if closer != "" && base >= within {
			if closer == "-->" && strings.Contains(body, closer) ||
				indent-base < 4 && strings.HasPrefix(body, closer) && strings.Trim(body, closer[:1]) == "" {
				closer = ""
			}
			continue
		}
		closer = "" // 清單項結束時，其中的區塊也結束
		for indent-base < 4 {
			marker := listItem.FindString(body)
			if marker == "" {
				break
			}
			list, skipping = append(list, ""), false
			body = body[len(marker):]
			base = indent + len(marker)
			if spaces := len(marker) - len(strings.TrimRight(marker, " ")); spaces == 0 {
				base++
			} else if spaces > 4 {
				base -= spaces - 1
			}
			items, indent = append(items, base), indent+len(marker)
		}
		current := &list[len(list)-1]
		if indent-base >= 4 {
			if *current != "" { // 段落的續行，不是縮排程式碼
				*current += body + "\n"
			}
			continue
		}
		m := fence.FindStringSubmatch(body)
		switch {
		case body == "":
		case m != nil:
			closer, within, skipping = m[1]+m[2], base, false
			list = append(list, "")
		case strings.HasPrefix(body, "<!--"):
			if !strings.Contains(body, "-->") {
				closer, within = "-->", base
			}
			list = append(list, "")
		case skipping || body[0] == '>' || body[0] == '<':
			skipping = true
			list = append(list, "")
		case body[0] == '#' || strings.Trim(body, "-=*_ ") == "": // 標題與分隔線
			list = append(list, body, "")
		default:
			*current += body + "\n"
		}
	}
	return list
}

// withoutCode 把段落中的行內程式碼與註解換成一個反引號，使兩側文字不相連。
func withoutCode(text string) string {
	var out strings.Builder
	for text != "" {
		size, code := 1, false
		switch {
		case text[0] == '\\' && len(text) > 1:
			size = 2
		case strings.HasPrefix(text, "<!--"):
			if i := strings.Index(text, "-->"); i >= 0 {
				size, code = i+len("-->"), true
			}
		case text[0] == '`':
			// 開頭與結尾的反引號數量須相同，找不到結尾時就是一般文字。
			runs := backticks.FindAllStringIndex(text, -1)
			size = runs[0][1]
			for _, run := range runs[1:] {
				if run[1]-run[0] == runs[0][1] {
					size, code = run[1], true
					break
				}
			}
		}
		if code {
			out.WriteByte('`')
		} else {
			out.WriteString(text[:size])
		}
		text = text[size:]
	}
	return out.String()
}
