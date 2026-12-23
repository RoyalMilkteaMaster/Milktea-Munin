package memory

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// HiddenPart 是疑似含憑證而沒有提供的一處，只含位置與原因，不含內容。
type HiddenPart struct{ Source, Place, At, Reason string }

// hideReason 是一行或一則訊息被遮蔽的原因，零值表示沒有遮蔽。
type hideReason struct {
	kind hideKind
	at   int    // 先前提到標示詞的位置
	word string // 標示詞本身，不含其他原文
}

type hideKind int

const (
	hiddenMention hideKind = iota + 1
	hiddenFormat
	hiddenAfter
	hiddenMarker
	hiddenName
	hiddenTitle
	hiddenOutside
	hiddenExcluded
	hiddenUnread
	blankLine // 空行，不影響前後是否相連
)

// text 只由固定文字、數字與標示詞組成。標示詞後面不能接冒號或「是」，否則共同的輸出出口會把它當成指定了值。
func (h hideReason) text(unit string) string {
	switch h.kind {
	case hiddenMention:
		return "提到" + h.word
	case hiddenFormat:
		return "符合憑證的固定格式"
	case hiddenAfter:
		return fmt.Sprintf("在第 %d %s提到%s之後", h.at, unit, h.word)
	case hiddenMarker:
		return "在私鑰等 PEM 的起始標記之後"
	case hiddenName:
		return "檔名或說明提到" + h.word
	case hiddenTitle:
		return "對話的標題提到標示詞"
	case hiddenOutside:
		return "授權範圍以外的訊息提到標示詞"
	case hiddenExcluded:
		return "已排除的內容提到標示詞"
	}
	return "受到沒有讀取或授權範圍以外的部分影響"
}

// hiddenFile 彙整一個檔案各項目的遮蔽位置。已排除的項目不論由哪一項帶出，都不列出它的位置與原因。
type hiddenFile struct {
	src            ImportSource
	item           sourceItem
	kept, excluded map[int]bool
}

func (s *importScan) file(src ImportSource, item sourceItem) *hiddenFile {
	key := realPath(item.path)
	if s.files[key] == nil {
		s.files[key] = &hiddenFile{src, item, map[int]bool{}, map[int]bool{}}
		s.paths = append(s.paths, key)
	}
	return s.files[key]
}

func (f *hiddenFile) add(lines []int, kept bool) {
	for _, line := range lines {
		if kept {
			f.kept[line] = true
		} else {
			f.excluded[line] = true
		}
	}
}

// omitted 表示這一行只屬於已排除的項目。標題可能同時屬於其他項目。
func (f *hiddenFile) omitted(line int) bool { return f.excluded[line] && !f.kept[line] }

// locateLines 列出檔案中沒有提供的行，合併原因相同的相鄰行。
func (s *importScan) locateLines() {
	for _, path := range s.paths {
		f := s.files[path]
		if len(f.kept) == 0 {
			continue
		}
		add := s.hiddenIn(f.src, f.item)
		from, to, last := 0, 0, hideReason{}
		flush := func() {
			at := fmt.Sprintf("第 %d 行", from)
			if to > from {
				at = fmt.Sprintf("第 %d 至 %d 行", from, to)
			}
			if from > 0 {
				add(at, last.text("行"))
			}
			from, last = 0, hideReason{}
		}
		for n, reason := range f.item.hidden {
			line := n + 1
			if reason.kind == blankLine {
				continue
			}
			if reason.at > 0 && f.omitted(reason.at) {
				reason = hideReason{kind: hiddenExcluded}
			}
			if f.omitted(line) {
				reason = hideReason{}
			}
			if reason != last {
				flush()
			}
			if reason != (hideReason{}) {
				if from == 0 {
					from = line
				}
				to, last = line, reason
			}
		}
		flush()
	}
}

// locateMessages 列出對話中沒有提供的訊息，回傳授權範圍內的總數。位置另依這次的條件篩選。
func (s *importScan) locateMessages(src ImportSource, item sourceItem) (total int) {
	unit := "行"
	if item.stamp == "" {
		unit = "則"
	}
	add := s.hiddenIn(src, item)
	for _, m := range item.messages {
		if m.own || m.more || m.hidden == (hideReason{}) {
			continue
		}
		if total++; !s.covers(m.time) {
			continue
		}
		reason, who := m.hidden, "AI"
		if m.user {
			who = "使用者"
		}
		known := slices.ContainsFunc(item.messages, func(other message) bool { return other.at == reason.at })
		switch { // 不說明未授權的部分有什麼
		case reason.kind == hiddenAfter && !known:
			reason.kind = hiddenOutside
		case reason.kind == hiddenMarker && !known, reason.kind == hiddenTitle && item.partial:
			reason.kind = hiddenUnread
		}
		add(fmt.Sprintf("第 %d %s（%s，%s）", m.at, unit, cmp.Or(day(m.time), "日期不明"), who), reason.text(unit))
	}
	return total
}

