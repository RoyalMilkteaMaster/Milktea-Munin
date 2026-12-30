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
	rawTag    = regexp.MustCompile(`(?i)^<(?:pre|script|style|textarea)(?:[ >]|$)`)
	rawEnd    = regexp.MustCompile(`(?i)</(?:pre|script|style|textarea)>`)
	htmlTag   = regexp.MustCompile(`^</?[A-Za-z][A-Za-z0-9-]*(?:[ />]|$)`)
	inlineTag = regexp.MustCompile(`(?s)^<(?:[A-Za-z][A-Za-z0-9-]*(?:\s+[A-Za-z_:][\w.:-]*(?:\s*=\s*(?:[^\s"'=<>\x60]+|'[^']*'|"[^"]*"))?)*\s*/?` +
		`|/[A-Za-z][A-Za-z0-9-]*\s*|![A-Za-z][^>]*|\?.*?\?|!\[CDATA\[.*?\]\]|[A-Za-z][A-Za-z0-9+.-]+:[^\s<>]*)>`)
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
// 不重現完整的 Markdown 規則，只計「不論怎麼解讀都不在程式碼內」的引用。
// 少計只會多寫一份指引，誤計則會讓對話沒有指引。
func references(text string) (targets []string) {
	for _, part := range prose(strings.TrimPrefix(text, "\ufeff")) {
		for _, m := range reference.FindAllStringSubmatch(withoutCode(part), -1) {
			targets = append(targets, strings.ReplaceAll(m[1], `\ `, " "))
		}
	}
	return targets
}

// prose 以空白行與確定的區塊分段，不計的行去掉 @ 後保留，讓 withoutCode 仍看得到其中的反引號。
// 區塊從哪裡開始或結束有不同解讀時，放棄該段與之後的內容。
func prose(text string) (parts []string) {
	current := ""
	paragraph := false      // 上一行是段落文字，因此這一行即使縮排也不是程式碼
	unclear := false        // 這一段有表格、連結定義或連續的清單符號，之後縮排的行有不同解讀
	skip := byte(0)         // 在引言（>）或 HTML 區塊（<）內，到空白行為止
	closer, column := "", 0 // 所在區塊的結尾，與區塊起始符號的欄位
	for line := range strings.Lines(strings.ReplaceAll(text, "\r", "\n")) {
		line = strings.TrimRight(line, "\n")
		for i := strings.IndexByte(line, '\t'); i >= 0; i = strings.IndexByte(line, '\t') {
			line = line[:i] + strings.Repeat(" ", 4-i%4) + line[i+1:]
		}
		body := strings.Trim(line, " ")
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if body == "" {
			parts, current, paragraph, unclear = append(parts, current), "", false, false
			if closer == "" {
				skip = 0
			}
			continue
		}
		hidden := strings.ReplaceAll(line, "@", " ") + "\n"
		if closer != "" {
			ended := strings.HasPrefix(body, closer) && strings.Trim(body, closer[:1]) == ""
			if indent < column || ended && indent > column {
				return parts // 可能已隨清單項結束，或結尾符號只是內容
			}
			if closer == "-->" {
				ended = strings.Contains(body, closer)
			} else if closer == "<" {
				ended = rawEnd.MatchString(body)
			}
			if current += hidden; ended {
				closer = ""
			}
			continue
		}

		// 清單項之後的內容可能是另一種區塊。段落中的 2. 之類不一定是清單。
		certain, code := indent < 4, indent >= 4 && !paragraph
		column = indent
		for marker := listItem.FindString(body); marker != ""; marker = listItem.FindString(body) {
			number := strings.TrimRight(marker, " ")
			certain = certain && (current == "" || len(number) == 1 || number[:len(number)-1] == "1")
			code = code || len(marker)-len(number) > 4
			unclear = unclear || column > indent
			body, column = body[len(marker):], column+len(marker)
		}

		opens := ""
		if m := fence.FindStringSubmatch(body); m != nil {
			opens = m[1] + m[2]
		} else if strings.HasPrefix(body, "<!--") && !strings.Contains(body, "-->") {
			opens = "-->"
		} else if rawTag.MatchString(body) && !rawEnd.MatchString(body) {
			opens = "<"
		} else if strings.HasPrefix(body, "<?") || strings.HasPrefix(body, "<!") && !strings.HasPrefix(body, "<!--") {
			return parts
		}
		if opens != "" {
			// 縮排的 ``` 也可能是程式碼或段落文字，但兩種解讀在區塊之後相同。
			if skip == '<' || !certain && (indent < 4 || opens[0] != '`' && opens[0] != '~') {
				return parts
			}
			if closer = opens; certain && column == indent {
				parts, current, skip = append(parts, current), "", 0
			}
			current, paragraph = current+hidden, false
			continue
		}
		if skip != '<' && (strings.HasPrefix(body, ">") || htmlTag.MatchString(body)) {
			skip = body[0]
		}
		unclear = unclear || strings.Contains(body, "|") || strings.Contains(body, "]:")
		if skip != 0 || code || strings.HasPrefix(body, "<!--") || rawTag.MatchString(body) {
			current, paragraph = current+hidden, false
			continue
		}
		current += line + "\n"
		paragraph = !unclear && strings.Trim(body, "-=*_ ") != "" && body[0] != '#' // 標題與分隔線之後，縮排的行是程式碼
	}
	return append(parts, current)
}

// withoutCode 把行內程式碼、註解與 HTML 標籤換成反引號。段落可能從任何一行或表格的任何一格開始，
// 各種起點都配對一次，任一次落在程式碼內就算。
func withoutCode(text string) string {
	masked := []byte(text)
	for _, tags := range []bool{false, true} { // HTML 標籤內的反引號不一定算，兩種都試
		seen := make([]bool, len(text)) // 之後的結果只由位置決定，走過就不必重來
		for start := 0; start < len(text); {
			for i := start; i < len(text) && !seen[i]; {
				seen[i] = true
				size, code := 1, false
				switch rest := text[i:]; {
				case rest[0] == '\\':
					size = 2
				case tags && strings.HasPrefix(rest, "<!--"):
					if n := strings.Index(rest, "-->"); n >= 0 {
						size, code = n+len("-->"), true
					}
				case tags && rest[0] == '<' && strings.Contains(rest, ">"):
					if tag := inlineTag.FindString(rest); tag != "" {
						size, code = len(tag), true
					}
				case rest[0] == '`':
					// 開頭與結尾的反引號數量須相同，找不到結尾時就是一般文字。
					run := len(rest) - len(strings.TrimLeft(rest, "`"))
					size = run
					for at := run; at < len(rest); {
						n := strings.IndexByte(rest[at:], '`')
						if n < 0 {
							break
						}
						at += n
						length := len(rest[at:]) - len(strings.TrimLeft(rest[at:], "`"))
						if at += length; length == run {
							size, code = at, true
							break
						}
					}
				}
				if code {
					copy(masked[i:], strings.Repeat("`", size))
				}
				i += size
			}
			next := strings.IndexAny(text[start:], "\n|")
			if next < 0 {
				break
			}
			start += next + 1
		}
	}
	return string(masked)
}
