package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// LifecycleRequest 指定要封存、遺忘或徹底刪除的一筆條目。只在使用者要求時呼叫。
type LifecycleRequest struct {
	RuntimeRoot string
	Context     Context
	ID, Seen    string // 條目與所見的版本
	Confirmed   bool   // 使用者本人已確認解除或恢復紅燈
	Now         time.Time
}

// openLibrary 取得記憶庫的鎖。要變更資料時另須 hold。
func (r LifecycleRequest) openLibrary() (w *writer, unlock func(), err error) {
	if err := CheckSecret(r.ID, false); err != nil { // 之後的錯誤會引用識別
		return nil, nil, err
	}
	w, unlock, err = openWriter(r.RuntimeRoot, r.Context.outside()) // 沒有指明專案時由工作目錄辨識，與讀取相同
	if err == nil {
		// 帳號尚未接入時仍可寫入本機狀態，但不能查詢任何條目或復原紀錄，否則查無此筆與受限的結果不同，可以用來探測。
		if err = w.access.Check(Read, Resource{}); err == nil {
			err = checkLocalLimits(r.RuntimeRoot)
		}
		if err != nil {
			unlock()
			return nil, nil, err
		}
		w.local = true
		w.mark()
	}
	return w, unlock, err
}

// open 取得記憶庫與授權設定的鎖，直到變更完成。
func (r LifecycleRequest) open() (w *writer, unlock func(), err error) {
	w, unlockLibrary, err := r.openLibrary()
	if err != nil {
		return nil, nil, err
	}
	release, err := w.hold()
	if err != nil {
		unlockLibrary()
		return nil, nil, err
	}
	return w, func() { release(); unlockLibrary() }, nil
}

