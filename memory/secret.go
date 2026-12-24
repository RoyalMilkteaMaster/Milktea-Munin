package memory

import (
	"cmp"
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

// pemStart 是 PEM 的起始標記。正文與結尾沒有可靠的寫法，因此不找結尾標記，也不檢查後面的內容，寧可多遮。
var pemStart = regexp.MustCompile(`(?i)-----BEGIN`)

func hasPEM(text string) bool { return pemStart.MatchString(normalizeWidth(text)) }

// findPEM 回傳第一個起始標記的結尾在原文中的位置，沒有時為 -1。
func findPEM(text string) int {
	at := pemStart.FindStringIndex(normalizeWidth(text))
	if at == nil {
		return -1
	}
	width := 0
	for i, c := range text {
		if width == at[1] {
			return i
		}
		width += len(normalizeWidth(string(c)))
	}
	return len(text)
}

const (
	maskedReason = "有內容在私鑰等 PEM 的起始標記之後，任何參數都不能放行，未提供。請告知使用者自行開啟檔案移除整段私鑰，不要只刪除標記那一行，也不要代為開啟或轉述"
	// maskedAdvice 不寫出憑證的標示詞，否則整段訊息不顯示。
	maskedAdvice = "請使用者自行開啟檔案移除整個 PEM 區塊，不要只刪除標記那一行，否則後面的內容會變成可以讀取"
)

const rewordAdvice = "若是憑證請移除。若只是說明文字，請拿掉標示詞後面的冒號、等號、箭頭，或「是、為、is」等連接詞，再執行一次"

// 固定格式是不需標示詞就能認出的憑證，記憶與可攜需求共用這一份。結果須與包裝無關：開頭之前、開頭與值之間、
// 值之後的標點、符號與空白都不影響判斷。因此先找出開頭，略過後面所有的包裝字元，再看值是否符合，不描述包裝可以怎麼寫。
var (
	// loginURL 是含帳號密碼的網址。路徑整理會把「//」變成「/」，因此不限斜線數量。
	loginURL = regexp.MustCompile(`:/+[^/\s@]+:[^/\s@]*@`)
	// credentialStart 的群組依序為 sk-、GitHub 與 Slack、glpat-、緊接長字串的、JWT、Google 與 Bearer。
	credentialStart = regexp.MustCompile(`(?i)(sk-)|(gh[pousr]_|github_pat_|xox[abeprs]-)|(glpat-)|(npm_|hf_|AKIA)|(eyJ)|((?-i:AIza))|(bearer)`)
	wordRun         = regexp.MustCompile(`(?i)^[\w-]*`)

	// 值的條件。須有夠長的連續英數字或像隨機值，npm_config_userconfig 這類由一般字詞組成的名稱不算。
	// glpat- 的值只有 20 字元，因此另以大小寫或數字與字母夾雜之處認出，隨機值到處都有，一般字詞很少。
	longRun    = regexp.MustCompile(`(?i)[a-z0-9]{16}`)
	longFront  = regexp.MustCompile(`(?i)^[a-z0-9]{16}`)
	mixedEnd   = regexp.MustCompile(`(?i)[\w-]{10}(?:\d[a-z]|(?-i:[a-z][A-Z]))`)
	mixedFront = regexp.MustCompile(`(?i)^(?:\d[a-z]|(?-i:[a-z][A-Z]))[\w-]{10}`)
	jwtHeader  = regexp.MustCompile(`(?i)[\w-]{10}\.`)
	googleKey  = regexp.MustCompile(`(?i)[\w-]{12}`)
	bearerRun  = regexp.MustCompile(`(?i)[a-z0-9._~+/=-]{16}`)

	// skFront 是已知前段。ant- 後面只認 api03 這類短代號，否則值的第一段會被當成前段。
	skFront = regexp.MustCompile(`(?i)^(?:proj-|lf-|ant-[a-z]{1,8}\d{0,2}-)`)
	skShape = regexp.MustCompile(`(?i)\d|[a-z]{16}|[a-f]{8}(?:-[a-f]{4}){3}-[a-f]{12}`)
	skMixed = regexp.MustCompile(`[a-z][A-Z]|[A-Z]{2}[a-z]`)

	bearerName = regexp.MustCompile(`^[\p{Pc}\p{Pd}/.,;?#&@、。]?`) // 連接名稱或並列的標點，例如 bearer_v2、Bearer/OAuth2
	bearerSet  = regexp.MustCompile(`[:=→⇒➜]|->`)                 // 指定值的符號
	bearerIs   = regexp.MustCompile(`(?i)^(?:is|are|was|是|為|为)`)
)

// wrapping 是不影響判斷的字元。「-」「_」也可能屬於值，因此各條件從值以前的包裝開始比對，兩種解讀都涵蓋。
func wrapping(c rune) bool { return unicode.IsPunct(c) || unicode.IsSymbol(c) || unicode.IsSpace(c) }

// eachFixed 依序回報 text 中固定格式的憑證，直到 found 回傳 false。text 須經過 normalizeWidth。
// PEM 從起始標記到文字結尾，與其他格式是否重疊無關。網址為整段。其他從開頭到值的第一個字元，值不含換行，因此涵蓋它經過的每一行。
func eachFixed(text string, found func(begin, end int) bool) {
	if at := pemStart.FindStringIndex(text); at != nil && !found(at[0], len(text)) {
		return
	}
	for _, m := range loginURL.FindAllStringIndex(text, -1) {
		if !found(m[0], m[1]) {
			return
		}
	}
	skip := func(from int) int { return len(text) - len(strings.TrimLeftFunc(text[from:], wrapping)) }
	// 同一段連續字元內可能有很多開頭，記住這一段的範圍與已確定不符的條件，才不會重複檢查。
	runFrom, runEnd := 0, 0
	run := func(at int) int {
		if at < runFrom || at >= runEnd {
			runFrom, runEnd = at, at+len(wordRun.FindString(text[at:]))
		}
		return runEnd
	}
	failed := map[*regexp.Regexp][2]int{}
	has := func(rule *regexp.Regexp, from, end int) bool {
		if f, ok := failed[rule]; ok && f[0] <= from && f[1] == end {
			return false
		}
		if rule.MatchString(text[from:end]) {
			return true
		}
		failed[rule] = [2]int{from, end}
		return false
	}
	// skKey 判斷 sk- 與已知前段 front 之後的值。值的寫法太多，因此反過來認一般名稱：未滿 12 字元，或以「-」「_」分開的每一段都是未滿 16 字母的英文字詞才放行。
	// 其餘含數字、任一段達 16 字母、UUID 的排列，以及達 16 字元且有一段夾雜大小寫的，都算金鑰。只有一段的也算，它與一般長字詞分不出來，寧可多拒。
	// marks 是 sk- 前面的「_」數量，值的結尾也恰好有這麼多時是成對的 Markdown 標記，不算值的一部分。
	skKey := func(front string, from, end, marks int) bool {
		if value := text[from:end]; marks > 0 && len(value)-len(strings.TrimRight(value, "_")) == marks {
			end -= marks
		}
		head := front + text[from:min(end, from+32)] // UUID 的第一段可能被當成前段
		if end-from >= 12 && (skShape.MatchString(head) || has(skShape, from, end) ||
			len(front)+end-from >= 16 && (skMixed.MatchString(head) || has(skMixed, from, end))) {
			return true
		}
		single := strings.Trim(text[from:end], "-_")
		return len(single) >= 12 && !strings.ContainsAny(single, "-_")
	}
	sk := func(begin, from int) (at int, ok bool) {
		marks := begin - len(strings.TrimRight(text[:begin], "_"))
		joined := func(from, at int) int { return from + len(strings.TrimRight(text[from:at], "-_")) } // 緊鄰值的「-」「_」算進長度
		at = skip(from)
		front := skFront.FindString(text[at:])
		if front == "" {
			return at, skKey("", joined(from, at), run(at), marks)
		}
		next := at + len(front)
		value := skip(next)
		if skKey(front, joined(next, value), run(value), marks) {
			return value, true
		}
		return at, joined(from, at) < at && skKey("", joined(from, at), run(at), marks) ||
			(value > next || run(value) == value) && skKey("", at, next-1, 0) // 前段後面沒有緊接著值，結尾的「-」可能是包裝
	}
	tokenEnd, lastDigit := 0, -1
	bearer := func(from int) (at int, ok bool) {
		// valid 判斷在 from 到 at 之間開始的值，只比對到 end。
		valid := func(from, at, end int) bool {
			if from < end {
				if m := bearerRun.FindStringIndex(text[from:end]); m != nil && from+m[0] <= at {
					return true
				}
			}
			if at >= tokenEnd {
				tokenEnd, lastDigit = len(text), -1
				if i := strings.IndexAny(text[at:], " \n"); i >= 0 {
					tokenEnd = at + i
				}
				if i := strings.LastIndexAny(text[at:tokenEnd], "0123456789"); i >= 0 {
					lastDigit = at + i
				}
			}
			return at < end && lastDigit >= at
		}
		near := func(at int) int { return min(len(text), at+64) } // 長度只看 16 字元
		at = skip(from)
		gap, end := text[from:at], near(at)
		line := strings.LastIndexByte(gap, '\n')
		listed := line >= 0 && strings.HasPrefix(strings.TrimLeft(gap[line+1:], " "), "- ") && !bearerSet.MatchString(gap[:line])
		if listed { // 後面是獨立的清單項目
			end = from + line
		}
		if name := bearerName.FindString(gap); name != gap { // 沒有分隔，或只隔一個連接的標點時是名稱
			_, size := utf8.DecodeRuneInString(gap[len(name):])
			if valid(from+len(name)+size, at, end) {
				return at, true
			}
		}
		if is := bearerIs.FindString(text[at:]); is != "" && !listed {
			value := skip(at + len(is))
			return value, valid(at+len(is), value, near(value))
		}
		return at, false
	}
	for _, m := range credentialStart.FindAllStringSubmatchIndex(text, -1) {
		begin, from := m[0], m[1]
		if c, _ := utf8.DecodeLastRuneInString(text[:begin]); m[14] < 0 && c < utf8.RuneSelf && (unicode.IsLetter(c) || unicode.IsDigit(c)) {
			continue // 連在英文字母或數字後面的不是開頭
		}
		at := skip(from)
		end, ok := run(at), false
		switch {
		case m[2] >= 0:
			at, ok = sk(begin, from)
		case m[4] >= 0:
			ok = has(longRun, from, end)
		case m[6] >= 0:
			ok = has(longRun, from, end) || has(mixedEnd, from, end) || mixedFront.MatchString(text[at:end])
		case m[8] >= 0:
			ok = longFront.MatchString(text[at:end])
		case m[10] >= 0:
			ok = has(jwtHeader, from, min(len(text), end+1))
		case m[12] >= 0:
			ok = has(googleKey, from, end)
		default:
			at, ok = bearer(from)
		}
		if ok && !found(begin, at+1) {
			return
		}
	}
}

// HasFixedCredential 表示文字含固定格式的憑證，不含只靠標示詞判斷的情況。
func HasFixedCredential(text string) (has bool) {
	eachFixed(normalizeWidth(text), func(int, int) bool { has = true; return false })
	return has
}

const fixedReason = "內容符合私鑰等 PEM 區塊、存取代碼、Bearer 或含密碼網址的固定格式"

// fixedAdvice 依實際相符的開頭說明下一步，found 從相符的位置開始。只顯示開頭，後面的內容可能是憑證。
func fixedAdvice(found string) string {
	const remove = "請移除後再執行"
	at := credentialStart.FindStringIndex(found)
	if at == nil || at[0] > 0 { // PEM 與含帳號密碼的網址
		return remove
	}
	prefix := found[:at[1]]
	example, short := prefix+" 的 authentication 說明", "，或縮短後面的字詞"
	if strings.EqualFold(prefix, "bearer") { // 後面的字詞含數字時，縮短也不能放行
		example, short = prefix+" 驗證方式 RFC6750", ""
	}
	return fmt.Sprintf("%s。若只是說明文字，請改寫，在「%s」與後面的字詞之間加上其他字詞，例如「%s」%s", remove, prefix, example, short)
}

// labelled 是由標示詞認出、一律拒絕的情況，第一個群組是標示詞。固定格式見 eachFixed。
var labelled = []struct {
	*regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`(?i)(` + secretLabel + `)` + secretSuffix + closing + assign + opening + value), "%s後面以冒號、等號或箭頭指定了值"},
	// 以文字連接時，值含數字或加上引號才算明確，例如「密碼是 123」。「是否」不是指定值。
	{regexp.MustCompile(`(?i)(` + secretLabel + `)` + secretSuffix + closing + `(?:is|are|was|是|為|为)\s*(?:["'` + "`" + `「『“‘]\S|(?:[^\s否]\S*)?\d)`), "%s後面以「是、為、is」等連接詞接上含數字或引號的值"},
}

