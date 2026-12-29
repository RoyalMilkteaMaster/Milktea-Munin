package memory

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"
)

// 無法辨識的欄位，見 Entry.unclear。
const (
	unclearKind   = "種類"
	unclearLevel  = "等級"
	unclearStatus = "狀態"
)

// judge 判定一筆內容是什麼：種類、等級、狀態、適用範圍，以及是否為過去的內容。
// 讀取、寫入、待確認與專案概覽都以此為準，不各自推定，結果見 docs/memory-reading.md 的「判定」。
// 同一個實際檔案有多個名稱時，每個名稱各判定一次再取最嚴的，因此結果與由哪個名稱讀到無關，只有範圍依這個名稱的位置。
// 任一名稱判為概覽就是概覽，另外保留紅燈與無法辨識的結果。
func judge(file markdown, e Entry) Entry {
	names := file.names()
	strictest := judgeAt(names[0], e)
	overview := strictest.Kind == "overview"
	for _, f := range names[1:] {
		one := judgeAt(f, e)
		overview = overview || one.Kind == "overview"
		if one.strictness() > strictest.strictness() {
			strictest = one
		}
	}
	if overview {
		strictest.Kind = "overview"
	}
	strictest.Scope = judgeAt(file, e).Scope
	return strictest
}

// judgeAt 只依一個名稱判定。種類與等級無法辨識時依位置補上。
// 手寫內容不會改寫，因此以每個名稱各讀一次，由呼叫端以 placeOf 填入狀態、等級與範圍，沒有識別。
func judgeAt(file markdown, e Entry) Entry {
	place := placeOf(file)
	e.Kind, e.Level, e.Status = foldTag(e.Kind), foldTag(e.Level), foldTag(e.Status)
	e.past, e.unclear = place.past, ""
	if e.Kind == "" || !slices.Contains(lookupOrder, e.Kind) {
		if e.Kind = place.Kind; e.Kind == "" && e.ID != "" {
			e.unclear = unclearKind
		}
	}
	if levelNamesZH[e.Level] == "" && (e.Level != "" || e.Kind == "lesson") {
		e.Level, e.unclear = place.Level, unclearLevel
	}
	if place.Status == "archived" {
		e.Status = place.Status
	} else if statusNamesZH[e.Status] == "" {
		e.unclear = unclearStatus
	}
	// 概覽檔案內的條目只適用該專案。
	if target := locate(file.real); target.Kind == "overview" && !narrower(e.Scope, target.Scope) {
		e.Scope = append(slices.DeleteFunc(slices.Clone(e.Scope), func(tag string) bool { return foldTag(tag) == "global" }), target.Scope...)
	}
	return e
}

// placeOf 由一個名稱的位置決定手寫內容的種類、等級、狀態與範圍。經連結讀到時，仍保留實際位置的封存、歷史與專案限制。
func placeOf(file markdown) Entry {
	place, target := locate(file.name), locate(file.real)
	place.past = place.Kind == "history" || target.Kind == "history"
	place.Kind, place.Level = cmp.Or(place.Kind, target.Kind), cmp.Or(place.Level, target.Level)
	if target.Status == "archived" {
		place.Status = target.Status
	}
	if target.Kind == "overview" && !narrower(place.Scope, target.Scope) {
		place.Scope = append(place.Scope, target.Scope...)
	}
	return place
}

// judgedPiece 是讀取列舉的一段內容。hidden 或 broken 時沒有判定結果。
type judgedPiece struct {
	section
	judged Entry // 判定後的內容，見 judge
	own    Entry // 只依這個名稱判定，供說明缺口
}

// pieces 列出檔案中讀取會提供或列為缺口的每一段，包含沒有條目註解的手寫內容，略過沒有內容的段落。
// 讀取與匯入判斷「有沒有缺口」時都用它，只看 Document.Entries 會漏掉手寫內容。
func pieces(file markdown, data []byte) (list []judgedPiece) {
	return sectionPieces(file, ParseDocument(data).sections)
}

func sectionPieces(file markdown, sections []section) (list []judgedPiece) {
	place := placeOf(file)
	for _, s := range sections {
		p := judgedPiece{section: s}
		switch {
		case s.hidden || s.broken != intact:
		case s.entry != nil:
			p.judged, p.own = judge(file, *s.entry), judgeAt(file, *s.entry)
		default:
			e := Entry{raw: s.raw, Status: place.Status, Level: place.Level, Scope: place.Scope}
			depth := 0
			depth, e.Title, e.Body = handwritten(s.raw)
			// 只有檔案標題時沒有內容，但整個教訓檔只有一行標題時，標題就是教訓。
			if e.Body == "" && (e.Title == "" || depth == 1 && (place.Kind != "lesson" || len(sections) > 1)) {
				continue
			}
			p.own = judgeAt(file, e) // 由呼叫端對每個名稱各列舉一次
			p.judged = p.own
		}
		list = append(list, p)
	}
	return list
}