// hold 取得本機設定的鎖，再重新讀取授權與條目。持有期間授權與接入的記憶庫不會改變，
// 撤回授權的命令結束後，就不會再有依舊授權進行的變更。須在記憶庫的鎖之後取得。
func (w *writer) hold() (release func(), err error) {
	if release, err = lockConfig(w.access.runtimeRoot); err != nil {
		return nil, err
	}
	if err = w.renew(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// renew 重新讀取授權與條目，須持有本機設定的鎖，見 hold。
func (w *writer) renew() (err error) {
	// 命令沿用的設定在改接記憶庫或停用 Memory 後不會更新，須直接讀取才看得到，否則會以舊的授權寫入原本的記憶庫。
	if err = refreshConfig(w.access.runtimeRoot); err == nil {
		w.access, err = OpenAccess(w.access.runtimeRoot, w.access.context)
	}
	if err == nil {
		err = w.access.Check(Write, Resource{Path: LocalState})
	}
	if err == nil && w.access.dataRoot != w.dataRoot {
		err = &Restricted{"接入的記憶庫已改變，請重新執行"}
	}
	if err == nil {
		err = w.load()
	}
	return err
}

// errLimitsUnknown 是匯入紀錄存在卻無法完整讀出時的固定說明。
var errLimitsUnknown = &Restricted{"匯入紀錄 " + importRecordFile + " 無法讀取，不能確認這台電腦記下的範圍限制，封存、遺忘、復原與徹底刪除都先停止，未顯示也未變更任何資料。" +
	"請先修復本機狀態目錄（預設 ~/.munin）的這個檔案，或由備份放回，再重新執行"}

// checkLocalLimits 在匯入紀錄存在卻無法完整讀出時停止整個命令。這台電腦已知的限制只記在那裡，破壞性的操作不能依不完整的授權執行，
// 也不逐一判斷哪些條目與復原紀錄和匯入有關。名稱確實不存在時表示這台電腦沒有匯入過，沒有只記在本機的限制，照常執行。
func checkLocalLimits(runtimeRoot string) error {
	path := filepath.Join(runtimeRoot, importRecordFile)
	_, err := loadImportRecord(runtimeRoot)
	if _, gone := os.Lstat(path); err == nil && !errors.Is(gone, fs.ErrNotExist) {
		_, err = os.Stat(path) // 名稱還在而目標不見的連結，loadImportRecord 會當成沒有紀錄
	}
	if err != nil {
		return errLimitsUnknown
	}
	return nil
}

func (w *writer) canRead(e StoredEntry) bool {
	return w.access.sees(e)
}

func (w *writer) has(id string) bool {
	return slices.ContainsFunc(w.entries, func(e StoredEntry) bool { return e.ID == id })
}

// visibleByID 是 byID，但拒絕這個對話不能讀取的條目。
func (w *writer) visibleByID(id string) (*StoredEntry, error) {
	for _, e := range w.entries {
		if e.ID == id && !(w.canRead(e) && w.canHandle(e)) {
			return nil, &Restricted{"內容所屬範圍的授權不允許這項操作"}
		}
	}
	// 封存的內容也能恢復、遺忘與徹底刪除，因此封存位置的起始標記之後也可能有這一筆。
	if files := w.maskedAnywhere(func(StoredEntry) bool { return !w.has(id) }); len(files) > 0 {
		return nil, fmt.Errorf("找不到指定的識別，它可能在標記之後。%w", maskedError(w.known(files)))
	}
	return w.byID(id)
}

// canHandle 在設有隔離對象時排除範圍無法辨識的內容，它可能是寫錯的隔離對象，與 SetChatScope 相同。
func (w *writer) canHandle(e StoredEntry) bool {
	return !w.access.settings.isolates() || !unrecognized(e.Scope) && !slices.ContainsFunc(e.Scope, w.access.settings.names)
}

// named 是訊息中其他條目的名稱，不能說出時不含識別與位置。
func (w *writer) named(e StoredEntry) string {
	if !w.access.offers(e) {
		return "因授權限制不能顯示的一筆"
	}
	return w.access.settings.id(e.ID) + "（" + w.access.settings.known(e.Path) + "）"
}

// target 找出條目，並確認有權變更且與所見的版本相同。
func (w *writer) target(r LifecycleRequest) (*StoredEntry, error) {
	e, err := w.visibleByID(r.ID)
	if err != nil {
		return nil, err
	}
	if err := w.checkWrite(e.Path, e.Entry, e); err != nil {
		return nil, err
	}
	if r.Seen != e.Version() {
		return nil, &NeedsConfirmation{"內容與所見的版本不同，未變更。請重新查看後再由使用者決定：munin memory-search --deep " + r.ID}
	}
	return e, nil
}

// checkRed 要求本人確認使紅燈生效或失效的變更，與 WritePolicy 的規則相同。
func (r LifecycleRequest) checkRed(e Entry) error {
	if !r.Confirmed && (e.Level == "red" || e.unclear == unclearLevel) {
		return &NeedsConfirmation{"這筆是重大禁止（紅燈）或等級無法辨識，解除或恢復須由使用者本人確認。確認後以相同參數加上 --confirm 執行"}
	}
	return nil
}

// Archive 把有效條目移到 archive/，退出日常讀取，仍可主動查找。
func Archive(r LifecycleRequest) (result *WriteResult, err error) {
	defer conceal(r.RuntimeRoot, &err)
	w, unlock, err := r.open()
	if err != nil {
		return nil, err
	}
	defer unlock()
	defer func() { w.show(result) }()
	return w.archive(r)
}

func (w *writer) archive(r LifecycleRequest) (*WriteResult, error) {
	e, err := w.target(r)
	switch {
	case err != nil:
		return nil, err
	case e.Kind == "history":
		return nil, InvalidInput("歷史索引不在日常讀取的範圍，不需封存")
	case e.Kind == "overview":
		return nil, InvalidInput("專案概覽請使用 munin project-update --state 已封存，並以 --basis 說明依據")
	case e.Status == "archived":
		return w.unchanged(e), nil
	case e.Status == "pending":
		return nil, InvalidInput("這是待確認的內容，請使用 munin memory-pending 決定")
	case e.unclear == unclearStatus:
		return nil, InvalidInput(e.unresolved())
	}
	if err := r.checkRed(e.Entry); err != nil {
		return nil, err
	}
	next := e.Entry
	next.Status = "archived"
	proposals := 0
	pieces, _ := w.withDerived(*e)
	for _, p := range pieces[1:] {
		if p.Status == "pending" {
			proposals++
		}
	}
	w.notSecret = true // 搬移已保存的內容，不是新的輸入
	result, err := w.save(next, e, toArchive(e.Path))
	if err == nil && proposals > 0 {
		result.Notes = append(result.Notes, fmt.Sprintf("還有 %d 筆待確認內容要更新這一筆，沒有一併封存，請由使用者以 munin memory-pending 決定", proposals))
	}
	return result, err
}

// Unarchive 讓封存的條目恢復使用，放回原本的位置。
func Unarchive(r LifecycleRequest) (result *WriteResult, err error) {
	defer conceal(r.RuntimeRoot, &err)
	w, unlock, err := r.open()
	if err != nil {
		return nil, err
	}
	defer unlock()
	defer func() { w.show(result) }()
	e, err := w.target(r)
	switch {
	case err != nil:
		return nil, err
	case e.Kind == "history" || e.past:
		return nil, InvalidInput("歷史內容不能恢復為使用中，需要時請另外保存")
	case e.Kind == "overview":
		return nil, InvalidInput("專案概覽請使用 munin project-update --state 進行中")
	case e.Status == "active":
		return w.unchanged(e), nil
	case e.Status != "archived":
		return nil, InvalidInput("這筆不是封存的內容，未變更")
	}
	if err := r.checkRed(e.Entry); err != nil {
		return nil, err
	}
	next := e.Entry
	next.Status = "active"
	path := fromArchive(e.Path)
	if locate(filepath.ToSlash(path)).Kind == "" { // 使用者自行整理過的封存檔案，原本的位置不明
		path = entryPath(next, w.isPrivate(e.Path), r.Now)
	}
	if err := w.checkTopic(next, path); err != nil {
		return nil, err
	}
	w.notSecret = true
	return w.save(next, e, path)
}

// checkTopic 避免恢復的內容與之後保存的同主題內容同時有效。
func (w *writer) checkTopic(next Entry, path string) error {
	if other := w.find(next, path, w.isPrivate(path), sameTopic); other != nil {
		return w.sameTopicError(*other)
	}
	return nil
}

func (w *writer) sameTopicError(other StoredEntry) error {
	return InvalidInput("同主題已有使用中的內容，未變更：" + w.named(other) + "。請由使用者決定保留哪一筆，先封存或遺忘另一筆")
}

func toArchive(path string) string {
	if topFolder(path) == "private" {
		rest, _ := filepath.Rel("private", path)
		return filepath.Join("private", "archive", rest)
	}
	return filepath.Join("archive", path)
}

func fromArchive(path string) string {
	parts := strings.Split(filepath.ToSlash(path), "/")
	for i, part := range parts[:len(parts)-1] {
		if strings.EqualFold(part, "archive") {
			return filepath.Join(append(parts[:i:i], parts[i+1:]...)...)
		}
	}
	return path
}
