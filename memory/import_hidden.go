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
	"slices"
	"strings"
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
)

// text 的標示詞後面不能接冒號或「是」，否則共同的輸出出口會把它當成指定了值。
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
	}
	return "授權範圍以外的訊息提到標示詞"
}

// hiddenLines 是檔案中因相同原因遮蔽的連續幾行，包含兩端。
type hiddenLines struct {
	from, to int
	reason   hideReason
}

// hiddenRuns 合併相同原因的相鄰行，中間可以有空行。reasons 與 text 的行數相同。
func hiddenRuns(text string, reasons []hideReason) (runs []hiddenLines) {
	open := false
	for i, line := range strings.Split(text, "\n") {
		switch reason := reasons[i]; {
		case strings.TrimSpace(line) == "":
		case reason == hideReason{}:
			open = false
		case open && runs[len(runs)-1].reason == reason:
			runs[len(runs)-1].to = i + 1
		default:
			runs, open = append(runs, hiddenLines{i + 1, i + 1, reason}), true
		}
	}
	return runs
}

// locate 記下一個項目沒有提供的位置，回傳授權範圍內的總數。位置另依這次的條件篩選。
func (s *importScan) locate(src ImportSource, item sourceItem) (total int) {
	source := fmt.Sprintf("%s（識別 %s）", src.Name(), src.ID())
	place, unit := s.placeOf(src, item), "行"
	add := func(at string, reason hideReason) {
		s.report.HiddenParts = append(s.report.HiddenParts, HiddenPart{source, place, at, reason.text(unit)})
	}
	if !importFormats[src.Format].chats {
		if key := src.ID() + "\n" + item.path; !s.located[key] { // 同一個檔案的每一項都帶有整份的位置
			s.located[key] = true
			for _, h := range item.hidden {
				at := fmt.Sprintf("第 %d 行", h.from)
				if h.to > h.from {
					at = fmt.Sprintf("第 %d 至 %d 行", h.from, h.to)
				}
				add(at, h.reason)
			}
		}
		return len(item.hidden)
	}
	if item.stamp == "" {
		unit = "則"
	}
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
		if reason.kind == hiddenAfter && !slices.ContainsFunc(item.messages, func(other message) bool { return other.at == reason.at }) {
			reason = hideReason{kind: hiddenOutside} // 不透露未授權訊息的內容
		}
		add(fmt.Sprintf("第 %d %s（%s，%s）", m.at, unit, cmp.Or(day(m.time), "日期不明"), who), reason)
	}
	return total
}

// placeOf 是使用者能找到原處的說明。檔名與標題提到標示詞時也可能含有值，因此不顯示。
func (s *importScan) placeOf(src ImportSource, item sourceItem) string {
	dir, name := src.Path, ""
	if rel, err := filepath.Rel(realPath(src.Path), realPath(item.path)); err == nil && rel != "." {
		name = rel
	} else {
		dir, name = filepath.Dir(src.Path), filepath.Base(src.Path)
	}
	parts := strings.Split(filepath.ToSlash(name), "/")
	for i, part := range parts {
		if CheckSecret(part, false) != nil || CheckSecret(plainText(part), false) != nil {
			parts[i] = "（名稱未顯示）"
		}
	}
	place := filepath.Join(append([]string{dir}, parts...)...)
	if importFormats[src.Format].chats && item.stamp == "" { // 匯出檔含有多個對話
		if CheckSecret(item.conversation, false) == nil {
			place += "，對話 " + item.conversation
		}
		if title := safeTitle(item.title); title != "" {
			place += "「" + title + "」"
		}
	}
	return strings.ReplaceAll(plainText(place), "\n", " ")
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
