package memory

import (
	"cmp"
	"regexp"
	"strings"
	"unicode"
)

// redactor 遮蔽來源中可能是憑證的行。是不是憑證一律由 secret.go 判斷，這裡只決定標示詞影響的範圍，
// 而且不看標示詞以什麼形式出現。來源沒有經過使用者確認，值可能在標示詞之後的任何位置：
//   - 緊接的內容全部遮蔽。文件是所在的一段與下一段，標題另含整節。對話是這則訊息的其餘部分，直到對方回答完。
//   - 更後面的內容，凡是接在標示詞後會被判定為明確憑證的行都遮蔽，直到檔案或對話結束。
//
// 必須先於分項、日期過濾與分段，之後的步驟只會看到遮蔽後的文字。
type redactor struct {
	sealed bool       // 已出現私鑰的起始標記，之後的內容都不提供
	asked  bool       // 已出現標示詞
	named  string     // sealed 是因為檔名等名稱時，其中的標示詞
	last   hideReason // 最近一次出現標示詞的位置，供說明原因
	marker int        // 私鑰起始標記的位置，0 表示在沒有讀取的部分

	open, answered, asker bool // 對話中提到標示詞的一方在等待回答、對方已開始回答，以及是不是使用者提到的
}

// pemMarker 供略過不讀的部分使用，例如工具輸出。
var (
	pemMarker = []byte("-----BEGIN")
	pemStart  = regexp.MustCompile(`(?i)` + pemBlock)
	itemStart = regexp.MustCompile(`^(\s*)(?:[-*+]|\d+[.)])\s`)
)

// clean 回傳文件 shown 遮蔽後的文字，保留標題與清單的標記供分項。raw 是整理前的原文，兩者的行數相同。
func (r *redactor) clean(raw, shown string) (string, []hideReason) {
	text, _, reasons := r.mask(raw, shown, 0, false)
	return text, reasons
}

// say 遮蔽位於 at 的一則訊息，並回傳其中第一個原因。
func (r *redactor) say(user bool, at int, raw, shown string) (string, hideReason) {
	if r.answered && user == r.asker {
		r.open, r.answered = false, false
	}
	text, mentioned, reasons := r.mask(raw, shown, at, r.open)
	if mentioned {
		r.open, r.answered, r.asker = true, false, user
	} else if r.open && user != r.asker {
		r.answered = true
	}
	for _, reason := range reasons {
		if reason != (hideReason{}) {
			return text, reason
		}
	}
	return text, hideReason{}
}

