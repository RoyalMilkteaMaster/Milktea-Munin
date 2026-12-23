package memory

import (
	"fmt"
	"path/filepath"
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

func (r LifecycleRequest) open() (w *writer, unlock func(), err error) {
	if err := CheckSecret(r.ID, false); err != nil { // 之後的錯誤會引用識別
		return nil, nil, err
	}
	return openWriter(r.RuntimeRoot, inProject(r.RuntimeRoot, r.Context))
}

// inProject 在沒有指明專案時由工作目錄辨識，與讀取相同。
func inProject(runtimeRoot string, c Context) Context {
	if c.Project = foldTag(c.Project); c.Project == "" {
		c.Project = identify(runtimeRoot, c.Dir)
	}
	return c
}

// target 找出條目，並確認有權變更且與所見的版本相同。
func (w *writer) target(r LifecycleRequest) (*StoredEntry, error) {
	e, err := w.byID(r.ID)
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
func Archive(r LifecycleRequest) (*WriteResult, error) {
	w, unlock, err := r.open()
	if err != nil {
		return nil, err
	}
	defer unlock()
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
func Unarchive(r LifecycleRequest) (*WriteResult, error) {
	w, unlock, err := r.open()
	if err != nil {
		return nil, err
	}
	defer unlock()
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
		return InvalidInput("同主題已有使用中的內容，未變更：" + other.ID + "（" + other.Path + "）。請由使用者決定保留哪一筆，先封存或遺忘另一筆")
	}
	return nil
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
