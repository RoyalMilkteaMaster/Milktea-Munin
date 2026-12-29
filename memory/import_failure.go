package memory

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// readFailure 是一處沒有完整讀取的內容。它影響的對話在恢復以前不提供原文，也不解除先前的遮蔽。
type readFailure struct {
	src     ImportSource
	item    sourceItem      // 無法讀取的對話，不知道是哪些對話時 id 為空字串
	reason  string          // 固定文字與行號，不含來源的內容
	objects int             // 匯出檔中沒有對話識別的物件數
	ids     map[string]bool // 那些物件提到的識別
	asked   bool            // 屬於這次選擇的來源與條件
	chats   map[string]bool // 受影響的對話，值表示可以列出
}

// Unfinished 是一處沒有完成的安全核對。每一處都由使用者修復來源、排除對話或撤回來源結束。
type Unfinished struct {
	Source ImportSource
	Name   string   // 對話檔的名稱，不能列出或不是對話檔時為空字串
	Reason string   // 固定文字，不含來源的內容
	Chats  []string // 受影響的對話中可以列出的識別
	Total  int      // 受影響的對話數，包含因授權不列出的
	Whole  bool     // 不知道是哪些對話，只能由撤回來源結束
	Extra  bool     // 不是這次選擇的來源，為核對同一個對話的副本而讀取
}

// fail 記下一處失敗。同一個來源會讀取兩次，相同的只記一次。
func (s *importScan) fail(f *readFailure) {
	key := strings.Join([]string{f.src.ID(), f.item.id, f.item.path, f.reason}, "\n")
	if s.failed[key] == nil {
		f.chats = map[string]bool{}
		s.failed[key] = f
		s.failures = append(s.failures, f)
		return
	}
	s.failed[key].asked = s.failed[key].asked || f.asked
}

var anyUUID = regexp.MustCompile(uuidPattern)

// mentionedChats 是物件中所有文字與 UUID 換算的對話識別。欄位改名時，由此得知是哪一個對話。
func mentionedChats(raw json.RawMessage, chatID func(string) string, found map[string]bool) {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return
	}
	var walk func(any)
	walk = func(value any) {
		switch value := value.(type) {
		case string:
			found[chatID(value)] = true
			for _, id := range anyUUID.FindAllString(value, -1) {
				found[chatID(id)] = true
			}
		case []any:
			for _, v := range value {
				walk(v)
			}
		case map[string]any:
			for key, v := range value {
				walk(key)
				walk(v)
			}
		}
	}
	walk(value)
}

// affecting 是影響一個對話的失敗。here 是這次提供它的副本的來源，masked 表示這次讀到遮蔽。
func (s *importScan) affecting(id string, here map[string]bool, masked bool) (found []*readFailure) {
	known, recorded := s.record[id]
	for _, f := range s.failures {
		at := f.src.ID()
		before := slices.Contains(known.From, at)
		var affects bool
		switch {
		case !strings.HasPrefix(id, importFormats[f.src.Format].ai+chatTag+":"):
		case f.item.id != "":
			affects = f.item.id == id
		case f.objects > 0: // 其他物件都完整，只停止有依據的對話
			affects = f.ids[id] || here[at] && (masked || recorded && !known.Open) || before && !here[at]
		default:
			affects = here[at] || before || recorded && len(known.From) == 0
		}
		if affects {
			found = append(found, f)
		}
	}
	return found
}

// surelyBarred 表示不論沒有讀到的部分是什麼，這一份都不在授權範圍內，因此不需要核對。
func (s *importScan) surelyBarred(src ImportSource, item sourceItem, o itemOrigin, op Operation) bool {
	certain := itemOrigin{projects: o.projects}
	for _, c := range o.contexts {
		if c.Dir == "" { // 不明的部分假設不受限制
			c.Ephemeral = "0"
		}
		c.Project = cmp.Or(c.Project, None)
		certain.contexts = append(certain.contexts, c)
	}
	known := slices.DeleteFunc(o.scopeProjects(), func(id string) bool { return id == "" })
	return !src.coversProjects(known) || certain.allowed(s.access, op) != nil
}

// unfinished 列出這次沒有完成的安全核對。
func (s *importScan) unfinished() (list []Unfinished) {
	for _, f := range s.failures {
		if len(f.chats) == 0 {
			continue
		}
		u := Unfinished{Source: f.src, Reason: f.reason, Total: len(f.chats), Whole: f.item.id == "" && f.objects == 0, Extra: !s.selected(f.src, importFormats[f.src.Format])}
		for _, id := range slices.Sorted(maps.Keys(f.chats)) {
			if f.chats[id] {
				u.Chats = append(u.Chats, id)
			}
		}
		if f.item.id != "" && f.chats[f.item.id] && f.item.order == 0 {
			u.Name = filepath.Base(f.item.conversation + ".jsonl")
		}
		if f.objects > 0 {
			u.Reason = fmt.Sprintf("匯出檔中有 %d 個物件沒有對話識別", f.objects)
		}
		list = append(list, u)
	}
	return list
}