// mask 的 all 表示整份文字都遮蔽。at 是訊息的位置，提到標示詞後不再依段落與標題縮小範圍，文件則為 0。
// reasons 是各行遮蔽的原因。
func (r *redactor) mask(raw, shown string, at int, all bool) (text string, mentioned bool, reasons []hideReason) {
	plain := plainText(shown)
	original, lines := strings.Split(shown, "\n"), strings.Split(plain, "\n")
	words := make([]string, len(lines)) // 各行提到的標示詞
	for i, line := range lines {
		if words[i] = SecretWords(line); words[i] == "" && original[i] != line {
			words[i] = SecretWords(original[i])
		}
		mentioned = mentioned || words[i] != ""
	}
	reasons = make([]hideReason, len(lines))
	explicitly := func(text string) []string {
		if mentioned || HasFixedCredential(text) { // 明確的憑證不是固定格式就是含有標示詞，其他文字不需再比對
			text = MaskSecrets(text)
		}
		return strings.Split(text, "\n")
	}
	masked := explicitly(shown)
	maskedPlain := masked
	if plain != shown {
		maskedPlain = explicitly(plain)
	}
	end := len(lines) // 起始標記所在的行
	if r.sealed {
		end = 0
	}
	for _, text := range []string{normalizeWidth(raw), normalizeWidth(plainText(raw))} {
		if found := pemStart.FindStringIndex(text); found != nil {
			line := strings.Count(text[:found[0]], "\n")
			if !r.sealed {
				r.marker = cmp.Or(at, line+1)
			}
			end, r.sealed = min(end, line), true
		}
	}

	section, fence := 0, ""
	hide, next, list, group := false, false, false, false // 這一段、下一段、這一段是清單項目、上一段介紹了整份清單
	fresh := true                                         // 上一行是空行或標題，這一行開始新的一段
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			fresh = fresh || fence == ""
			continue
		}
		heading := headingLine.FindStringSubmatch(line)
		before := fence
		if fence = nextFence(fence, line); before != "" {
			heading = nil
		}
		// 標題與分隔線不會是全部的回答，下一段仍須遮蔽。
		between := heading != nil || before == "" && fence == "" && !visible(line)
		if before == "" {
			indented, item := strings.TrimLeft(line, " \t") != line, listItem.MatchString(line)
			if heading != nil || item || fresh && !(list && indented) {
				group = item && (group || next && !list)
				hide, next, list = next || group, next && between, item
			}
		}
		if heading != nil && (section == 0 || len(heading[1]) <= section) {
			section = 0
			if words[i] != "" {
				section = len(heading[1])
			}
		}
		reason := r.last
		if words[i] != "" {
			hide, next, r.asked, all = true, true, true, all || at > 0
			reason, r.last = hideReason{kind: hiddenMention, word: words[i]}, hideReason{hiddenAfter, cmp.Or(at, i+1), words[i]}
		}
		fresh = heading != nil || fresh && between
		if i < end && !all && !hide && section == 0 && masked[i] == original[i] && maskedPlain[i] == line && !(r.asked && answers(line)) {
			continue
		}
		switch {
		case i >= end && r.named != "":
			reason = hideReason{kind: hiddenName, word: r.named}
		case i >= end:
			reason = hideReason{kind: hiddenMarker, at: r.marker}
		case words[i] == "" && (HasFixedCredential(line) || HasFixedCredential(original[i])), reason == hideReason{}:
			reason = hideReason{kind: hiddenFormat}
		}
		reasons[i] = reason
		switch start := itemStart.FindStringSubmatch(line); {
		case heading != nil:
			lines[i] = heading[1] + " " + Hidden
		case before != fence: // 程式碼區塊的界線，少了它會改變之後的分項
			lines[i] = before + fence // 其中一個必為空字串
		case start != nil:
			lines[i] = start[1] + "- " + Hidden
		default:
			lines[i] = Hidden
		}
	}
	return strings.Join(lines, "\n"), mentioned, reasons
}

// answers 表示這一行有任何一個詞接在標示詞後會成為明確的憑證，判斷沿用 secret.go。
func answers(line string) bool {
	const asked = "密碼是 "
	line = strings.TrimLeft(line[len(itemStart.FindString(line)):], "# ") // 清單編號不是內容
	return explicitSecret(asked+strings.Join(strings.Fields(line), "\n"+asked), "") != nil
}

// hideAll 在標題、檔名等名稱提到標示詞時，不提供它所指的全部內容。
func (r *redactor) hideAll(names ...string) {
	for _, name := range names {
		if CheckSecret(name, false) != nil || CheckSecret(plainText(name), false) != nil {
			r.sealed, r.named = true, cmp.Or(r.named, SecretWords(name), SecretWords(plainText(name)), "憑證")
		}
	}
}

// visible 表示遮蔽後仍有可供分類的內容。
func visible(text string) bool {
	return strings.ContainsFunc(strings.ReplaceAll(text, Hidden, ""), func(c rune) bool { return unicode.IsLetter(c) || unicode.IsDigit(c) })
}

// blankOut 去除不屬於使用者內容的部分，保留行數才能與原文對照。
func blankOut(text string) string { return strings.Repeat("\n", strings.Count(text, "\n")) }

// plainText 去除控制字元，來源文字不能改變終端機的顯示。
func plainText(text string) string {
	return strings.Map(func(c rune) rune {
		if c < ' ' && c != '\n' && c != '\t' || c >= 0x7f && c < 0xa0 {
			return -1
		}
		return c
	}, text)
}