// maskedOwners 是標記所在與之後各筆的識別、範圍與來源，以及由位置決定的種類與狀態。內容沒有讀取，只供核對授權。
func maskedOwners(file markdown, hidden section) []Entry {
	var owners []Entry
	for _, owner := range hidden.owners {
		e := judgeAt(file, Entry{Scope: owner.Scope, Status: "active"})
		e.ID, e.Sources = owner.ID, owner.Sources
		owners = append(owners, e)
	}
	return owners
}

// ownScope 是 broken 的段落已知的範圍，沒有可讀的條目註解時由位置決定。
func (s section) ownScope(file markdown) []string {
	if s.scope == nil {
		return placeOf(file).Scope
	}
	return judgeAt(file, Entry{Scope: s.scope}).Scope
}

// owner 是 broken 的段落已知的範圍與來源，供核對能不能說出它的位置。
func (s section) owner(file markdown) Entry {
	e := Entry{Scope: s.ownScope(file)}
	if own := s.known(); own != nil {
		e.Sources = own.Sources
	}
	return e
}

// overview 表示檔案的任何一個名稱或實際位置在概覽目錄。
func (f markdown) overview() bool {
	return slices.ContainsFunc(f.names(), func(a markdown) bool {
		return locate(a.name).Kind == "overview" || locate(a.real).Kind == "overview"
	})
}

// deep 是退出日常查找、需要主動追溯的內容，寫入時也不當成現值。
func (e Entry) deep() bool { return e.Status != "active" || e.Kind == "history" || e.past }

// strictness 供同一檔案有多個名稱時選擇寫入依據：先取仍有效的判定，其中以紅燈與無法辨識的優先，
// 這樣只要讀取以任一名稱視為紅燈，寫入就須本人確認。
func (e Entry) strictness() int {
	switch {
	case e.past || e.Status == "archived":
		return 0
	case e.Level == "red":
		return 3
	case e.unclear != "":
		return 2
	}
	return 1
}

// unresolved 說明依位置也無法判定、因此不能寫入的原因，可以寫入時為空字串。
func (e Entry) unresolved() string {
	switch {
	case e.past || e.Status == "archived": // 不是現在的規則，種類與等級不影響
		return ""
	case e.unclear == unclearStatus:
		return "這筆的狀態無法辨識，讀取時不當成有效內容。請使用者自行開啟檔案，將狀態改為 active、pending 或 archived"
	case e.unclear == unclearKind:
		return "這筆的種類無法辨識，也無法由位置判斷。請使用者自行開啟檔案修正"
	case e.unclear == unclearLevel && e.Level == "":
		return "這筆的等級無法辨識，可能是重大禁止（紅燈）。教訓請由使用者決定等級，以 --level 指定並加上 --confirm，其他種類請使用者自行開啟檔案修正"
	}
	return ""
}

// fileAt 是 path 在記憶庫內的名稱、實際位置與其他名稱，path 可以尚未建立。
// 實際位置在記憶庫以外或不供讀取時為錯誤，呼叫端不讀取也不寫入。
func fileAt(dataRoot, path string) (file markdown, err error) {
	real, readable := locationIn(realPath(dataRoot), realPath(path))
	file.real = real
	name, err := filepath.Rel(dataRoot, path)
	if file.name = filepath.ToSlash(name); err != nil || !filepath.IsLocal(name) {
		file.name = file.real
	}
	if !readable {
		return file, &fileError{file.name, "實際位置在記憶庫以外或不供讀取，保存後讀不到，未變更。請使用者檢查連結：" + file.name}
	}
	if file.info, err = os.Stat(path); err == nil {
		files, _, _ := markdownFiles(dataRoot)
		file.aliases = sameFile(files, file.info)
		if !slices.ContainsFunc(file.aliases, func(f markdown) bool { return f.name == file.name }) {
			file.aliases = append(file.aliases, file) // 讀取不會列出的名稱
		}
	}
	return file, nil
}

// checkPlace 確認 e 寫到 path 後，讀取的判定與寫入時相同。
// 否則會回報已保存，卻沒有對話讀得到，或被當成封存、歷史或其他專案的內容。
func checkPlace(dataRoot, path string, e Entry) error {
	file, err := fileAt(dataRoot, path)
	if err != nil {
		return err
	}
	want, got := judgeAt(markdown{name: file.name, real: file.name}, e), judge(file, e)
	if reason := got.unresolved(); reason != "" {
		return InvalidInput(reason)
	}
	if got.Status != want.Status || got.past != want.past || !slices.Equal(got.Scope, want.Scope) {
		return &fileError{file.name, "這個位置連結到封存、歷史或專案概覽，保存後會變成另一種內容，未變更。請使用者檢查連結：" + file.name}
	}
	return nil
}

// parseText 解析記憶檔案。讀取不提供編碼錯誤的檔案，因此也不能寫入。
func parseText(path string, data []byte) (*Document, error) {
	if !utf8.Valid(data) {
		return nil, &fileError{path, "檔案不是有效的 UTF-8 文字，讀取不提供其中的內容，未變更。請使用者先修正：" + path}
	}
	return ParseDocument(data), nil
}
