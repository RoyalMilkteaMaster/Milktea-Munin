package memory

import (
	"cmp"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// 條目的來源可以是一個對話或一份原生記憶。寫入時以 memory-history 對同一個識別的判定決定能不能引用，含受限的期間。
// 讀取與同步只看條目之間的來源，見 origins。

// chatRef 是來源中寫到的一個對話或一份原生記憶。
type chatRef struct {
	id    string // 匯入的項目識別
	exact bool   // 寫的就是項目識別。否則是由平台與對話識別換算的，也可能只是一般的文字
}

var (
	taggedID = regexp.MustCompile(`([a-z]+(?:-[a-z]+)*)\s*:\s*([0-9a-z][0-9a-z_-]*)`)
	itemHash = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// chatRefs 列出來源中的對話與原生記憶，接受與其他來源相同的寫法差異，見 plainSource。
func chatRefs(sources []string) (refs []chatRef) {
	add := func(id string, exact bool) {
		if i := slices.IndexFunc(refs, func(r chatRef) bool { return r.id == id }); i < 0 {
			refs = append(refs, chatRef{id, exact})
		} else {
			refs[i].exact = refs[i].exact || exact
		}
	}
	for _, source := range sources {
		for text := plainSource(source); ; {
			m := taggedID.FindStringSubmatchIndex(text)
			if m == nil {
				break
			}
			tag, id := text[m[2]:m[3]], text[m[4]:m[5]]
			text = text[m[3]:] // 識別本身可能又是「類型:識別」
			hash := itemHash.MatchString(id)
			for format, f := range importFormats {
				switch {
				case !f.chats:
					if tag == format && hash {
						add(tag+":"+id, true)
					}
				case tag == format || tag == f.ai || tag == f.ai+chatTag:
					add(f.ai+chatTag+":"+shortHash(id), false)
					if hash {
						add(f.ai+chatTag+":"+id, tag != f.ai)
					}
				}
			}
		}
	}
	return refs
}

// holdSources 是 hold，另在取得設定的鎖以前核對 sources 中的對話。來源與其他存取限制在核對之後改變時停止。
// shortcut: 讀取對話時持有記憶庫的鎖，其他寫入會等待。只有設了限制而且來源指向對話時才讀取，對話多到接近鎖的 10 秒期限時，改為先釋放再重試。
func (w *writer) holdSources(sources []string) (release func(), err error) {
	refs := chatRefs(sources)
	if len(refs) == 0 || !w.access.limitsChats() {
		w.chats = map[string]error{}
		return w.hold()
	}
	s, err := newImportScan(ImportRequest{RuntimeRoot: w.access.runtimeRoot, Context: w.access.context, Here: w.access.context.Environment})
	if err != nil {
		return nil, err
	}
	defer s.finish(&err)
	w.checkSources(s, refs)
	if release, err = s.hold(); err != nil {
		return nil, err
	}
	if err = cmp.Or(w.confirmSources(s), w.renew()); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// limitsChats 表示設有任何可能讓對話受限的限制，沒有時不必讀取對話。隨拋對話的紀錄另由 checkChats 核對。
func (a *Access) limitsChats() bool {
	return len(a.settings.Limits)+len(a.settings.Periods)+len(a.settings.EphemeralDirs) > 0
}

// checkSources 以 s 讀取並核對 refs，結果留給 checkChats。須在 s.hold 以前呼叫。
func (w *writer) checkSources(s *importScan, refs []chatRef) {
	if w.chats == nil {
		w.chats = map[string]error{}
	}
	for _, ref := range refs {
		if _, done := w.chats[ref.id]; !done {
			w.chats[ref.id] = w.checkSource(s, ref)
		}
	}
}

// checkSource 判定不出來時（來源檔案已清除、沒有授權、沒有完整讀取，或原生記憶分不出是不是受限期間寫的）再看匯入紀錄。
// 紀錄也沒有顯示受限時，已由看得到的條目引用的仍可以引用，否則更正由已清除的對話保存的條目都會失敗；其他的沿用 memory-history 的結果。
func (w *writer) checkSource(s *importScan, ref chatRef) error {
	err := s.find([]string{ref.id}, Write, func([]chatCopy, *chatCopy) error { return nil })
	var restricted *Restricted
	if err == nil || errors.As(err, &restricted) && (isChat(ref.id) || err != error(errPast) && err != error(errUnsourced)) {
		return err
	}
	if _, recorded := s.record[ref.id]; recorded && isChat(ref.id) {
		if _, denied := s.checkRecorded(ref.id); denied != nil {
			return denied
		}
	}
	if !ref.exact || slices.ContainsFunc(w.entries, func(e StoredEntry) bool {
		return slices.ContainsFunc(chatRefs(e.Sources), func(r chatRef) bool { return r.id == ref.id }) && w.access.sees(e)
	}) {
		return nil
	}
	return err
}

// confirmSources 在 s.hold 之後確認核對用到的依據都沒有改變。
func (w *writer) confirmSources(s *importScan) error {
	for id, err := range w.chats {
		if err == nil && s.relied[id] != nil {
			if err := s.confirm(id); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkChats 核對一筆內容引用的對話，須已由 checkSources 讀取。取得鎖之後才出現的不能確認，因此停止。
func (w *writer) checkChats(e Entry) error {
	if w.chats == nil {
		return nil
	}
	refs := chatRefs(e.Sources)
	if len(refs) == 0 {
		return nil
	}
	ephemeral, err := ephemeralChats(w.access.runtimeRoot)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		_, hash, _ := strings.Cut(ref.id, ":")
		for chat := range ephemeral { // 項目識別是紀錄檔名的開頭，見 chatHash
			if isChat(ref.id) && strings.HasPrefix(chat, hash) && w.access.chatLevel(chat) < ReadWrite {
				return errSource
			}
		}
		if err, checked := w.chats[ref.id]; err != nil {
			return err
		} else if !checked && w.access.limitsChats() {
			return errUnchecked
		}
	}
	return nil
}
