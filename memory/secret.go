package memory

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// 憑證規則的完整定義與不涵蓋的情況見 docs/memory-write.md。結果只有兩種：
// 明確的憑證一律拒絕，任何旗標都不能放行；只提到標示詞時待確認，由使用者對看過的內容放行。
// 有標示詞就不會靜默保存，因此不需逐一列舉分隔方式與值的格式。

// SecretError 表示文字含明確的憑證。訊息只含標示詞，不含原文。
type SecretError struct{ Reason, Next string }

func (e *SecretError) Error() string {
	return "含明確的憑證，任何參數都不能放行：" + e.Reason + "。" + e.Next
}

const (
	// secretLabel 是憑證的標示詞。英文長詞不限前後文字，DB_PASSWORD 與 dbPassword 也算；短詞須獨立出現。
	secretLabel = `(?:pass[ _-]?(?:word|wd|phrase|code|key)|pwd|secret|token|credential|bearer|authorization|cookie|mnemonic` +
		`|session[ _-]?(?:id|key)|(?:recovery|seed)[ _-]?phrase|one[ _-]?time[ _-]?(?:pass|code)` +
		`|(?:api|access|private|encryption|signing|master|license|ssh|client|service|auth|account|storage)[ _-]?key` +
		`|(?:verification|security|recovery|backup|access|auth|authentication|login|confirmation|activation)[ _-]?code` +
		`|(?:\b|_)(?:pin|otp|totp|pw|psk|cvv|cvc)(?:\b|_|\d)` +
		`|密[碼码]|口令|帳密|[账帐]密|[密金私][鑰钥]|[權权]杖|令牌|[憑凭][證证]|助[記记][詞词]|存取代[碼码]` +
		`|(?:[驗验認认][證证]|授[權权]|通行|安全|[動动][態态]|解[鎖锁]|救援|[備备][用援]|復原|复原|恢[復复]|存取|[確确][認认]|[啟启][用動动]|一次性|配[對对]|提款)[碼码])`

	// secretSuffix 是不改變標示詞意義的後綴：複數、「碼」、編號與括號內的補充。
	secretSuffix = `s?(?:\s*[碼码值])?(?:\s*\d+)?(?:\s*[(\[【][^()\[\]【】\n]{0,40}[)\]】])?`

	closing = `[\s"'` + "`" + `*_~\\)\]>」』”’]*`     // 標示詞與符號之間的引號、括號與 Markdown 標記
	opening = `[\s"'` + "`" + `*_~\\(\[<「『【“‘|>-]*` // 符號與值之間的
	assign  = `(?:[:=]+>?|-+>|[→⇒➜])`
	value   = `[^\s"'` + "`" + `*_~\\()\[\]<>「」『』【】“”‘’|,，.。;；、-]`
)

const rewordAdvice = "若是憑證請移除。若只是說明文字，請拿掉標示詞後面的冒號、等號、箭頭，或「是、為、is」等連接詞，再執行一次，之後可由使用者以 --not-secret 確認"

// explicit 是一律拒絕的情況。有標示詞時，第一個群組是標示詞。
// 拿掉連接符號後仍會成為 Bearer 固定格式的寫法列在第一項，避免給出行不通的改寫建議。
var explicit = []struct {
	pattern      *regexp.Regexp
	reason, next string
}{
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(?:gh[pousr]_|github_pat_|sk-|xox[abprs]-|AKIA|AIza)[A-Za-z0-9_-]{12,}|\beyJ[A-Za-z0-9_-]{10,}\.` +
		`|://[^/\s:@]+:[^/\s@]+@|(?i:bearer(?:\s+|` + closing + `(?:` + assign + `|is|are|was|是|為|为)` + opening + `))(?:\S*\d|[A-Za-z0-9._~+/=-]{16,})`),
		"內容符合私鑰、存取代碼、Bearer 或含密碼網址的固定格式", "請移除後再執行"},
	{regexp.MustCompile(`(?i)(` + secretLabel + `)` + secretSuffix + closing + assign + opening + value),
		"%s後面以冒號、等號或箭頭指定了值", rewordAdvice},
	// 以文字連接時，值含數字或加上引號才算明確，例如「密碼是 123」。「是否」不是指定值。
	{regexp.MustCompile(`(?i)(` + secretLabel + `)` + secretSuffix + closing + `(?:is|are|was|是|為|为)\s*(?:["'` + "`" + `「『“‘]\S|(?:[^\s否]\S*)?\d)`),
		"%s後面以「是、為、is」等連接詞接上含數字或引號的值", rewordAdvice},
}

// mentions 是待確認的情況，標示詞在其中一個群組。後兩項常有其他意義，指定值時才算。
var mentions = regexp.MustCompile(`(?i)(` + secretLabel + `)` +
	`|(pass|key|auth|pin|otp|pw)` + secretSuffix + closing + assign + opening + value +
	`|(code|代[碼码])` + secretSuffix + closing + assign + opening + `\S*\d`)

// CheckSecret 檢查要保存或輸出的文字。明確的憑證為 *SecretError，無法判斷時為 *NeedsConfirmation。
// notSecret 表示使用者本人看過這份文字並確認不是憑證，只影響後者。
func CheckSecret(text string, notSecret bool) error {
	if err := explicitSecret(text, ""); err != nil {
		return err
	}
	if words := SecretWords(text); words != "" && !notSecret {
		return &NeedsConfirmation{"內容提到" + words + "，無法確認是否含有憑證。請使用者檢查，確認不是憑證後，以相同參數加上 --not-secret 執行"}
	}
	return nil
}

// explicitSecret 只檢查一律拒絕的情況。next 是下一步，空字串表示採用該情況的一般建議。
func explicitSecret(text, next string) error {
	text = normalizeWidth(text)
	for _, e := range explicit {
		if m := e.pattern.FindStringSubmatch(text); m != nil {
			if next == "" {
				next = e.next
			}
			if len(m) > 1 {
				return &SecretError{fmt.Sprintf(e.reason, quoteWord(m[1])), next}
			}
			return &SecretError{e.reason, next}
		}
	}
	return nil
}

// SecretWords 列出觸發待確認的標示詞，沒有時為空字串。
func SecretWords(text string) string {
	var words []string
	for _, m := range mentions.FindAllStringSubmatch(normalizeWidth(text), -1) {
		if word := quoteWord(m[1] + m[2] + m[3]); !slices.Contains(words, word) {
			words = append(words, word)
		}
	}
	return strings.Join(words, "、")
}

// quoteWord 去除短詞比對時帶到的相鄰數字與底線，不輸出值的任何部分。
func quoteWord(word string) string { return "「" + strings.Trim(word, "_0123456789") + "」" }

// normalizeWidth 將全形字元與相似符號轉為半形，並移除看不見的字元。
func normalizeWidth(text string) string {
	return strings.Map(func(c rune) rune {
		switch {
		case c >= '！' && c <= '～':
			return c - '！' + '!'
		case strings.ContainsRune("﹕︰∶꞉", c):
			return ':'
		case c == '﹦':
			return '='
		case c != '\n' && unicode.IsSpace(c):
			return ' '
		case unicode.Is(unicode.Cf, c), unicode.Is(unicode.Variation_Selector, c):
			return -1
		}
		return c
	}, text)
}
