package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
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

	closing = `[\s"'` + "`" + `*_~\\>\p{Pe}\p{Pf}\p{Pi}]*`    // 標示詞與符號之間的引號、括號與 Markdown 標記
	opening = `[\s"'` + "`" + `*_~\\<|>\p{Ps}\p{Pi}\p{Pf}-]*` // 符號與值之間的
	assign  = `(?:[:=]+>?|-+>|[→⇒➜])`
	value   = `[^\s"'` + "`" + `*_~\\()\[\]<>「」『』【】“”‘’|,，.。;；、-]`
)

// pemBlock 從 PEM 的起始標記到文字結束。正文與結尾沒有可靠的寫法，因此不找結尾標記，也不檢查後面的內容，寧可多遮。
const pemBlock = `-----BEGIN(?s:.*)`

var pemStart = regexp.MustCompile(`(?i)-----BEGIN`)

func hasPEM(text string) bool { return pemStart.MatchString(normalizeWidth(text)) }

// untilPEM 保留到起始標記所在的那一行。標記留著，內容才仍會被判為含憑證。
func untilPEM(text string) string {
	end := 0
	for line := range strings.Lines(text) {
		if end += len(line); hasPEM(line) {
			break
		}
	}
	return text[:end]
}

const maskedReason = "有內容在私鑰等 PEM 的起始標記之後，任何參數都不能放行，未提供。請告知使用者自行開啟檔案移除，不要代為開啟或轉述"

const rewordAdvice = "若是憑證請移除。若只是說明文字，請拿掉標示詞後面的冒號、等號、箭頭，或「是、為、is」等連接詞，再執行一次"

// mark 是一個標點或包裝字元。固定格式的開頭與值可以分別被任何標點包住，因此以 Unicode 類別忽略，不列舉。
// markGap 是開頭與值之間可以忽略的標點，兩邊都有標點時中間也可以有空白。
const (
	mark    = `[\p{P}\p{S}]`
	markGap = `(?:` + mark + `*|` + mark + `+\s+` + mark + `+)`
)

// bearerGap 是 Bearer 與值之間可以忽略的部分：空白與兩側的標點、指定值的符號與連接詞，或只有標點。
// 只隔一個用來連接名稱或並列的標點時不算，例如 bearer_v2、Bearer/OAuth2。空白後面單獨的「-」是清單項目，也不算。
const bearerGap = `(?:` + mark + `*(?:[^\P{P}-]|[\s\p{S}])*(?:\s` + mark + `*|(?:` + assign + `|is|are|was|是|為|为)(?:\s|` + mark + `)*)` +
	`|[^\P{P}\p{Pc}\p{Pd}/.,;?#&@、。]|\p{S}|` + mark + `{2,})`

// mixed 是大小寫或數字與字母夾雜之處。隨機值到處都有，一般字詞很少，用來認出被「-」「_」隔開而沒有連續長字串的值。
const mixed = `(?:\d[a-z]|(?-i:[a-z][A-Z]))`

// fixedCredential 是不需標示詞就能認出的格式，記憶與可攜需求共用這一份。
// 開頭之後須有夠長的連續英數字或像隨機值，npm_config_userconfig、sk-learn-tutorials 這類由一般字詞組成的名稱不算。
// glpat- 的值只有 20 字元，AIza 的值常含「-」「_」，因此條件較嚴。路徑整理會把網址的「//」變成「/」，因此不限斜線數量。sk- 見 skKey。
// 開頭前面不能是英數字。「_」可能是 Markdown 標記，\b 會把它當成同一個字詞，因此另外列出。
var fixedCredential = regexp.MustCompile(`(?i)` + pemBlock + `|:/+[^/\s@]+:[^/\s@]*@|(?:\b|_)(?:eyJ` + markGap + `[\w-]{10,}\.` +
	`|(?:gh[pousr]_|github_pat_|glpat-|xox[abeprs]-)` + markGap + `[\w-]*[a-z0-9]{16,}|(?:npm_|hf_|AKIA)` + markGap + `[a-z0-9]{16,}` +
	`|glpat-` + markGap + `(?:[\w-]{10,}` + mixed + `|` + mixed + `[\w-]{10,})|(?-i:AIza)` + markGap + `[\w-]{12,})` +
	`|bearer` + bearerGap + `(?:\S*\d|[A-Za-z0-9._~+/=-]{16,})`)

// skValue 是 sk- 開頭的值，依序為前面的「_」、標點、已知前段、標點與之後的部分。ant- 後面只認 api03 這類短代號，否則值的第一段會被當成前段。
// 標點的規則同 markGap，但緊接著的「-」「_」是值的一部分。
var skValue = regexp.MustCompile(`(?i)(?:\b|(_+))sk-` + skGap + `(proj-|lf-|ant-[a-z]{1,8}\d{0,2}-)?` + skGap + `([\w-]*)`)

const skGap = `(` + mark + `+\s+` + mark + `+|(?:[^\P{P}_-]|\p{S})*)`