// hiddenIn 回傳記下一處位置的函式，同一個項目的原處只需判斷一次。
func (s *importScan) hiddenIn(src ImportSource, item sourceItem) func(at, reason string) {
	place, order := hiddenPlace(src, item)
	source := fmt.Sprintf("%s（識別 %s）", src.Name(), src.ID())
	if len(order) > 0 {
		source += "，未顯示的名稱是同一層依名稱排序的第 " + strings.Join(order, "、") + " 個"
	}
	return func(at, reason string) {
		s.report.HiddenParts = append(s.report.HiddenParts, HiddenPart{source, place, at, reason})
	}
}

// generated 是平台自己產生的名稱，只有日期與隨機識別。
var generated = regexp.MustCompile(`^(?:20\d\d|\d\d|(?:rollout-[\dT-]+-)?` + uuidPattern + `(?:\.jsonl)?)$`)

// hiddenPlace 是使用者能找到原處的說明，order 是未顯示的名稱在同一層的順序。
// 使用者授權時指定的位置以外，名稱都來自來源，提到標示詞或引用被遮蔽的內容時不顯示。
func hiddenPlace(src ImportSource, item sourceItem) (place string, order []string) {
	chat := importFormats[src.Format].chats
	parts := []string{filepath.Base(src.Path)}
	dir, inside := filepath.Dir(src.Path), false
	if rel, err := filepath.Rel(realPath(src.Path), realPath(item.path)); err == nil && rel != "." {
		dir, inside, parts = src.Path, true, strings.Split(rel, string(filepath.Separator))
	}
	shown, folder := []string{dir}, realPath(dir)
	for _, part := range parts {
		name := part
		if !(chat && generated.MatchString(part)) && (unsafeName(part) || item.quotes(strings.TrimSuffix(part, filepath.Ext(part)))) {
			name = "（名稱未顯示）"
			if inside { // 位置以外的目錄沒有授權，不列出
				siblings, _ := os.ReadDir(folder)
				at := slices.IndexFunc(siblings, func(e fs.DirEntry) bool { return e.Name() == part })
				order = append(order, strconv.Itoa(at+1))
			}
		}
		shown, folder = append(shown, name), filepath.Join(folder, part)
	}
	place = filepath.Join(shown...)
	if chat && item.stamp == "" { // 匯出檔含有多個對話。標題取自內容，不顯示
		id := item.conversation
		if !generated.MatchString(id) && (unsafeName(id) || item.quotes(id)) {
			id = item.id
		}
		place += "，對話 " + id
	}
	return strings.ReplaceAll(plainText(place), "\n", " "), order
}

func unsafeName(name string) bool {
	return CheckSecret(name, false) != nil || CheckSecret(plainText(name), false) != nil
}

// quotes 表示名稱與被遮蔽的原文有共同的詞。短詞須完全相同，較長的只要其中一個包含另一個。
func (i *sourceItem) quotes(name string) bool {
	split := func(text string) []string {
		return strings.FieldsFunc(foldText(normalizeWidth(plainText(text))), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) })
	}
	names := split(name)
	return slices.ContainsFunc(i.secret, func(text string) bool {
		return slices.ContainsFunc(split(text), func(word string) bool {
			return slices.ContainsFunc(names, func(n string) bool {
				return n == word || min(utf8.RuneCountInString(n), utf8.RuneCountInString(word)) >= 4 && (strings.Contains(n, word) || strings.Contains(word, n))
			})
		})
	})
}

// importKeyFile 是這台電腦的隨機金鑰，位於 Runtime Root，不同步。
const importKeyFile = "import-key"

// loadImportKey 讀取金鑰。沒有時產生一組，寫入前由 saveKey 保存。
func loadImportKey(runtimeRoot string) (key []byte, fresh bool, err error) {
	data, err := os.ReadFile(filepath.Join(runtimeRoot, importKeyFile))
	if errors.Is(err, fs.ErrNotExist) {
		key = make([]byte, sha256.Size)
		_, err = rand.Read(key)
		return key, true, err
	}
	if err == nil {
		if key, err = hex.DecodeString(strings.TrimSpace(string(data))); err == nil && len(key) != sha256.Size {
			err = errors.New("長度不符")
		}
	}
	if err != nil {
		return nil, false, fmt.Errorf("匯入金鑰 %s 無法讀取，未匯入。移除它會重新產生，部分內容被遮蔽的項目會再次列出：%w", importKeyFile, err)
	}
	return key, false, nil
}

// digest 用來分辨遮蔽後相同的項目。原文可能含有容易猜中的值，因此須以金鑰計算，不能只用雜湊。
func (s *importScan) digest(text string) string {
	s.keyUsed = true
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil)[:8])
}

// saveKey 保存新產生且用過的金鑰，須持有記憶庫鎖。
func (s *importScan) saveKey() error {
	if !s.keyFresh || !s.keyUsed {
		return nil
	}
	path := filepath.Join(s.RuntimeRoot, importKeyFile)
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return cmp.Or(err, error(&Restricted{"另一個程序同時執行了匯入，請重新執行"}))
	}
	return WriteFileAtomic(path, []byte(hex.EncodeToString(s.key)+"\n"))
}