// labelStems 是 secretLabel 的每一種寫法至少含有其中一個的片段，由 TestLabelStemsCoverEveryLabel 逐一核對。
var labelStems = strings.Fields(`pass pwd secret token credential bearer authorization cookie mnemonic session recovery seed time
	api access private encryption signing master license ssh client service auth account storage verification security backup login confirmation activation
	pin otp pw psk cvv cvc 密 口令 鑰 钥 杖 令牌 證 证 詞 词 碼 码`)

// mayHaveLabel 先排除不含任何片段的文字，不改變結果。正規式每筆約需 0.3 毫秒，查找時每筆條目都要檢查。
func mayHaveLabel(text string) bool {
	text = strings.ToLower(strings.ReplaceAll(text, "ſ", "s")) // 正規式不分大小寫時，ſ 與 s 相同
	return slices.ContainsFunc(labelStems, func(stem string) bool { return strings.Contains(text, stem) })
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
// 拿掉連接符號後仍會成為 Bearer 固定格式的寫法先檢查，避免給出行不通的改寫建議。
func explicitSecret(text, next string) *SecretError {
	text = normalizeWidth(text)
	var fixed *SecretError
	eachFixed(text, func(begin, _ int) bool {
		fixed = &SecretError{fixedReason, cmp.Or(next, fixedAdvice(text[begin:]))}
		return false
	})
	if fixed != nil {
		return fixed
	}
	if !mayHaveLabel(text) {
		return nil
	}
	for _, e := range labelled {
		if m := e.FindStringSubmatch(text); m != nil {
			return &SecretError{fmt.Sprintf(e.reason, quoteWord(m[1])), cmp.Or(next, rewordAdvice)}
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
	hide := func(begin, end int) bool {
		for i := sort.SearchInts(starts, begin+1) - 1; i < len(starts) && starts[i] < end; i++ {
			column := max(0, begin-starts[i])
			if old, ok := hits[i]; !ok || column < old {
				hits[i] = column
			}
		}
		return true
	}
	eachFixed(normal, hide)
	for _, e := range labelled {
		for from := 0; from < len(normal); {
			at := e.FindStringIndex(normal[from:])
			if at == nil {
				break
			}
			hide(from+at[0], from+at[1])
			_, size := utf8.DecodeRuneInString(normal[from+at[0]:])
			from += at[0] + size // 相符的範圍內可能還有另一個標示詞，值在更後面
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
	remove := "移除"
	if hasPEM(e.plain()) {
		remove = "移除整段私鑰，不要只刪除標記那一行"
	}
	return what + "含明確的憑證，任何參數都不能放行，未提供：" + err.Reason + "。請告知使用者自行開啟檔案" + remove + "，不要代為開啟或轉述"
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
		case c > ' ' && c < 0x7f, c >= 0x4e00 && c <= 0x9fff: // 英數字與漢字最多，不必逐一查表
			return c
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
