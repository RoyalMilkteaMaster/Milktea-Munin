package memory

import (
	"regexp"
	"strings"
	"unicode"
)

// 憑證規則的完整定義與不涵蓋的情況見 docs/memory-write.md。
// 有標示詞就不會靜默保存：明確指定值時拒絕，其他情況由使用者判斷，因此不需逐一列舉分隔方式與值的格式。

// ErrSecret 表示內容含憑證，不能由使用者放行。
const ErrSecret InvalidInput = "內容含密碼、金鑰或存取代碼，這類資料不保存為記憶。請移除後重試，若只是說明文字，請改寫成不在標示詞後接冒號或等號"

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

var (
	labelled = regexp.MustCompile(`(?i)` + secretLabel)

	assigned = []*regexp.Regexp{
		regexp.MustCompile(`(?i)` + secretLabel + secretSuffix + closing + assign + opening + value),
		// 以文字連接時，值含數字或加上引號才算明確，例如「密碼是 123」。
		regexp.MustCompile(`(?i)` + secretLabel + secretSuffix + closing + `(?:is|are|was|是|為|为)(?:\s*["'` + "`" + `「『“‘]\S|\s*\S*\d)`),
		// 沒有標示詞也能辨認的固定格式。
		regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(?:gh[pousr]_|github_pat_|sk-|xox[abprs]-|AKIA|AIza)[A-Za-z0-9_-]{12,}|\beyJ[A-Za-z0-9_-]{10,}\.`),
		regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`),
	}

	// 這些詞常有其他意義，明確指定值時才由使用者判斷。
	ambiguous = regexp.MustCompile(`(?i)(?:pass|key|auth|pin|otp|pw)` + secretSuffix + closing + assign + opening + value +
		`|(?:code|代[碼码])` + secretSuffix + closing + assign + opening + `\S*\d`)
)

// CheckSecret 檢查要保存或輸出的文字。含憑證時為 ErrSecret，無法判斷時為 *NeedsConfirmation，訊息都不含原文。
// notSecret 表示使用者本人已確認無法判斷的內容不是憑證，不能放行明確的憑證。
func CheckSecret(text string, notSecret bool) error {
	text = normalizeWidth(text)
	for _, pattern := range assigned {
		if pattern.MatchString(text) {
			return ErrSecret
		}
	}
	if !notSecret && (labelled.MatchString(text) || ambiguous.MatchString(text)) {
		return &NeedsConfirmation{"內容提到密碼、金鑰或存取代碼，無法確認是否含有憑證。請使用者檢查，確認不含後以相同參數加上 --not-secret 執行"}
	}
	return nil
}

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
