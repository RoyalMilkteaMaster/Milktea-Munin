package memory

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// 條目的來源可以是一個對話或一份原生記憶。匯入紀錄記下的歸屬由讀取、保存與同步共用，見 owners，不開啟來源。
// 保存時另外以 memory-history 對同一個識別的判定決定能不能引用，含受限的期間，因此沒有匯入過的對話也核對。

// chatRef 是來源中寫到的一個對話或一份原生記憶。
type chatRef struct {
	id    string // 匯入的項目識別
	exact bool   // 看得出是一個對話：寫的是項目識別，或平台的對話識別（UUID）。否則 Munin 知道這個項目時才算，不知道時只是一般的文字
	bare  bool   // 只有平台的對話識別，沒有標明平台，例如對話檔的路徑。每個平台各有一筆，實際上最多只有一筆是它
}

var (
	taggedID = regexp.MustCompile(`([a-z]+(?:-[a-z]+)*)\s*:\s*([0-9a-z][0-9a-z_-]*)`)
	itemHash = regexp.MustCompile(`^[0-9a-f]{16}$`)
	typeTag  = regexp.MustCompile(`([a-z]+(?:-[a-z]+)*)\s*:`)
)

// chatRefs 列出來源中的對話與原生記憶，接受與其他來源相同的寫法差異，見 plainSource。
func chatRefs(sources []string) (refs []chatRef) {
	add := func(id string, exact, bare bool) {
		if i := slices.IndexFunc(refs, func(r chatRef) bool { return r.id == id }); i < 0 {
			refs = append(refs, chatRef{id, exact, bare})
		} else { // 任何一處標明了平台就算標明
			old := refs[i]
			tagged := old.exact && !old.bare || exact && !bare
			refs[i] = chatRef{id, old.exact || exact, !tagged && (old.bare || bare)}
		}
	}
	for _, source := range sources {
		text := plainSource(source)
		tagged, any := map[string]bool{}, false // 來源標明的平台
		for _, m := range typeTag.FindAllStringSubmatch(text, -1) {
			for format, f := range importFormats {
				if f.chats && (m[1] == format || m[1] == f.ai || m[1] == f.ai+chatTag) {
					tagged[f.ai], any = true, true
				}
			}
		}
		for _, id := range anyUUID.FindAllString(text, -1) { // 平台的對話識別，不論寫在哪裡，例如對話檔的路徑
			for _, f := range importFormats {
				if f.chats {
					add(f.ai+chatTag+":"+shortHash(id), tagged[f.ai] || !any, !any)
				}
			}
		}
		for {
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
						add(tag+":"+id, true, false)
					}
				case tag == format || tag == f.ai || tag == f.ai+chatTag:
					add(f.ai+chatTag+":"+shortHash(id), false, false)
					if hash {
						add(f.ai+chatTag+":"+id, true, false)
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
	s, err := w.readSources(sources)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return w.hold()
	}
	defer s.finish(&err)
	if release, err = s.hold(); err != nil {
		return nil, err
	}
	if err = w.renew(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// readSources 讀取並核對 sources 中的對話，結果留給 checkChats，須在取得設定的鎖以前呼叫。沒有需要讀取的時為 nil，
// 否則寫入以前以 s.hold 取得設定的鎖，它會確認核對用到的依據都沒有改變。呼叫端須以 defer 執行 s.finish。
func (w *writer) readSources(sources []string) (s *importScan, err error) {
	w.chats = map[string]error{}
	refs := chatRefs(sources)
	if len(refs) == 0 || !w.access.limitsChats() {
		return nil, nil
	}
	if s, err = openImportScan(ImportRequest{RuntimeRoot: w.access.runtimeRoot, Context: w.access.context, Here: w.access.context.Environment}); err != nil {
		return nil, err
	}
	w.checkSources(s, refs)
	return s, nil
}

// limitsChats 表示設有任何可能讓對話受限的限制，沒有時不必讀取對話。隨拋對話的紀錄另由 owners 核對。
func (a *Access) limitsChats() bool {
	return len(a.settings.Limits)+len(a.settings.Periods)+len(a.settings.EphemeralDirs) > 0
}

// checkSources 以 s 讀取並核對 refs，結果留給 checkChats。須在 s.hold 以前呼叫。
func (w *writer) checkSources(s *importScan, refs []chatRef) {
	for _, ref := range refs {
		if _, done := w.chats[ref.id]; !done {
			w.chats[ref.id] = checkSource(s, ref)
		}
	}
	// 沒有標明平台的對話，其中一個平台有它時（匯入紀錄中的也由 s.find 登記為依據），其他平台的就不是它。有它的那一個可以另外標明了平台。
	for _, ref := range refs {
		_, hash, _ := strings.Cut(ref.id, ":")
		if ref.bare && s.relied[ref.id] == nil && slices.ContainsFunc(refs, func(r chatRef) bool {
			return isChat(r.id) && strings.HasSuffix(r.id, ":"+hash) && s.relied[r.id] != nil
		}) {
			w.chats[ref.id] = nil
		}
	}
}

// unsettledSource 表示判定不出這個來源能不能引用：來源已撤回授權、檔案已清除、沒有完整讀取，或原生記憶分不出是不是受限期間寫的。
type unsettledSource struct{ error }

func (e unsettledSource) Unwrap() error { return e.error }

// checkSource 是 memory-history 對同一個項目的判定，保存時含受限的期間，與來源怎麼寫無關。Munin 不知道的項目只是一般的文字。
func checkSource(s *importScan, ref chatRef) error {
	err := s.find([]string{ref.id}, Write, func([]chatCopy, *chatCopy) error { return nil })
	var restricted *Restricted
	switch {
	case err == nil, errors.As(err, &restricted) && (isChat(ref.id) || err != error(errPast) && err != error(errUnsourced)):
		return err
	case !ref.exact && s.relied[ref.id] == nil: // 匯入紀錄與來源中都沒有它
		return nil
	}
	if ref.bare {
		err = fmt.Errorf("%w。來源中的 UUID 一律當成對話的識別；它如果不是對話，請改用不含 UUID 的說明文字", err)
	}
	return unsettledSource{err}
}

// checkChats 核對一筆內容引用的對話，須已由 readSources 讀取。判定不出來的只能由原本就引用它的那一筆沿用，
// 否則更正由已清除的對話保存的條目都會失敗。沒有讀取對話的操作不能加上新的對話。
func (w *writer) checkChats(next Entry) error {
	if !w.access.limitsChats() {
		return nil
	}
	var kept []chatRef
	refs := chatRefs(next.Sources)
	if len(refs) > 0 {
		for _, e := range slices.Concat(w.entries, w.kept) {
			if e.ID == next.ID || next.Replaces != "" && e.ID == next.Replaces {
				kept = append(kept, chatRefs(e.Sources)...)
			}
		}
	}
	for _, ref := range refs {
		own := slices.ContainsFunc(kept, func(r chatRef) bool { return r.id == ref.id })
		err, checked := w.chats[ref.id]
		if unsettled := (unsettledSource{}); own && (!checked || errors.As(err, &unsettled)) {
			continue
		}
		if !checked && ref.exact {
			err = errUnchecked
		}
		if err != nil {
			return err
		}
	}
	return nil
}
