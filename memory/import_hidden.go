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
	"strings"
)

// HiddenPart 是疑似含憑證而沒有提供的一處，只含位置與原因，不含內容。
type HiddenPart struct {
	Source, Place, At, Reason string
	Find                      string // 印出檔案完整路徑的命令，Place 已足夠時為空字串

	code, file string // 供 FindHidden 比對
	item       string // 所屬的項目，輸出前確認已核對
}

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
	hiddenCopy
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
	case hiddenCopy:
		return "同一個對話的另一份副本內容或遮蔽不同，無法確認何者較新"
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

// hiddenMessages 是授權範圍內沒有完整提供的訊息。
func (i *sourceItem) hiddenMessages() []message {
	return slices.DeleteFunc(slices.Clone(i.messages), func(m message) bool { return m.own || m.more || m.hidden == (hideReason{}) })
}

// locateMessages 列出對話中符合這次條件、沒有提供的訊息。
func (s *importScan) locateMessages(src ImportSource, item sourceItem) {
	unit := "行"
	if item.order > 0 {
		unit = "則"
	}
	add := s.hiddenIn(src, item)
	for _, m := range item.hiddenMessages() {
		if !s.covers(m.time) {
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
}

// hiddenIn 回傳記下一處位置的函式，同一個項目的原處只需判斷一次。
func (s *importScan) hiddenIn(src ImportSource, item sourceItem) func(at, reason string) {
	place, code := s.hiddenPlace(src, item)
	source := fmt.Sprintf("%s（識別 %s）", src.Name(), src.ID())
	return func(at, reason string) {
		s.report.HiddenParts = append(s.report.HiddenParts, HiddenPart{source, place, at, reason, s.findCommand(code), code, item.path, item.id})
	}
}

// chatUUID 是平台產生的隨機識別，其他形式的識別可能是任何文字。
var chatUUID = regexp.MustCompile(`^` + uuidPattern + `$`)

// hiddenPlace 是使用者能找到原處的說明。只由使用者授權時指定的位置、平台固定的名稱、UUID 與順序組成，
// 不引用來源中的其他名稱，因此不需判斷它是否與被遮蔽的內容有關。說明不足以找到檔案時，code 是 --where 使用的短碼。
func (s *importScan) hiddenPlace(src ImportSource, item sourceItem) (place, code string) {
	place = src.Path
	vague := false
	if name := filepath.Base(place); CheckSecret(name, false) != nil || CheckSecret(printableText(name), false) != nil {
		place, vague = filepath.Join(filepath.Dir(place), "（名稱未顯示）"), true
	}
	if importFormats[src.Format].chats && item.order == 0 { // 對話檔的名稱含有對話的 UUID
		return place + "，對話檔 " + item.conversation + ".jsonl", ""
	}
	folder := realPath(src.Path)
	rel, err := filepath.Rel(folder, realPath(item.path))
	if err == nil && rel != "." {
		for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
			name := part
			if !slices.Contains([]string{"memory", "MEMORY.md", "conversations.json"}, part) {
				siblings, _ := os.ReadDir(folder)
				name = fmt.Sprintf("（依名稱排序第 %d 個）", slices.IndexFunc(siblings, func(e fs.DirEntry) bool { return e.Name() == part })+1)
				vague = true
			}
			place, folder = filepath.Join(place, name), filepath.Join(folder, part)
		}
	}
	switch {
	case !importFormats[src.Format].chats:
	case chatUUID.MatchString(item.conversation):
		place += "，對話 " + item.conversation
	default:
		place += fmt.Sprintf("，第 %d 個對話", item.order)
	}
	if vague {
		code = s.digest(src.ID() + "\n" + filepath.ToSlash(rel))
	}
	return place, code
}

// findCommand 是印出檔案路徑的命令。只列出位置時不產生金鑰，因此還沒有匯入過時沒有命令。
func (s *importScan) findCommand(code string) string {
	if code == "" || s.keyFresh && s.Locate {
		return ""
	}
	return "munin memory-import --where " + code
}

// FindHidden 重新核對授權與範圍後，回傳 --hidden 目前仍會列出、短碼相符的檔案。短碼由來源與相對路徑產生，不能證明內容沒有改變。
func FindHidden(r ImportRequest, code string) (path string, err error) {
	defer conceal(r.RuntimeRoot, &err)
	r.Locate = true
	report, err := Import(r)
	if err != nil {
		return "", err
	}
	var paths []string
	for _, part := range report.HiddenParts {
		if part.code == code && code != "" && !slices.Contains(paths, part.file) {
			paths = append(paths, part.file)
		}
	}
	if len(paths) != 1 {
		return "", InvalidInput("沒有這個位置。來源、名稱、內容或授權可能已改變，請重新執行 munin memory-import --hidden")
	}
	return paths[0], nil
}

// importKeyFile 是這台電腦的隨機金鑰，位於 Runtime Root，不同步。
const importKeyFile = "import-key"

// loadImportKey 讀取金鑰。沒有時產生一組，寫入前由 saveKey 保存。
func loadImportKey(runtimeRoot string) (key []byte, fresh bool, err error) {
	data, err := readRegular(filepath.Join(runtimeRoot, importKeyFile))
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
	return writeState(path, []byte(hex.EncodeToString(s.key)+"\n"))
}
