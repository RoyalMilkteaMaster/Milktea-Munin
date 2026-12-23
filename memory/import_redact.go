package memory

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// redactor 遮蔽來源中可能是憑證的行。是不是憑證一律由 secret.go 判斷，這裡只決定標示詞影響的範圍：
// 來源沒有經過使用者確認，而值可能在標示詞的下一行、下一段、同一個標題或下一則訊息。
// 必須先於分項、日期過濾與分段，之後的步驟只會看到遮蔽後的文字。
type redactor struct {
	sealed bool // 已出現私鑰的起始標記，之後的內容都不提供
	next   bool // 上一段提到標示詞，下一段可能就是值
}

// pemMarker 供略過不讀的部分使用，例如工具輸出。
var (
	pemMarker = []byte("-----BEGIN")
	pemStart  = regexp.MustCompile(`(?i)` + pemBlock)
	itemStart = regexp.MustCompile(`^(\s*)(?:[-*+]|\d+[.)])\s`)
)

// clean 回傳 shown 遮蔽後的文字，保留標題與清單的標記供分項。raw 是整理前的原文，兩者的行數相同。
func (r *redactor) clean(raw, shown string) string {
	plain := plainText(shown)
	original, lines := strings.Split(shown, "\n"), strings.Split(plain, "\n")
	words, any := make([]bool, len(lines)), false // 各行是否提到標示詞
	for i, line := range lines {
		words[i] = SecretWords(line) != "" || original[i] != line && SecretWords(original[i]) != ""
		any = any || words[i]
	}
	mask := func(text string) []string {
		if any || HasFixedCredential(text) { // 明確的憑證不是固定格式就是含有標示詞，其他文字不需再比對
			text = MaskSecrets(text)
		}
		return strings.Split(text, "\n")
	}
	masked := mask(shown)
	maskedPlain := masked
	if plain != shown {
		maskedPlain = mask(plain)
	}
	end := len(lines) // 起始標記所在的行
	if r.sealed {
		end = 0
	}
	for _, text := range []string{normalizeWidth(raw), normalizeWidth(plainText(raw))} {
		if at := pemStart.FindStringIndex(text); at != nil {
			end, r.sealed = min(end, strings.Count(text[:at[0]], "\n")), true
		}
	}

	section, fence := 0, ""
	hide, list, group := false, false, false // 這一段其餘的行、這一段是清單項目、上一段介紹了整份清單
	fresh := true                            // 上一行是空行或標題，這一行開始新的一段
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			fresh = fresh || fence == ""
			continue
		}
		heading := headingLine.FindStringSubmatch(line)
		if fence != "" {
			heading = nil
		} else {
			indented, item := strings.TrimLeft(line, " \t") != line, listItem.MatchString(line)
			if heading != nil || item || fresh && !(list && indented) {
				group = item && (group || r.next && !list)
				hide, r.next, list = r.next || group, false, item
			}
		}
		if heading != nil {
			if level := len(heading[1]); section == 0 || level <= section {
				section = 0
				if words[i] {
					section = level
				}
			}
		} else if words[i] {
			hide, r.next = true, true
		}
		before := fence
		fence = nextFence(fence, line)
		fresh = heading != nil
		if i < end && !hide && section == 0 && !words[i] && masked[i] == original[i] && maskedPlain[i] == line {
			continue
		}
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
	return strings.Join(lines, "\n")
}

// hideAll 在標題、檔名等名稱提到標示詞時，不提供它所指的全部內容。
func (r *redactor) hideAll(names ...string) {
	r.sealed = r.sealed || slices.ContainsFunc(names, func(name string) bool {
		return CheckSecret(name, false) != nil || CheckSecret(plainText(name), false) != nil
	})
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