var (
	skShape = regexp.MustCompile(`(?i)\d|[a-z]{16}|[a-f]{8}(?:-[a-f]{4}){3}-[a-f]{12}`)
	skMixed = regexp.MustCompile(`[a-z][A-Z]|[A-Z]{2}[a-z]`)
)

// skKey 找出第一個 sk- 開頭的金鑰。值的寫法太多，因此反過來認一般名稱：已知前段之後未滿 12 字元，或以「-」「_」分開的每一段都是未滿 16 字母的英文字詞才放行。
// 其餘含數字、任一段達 16 字母、UUID 的排列，以及達 16 字元且有一段夾雜大小寫的，都算金鑰。
// 只有一段的也算，它與一般長字詞分不出來，寧可多拒。
func skKey(text string) []int {
	for from := 0; ; {
		m := skValue.FindStringSubmatchIndex(text[from:])
		if m == nil {
			return nil
		}
		rest := text[from+m[10] : from+m[11]]
		if m[2] >= 0 { // 前後成對的「_」是 Markdown 標記，不算值的一部分
			rest = strings.TrimSuffix(rest, text[from+m[2]:from+m[3]])
		}
		value := rest
		if m[6] >= 0 {
			value = text[from+m[6]:from+m[7]] + rest
		}
		single := strings.Trim(rest, "-_") // 不成對的標記也不分段
		if len(rest) >= 12 && (skShape.MatchString(value) || len(value) >= 16 && skMixed.MatchString(value)) ||
			len(single) >= 12 && !strings.ContainsAny(single, "-_") {
			return []int{from + m[0], from + m[1]}
		}
		if m[4] < m[5] || m[8] < m[9] { // 隔著標點的也可能是另一個金鑰，從它重新判斷
			from += m[10]
		} else {
			from += m[1]
		}
	}
}

// HasFixedCredential 表示文字含固定格式的憑證，不含只靠標示詞判斷的情況。
func HasFixedCredential(text string) bool {
	text = normalizeWidth(text)
	return fixedCredential.MatchString(text) || skKey(text) != nil
}

const fixedReason = "內容符合私鑰等 PEM 區塊、存取代碼、Bearer 或含密碼網址的固定格式"

// explicit 是一律拒絕的情況。find 回傳相符的位置，有標示詞時，第一個群組是標示詞。
// 拿掉連接符號後仍會成為 Bearer 固定格式的寫法列在第一項，避免給出行不通的改寫建議。
var explicit = []struct {
	find         func(string) []int
	reason, next string
}{
	{fixedCredential.FindStringSubmatchIndex, fixedReason, "請移除後再執行"},
	{skKey, fixedReason, "請移除後再執行"},
	{regexp.MustCompile(`(?i)(` + secretLabel + `)` + secretSuffix + closing + assign + opening + value).FindStringSubmatchIndex,
		"%s後面以冒號、等號或箭頭指定了值", rewordAdvice},
	// 以文字連接時，值含數字或加上引號才算明確，例如「密碼是 123」。「是否」不是指定值。
	{regexp.MustCompile(`(?i)(` + secretLabel + `)` + secretSuffix + closing + `(?:is|are|was|是|為|为)\s*(?:["'` + "`" + `「『“‘]\S|(?:[^\s否]\S*)?\d)`).FindStringSubmatchIndex,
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
		if err.Next == rewordAdvice {
			err.Next += "，之後可由使用者以 --not-secret 確認"
		}
		return err
	}
	if words := SecretWords(text); words != "" && !notSecret {
		return &NeedsConfirmation{"內容提到" + words + "，無法確認是否含有憑證。請使用者檢查，確認不是憑證後，以相同參數加上 --not-secret 執行"}
	}
	return nil
}

// explicitSecret 只檢查一律拒絕的情況。next 是下一步，空字串表示採用該情況的一般建議。
func explicitSecret(text, next string) *SecretError {
	text = normalizeWidth(text)
	for _, e := range explicit {
		if m := e.find(text); m != nil {
			if next == "" {
				next = e.next
			}
			if len(m) > 2 {
				return &SecretError{fmt.Sprintf(e.reason, quoteWord(text[m[2]:m[3]])), next}
			}
			return &SecretError{e.reason, next}
		}
	}
	return nil
}

// EnteredPath 將命令收到的路徑轉為完整路徑，所有會保存或用來衍生其他值的路徑都由此取得。
// 整理會消去「..」與它前面的目錄，連結會隱藏實際位置，因此依序檢查收到的原值、整理後的路徑、每一層連結的目標與解開連結後的位置。
// 相對路徑以 base 為準，空字串表示目前的工作目錄，它同樣是輸入。next 是被拒時的下一步。
// 回傳的路徑不解開連結，保存的才是使用者指定的名稱。
func EnteredPath(base, path, next string) (string, error) {
	if err := explicitSecret(path, next); err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		if base == "" {
			var err error
			if base, err = os.Getwd(); err != nil {
				return "", err
			}
		}
		if err := explicitSecret(base, next); err != nil {
			return "", err
		}
		path = base + string(filepath.Separator) + path
	}
	path = filepath.Clean(path)
	targets, unsure := followLinks(path)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		targets = append(targets, real) // Windows 的短檔名在這裡還原
	}
	for _, at := range append(targets, path) {
		if err := explicitSecret(at, next); err != nil {
			return "", err
		}
	}
	return path, unsure
}

// followLinks 逐層解開 path 的連結，回傳每一層的目標與最後的位置，不存在的部分照樣保留。
// 無法讀取、連結循環，或不存在的位置後面還有「..」時，不能確認指向哪裡，回傳錯誤與已讀到的目標。
func followLinks(path string) (targets []string, err error) {
	unsure := InvalidInput("無法確認路徑中的連結指向哪裡，未變更。請使用者檢查連結與讀取權限，或改用其他位置")
	for range 255 {
		link, rest, ok := firstLink(path)
		if !ok {
			return targets, unsure
		}
		if link == "" {
			return append(targets, filepath.Clean(path)), nil
		}
		target, err := os.Readlink(link)
		if err != nil {
			return targets, unsure
		}
		targets = append(targets, target)
		if !filepath.IsAbs(target) {
			target = filepath.Dir(link) + string(filepath.Separator) + target
		}
		path = target + rest
	}
	return targets, unsure
}

// firstLink 找出完整路徑中最上層的連結與它後面的部分，沒有連結時為空字串。ok 為 false 表示不能確認。
func firstLink(path string) (link, rest string, ok bool) {
	for i := len(filepath.VolumeName(path)) + 1; i <= len(path); i++ {
		if i < len(path) && !os.IsPathSeparator(path[i]) {
			continue
		}
		info, err := os.Lstat(path[:i])
		switch {
		case errors.Is(err, fs.ErrNotExist): // 後面沒有可以讀取的連結
			return "", "", !slices.Contains(strings.Split(filepath.ToSlash(path[i:]), "/"), "..")
		case err != nil:
			return "", "", false
		case info.Mode()&fs.ModeSymlink != 0:
			return path[:i], path[i:], true
		}
	}
	return "", "", true
}

// Hidden 取代不能輸出的文字。
const Hidden = "（疑似含憑證，未顯示）"

// MaskSecrets 遮蔽文字中一律拒絕的憑證，其他內容不變。這是輸出前的共同出口，不需要知道文字由哪些欄位組成。
// 私鑰從起始標記到文字結束都要遮蔽，值也可能在標示詞的下一行，因此以全文比對，遮蔽相符內容經過的每一行。該行在相符處以前的最後一個「：」以前保留，
// 使用者才知道是哪一項。
func MaskSecrets(text string) string {
	normal := normalizeWidth(text) // 換行不變，因此行數與原文相同
	var starts []int               // 各行在 normal 中的起點
	for i, line := 0, ""; i <= len(normal); i += len(line) + 1 {
		starts = append(starts, i)
		line, _, _ = strings.Cut(normal[i:], "\n")
	}
	hits := map[int]int{} // 行號對應該行最先相符的位置
	for _, e := range explicit {
		for from := 0; from < len(normal); {
			at := e.find(normal[from:])
			if at == nil {
				break
			}
			begin, end := from+at[0], from+at[1]
			for i := sort.SearchInts(starts, begin+1) - 1; i < len(starts) && starts[i] < end; i++ {
				column := max(0, begin-starts[i])
				if old, ok := hits[i]; !ok || column < old {
					hits[i] = column
				}
			}
			_, size := utf8.DecodeRuneInString(normal[begin:])
			from = begin + size // 相符的範圍內可能還有另一個標示詞，值在更後面
		}
	}
	lines := strings.Split(text, "\n")
	for i, column := range hits {
		keep, width := 0, 0
		for at, c := range lines[i] {
			if width += len(normalizeWidth(string(c))); width > column {
				break
			}
			if c == '：' {
				keep = at + len("：")
			}
		}
		lines[i] = lines[i][:keep] + Hidden
	}
	return strings.Join(lines, "\n")
}

// Withheld 是不能輸出這筆內容的原因，可以輸出時為空字串。所有輸出條目內容的功能都以此判斷，不引用標題與正文。
// 只套用一律拒絕的情況，提到標示詞的內容由各命令決定。
func (e StoredEntry) Withheld() string {
	if e.afterPEM {
		return maskedReason
	}
	err := explicitSecret(strings.Join([]string{e.plain(), e.ID, e.Kind, e.Status, e.Level}, "\n"), "")
	if err == nil {
		err = explicitSecret(e.Path, "")
	}
	if err == nil {
		return ""
	}
	what := "有內容"
	if e.ID != "" && explicitSecret(e.ID, "") == nil {
		what = "條目 " + e.ID + " "
	}
	return what + "含明確的憑證，任何參數都不能放行，未提供：" + err.Reason + "。請告知使用者自行開啟檔案移除，不要代為開啟或轉述"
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
