package memory

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	keyForgetAction = "forget_action"
	ForgetEntry     = "forget"  // 停止使用，期限內可復原
	ForgetArchive   = "archive" // 改為封存

	// RecoveryPeriod 是一般遺忘後可復原的期間，期滿移除復原內容。
	RecoveryPeriod = 30 * 24 * time.Hour

	// forgottenFile 位於 Runtime Root，不會被讀取掃描到，也不進 Git。只含期限內的復原內容。
	forgottenFile = "forgotten.json"

	// forgottenKeyFile 是這台設備為復原紀錄產生的金鑰，同樣只在 Runtime Root。
	forgottenKeyFile = "forgotten.key"
)

// forgotten 是一次遺忘移出記憶庫的內容。
type forgotten struct {
	ID       string     `json:"id"`
	At       time.Time  `json:"at"`
	Items    []setAside `json:"items"`              // 第一筆是遺忘的條目，其餘是一併停用的候選、索引與每日摘要
	Excluded []string   `json:"excluded,omitempty"` // 因這次遺忘才排除的來源項目，復原時解除
	Beside   []string   `json:"beside,omitempty"`   // 遺忘當時就已並存的同主題條目，復原時不算衝突
	MAC      string     `json:"mac"`                // 以本機金鑰計算的訊息鑑別碼，見 signed

	raw     json.RawMessage // 讀取時的原文，發現與另一批重複時用來原樣保留
	damaged json.RawMessage // 讀不懂的紀錄，原樣保留。ID 盡可能讀出，其他欄位為零值
	why     string          // 讀不懂的原因
}

type setAside struct {
	Path string `json:"path"`
	Text string `json:"text"` // 移出的一筆條目原文

	// 以下用來逐位元組放回。Rest 是移出後檔案的摘要，檔案又有改動時不使用。
	Rest string `json:"rest"`
	At   int    `json:"at"`

	local *indexTopics // 由 loadForgotten 填入，entry 據此帶上這台電腦已知的限制
}

// same 表示與 x 是同一次移出的內容，例如中斷後重做。
func (s setAside) same(x setAside) bool { return s.Path == x.Path && s.Text == x.Text }

var hashForm = regexp.MustCompile(`^[0-9a-f]{16}$`) // shortHash 的結果

// maxPlace 是記憶檔案中位置的上限（1 GiB）。紀錄的數字來自檔案，先核對範圍，之後的加減才不會溢位。
const maxPlace = 1 << 30

func placed(at int) bool { return at >= 0 && at <= maxPlace }

// sound 確認這一項是遺忘寫得出來的：造出一份原文，用遺忘時的同一段程式再移出一次，要能成功。
// 紀錄不含檔案的其他內容，只有它的摘要，所以原文以最少的內容造出。有沒有改動原處都適用。
func (s setAside) sound() bool {
	doc := ParseDocument([]byte(s.Text))
	if len(doc.sections) != 1 || doc.sections[0].entry == nil || !hashForm.MatchString(s.Rest) || !placed(s.At) ||
		!filepath.IsLocal(s.Path) || filepath.Clean(s.Path) != s.Path || strings.Contains(s.Path, "\x00") || !strings.EqualFold(filepath.Ext(s.Path), ".md") {
		return false
	}
	before := ""
	if s.At > 0 { // 前面有任何內容時，條目由新的一行開始
		before = "\n"
	}
	e := s.entry()
	_, err := e.markdown()
	_, failed := takeOut(e, ParseDocument([]byte(before+s.Text)))
	return err == nil && failed == nil && (s.At == 0 || s.Rest != shortHash(""))
}

var errDamaged = errors.New("復原紀錄已損壞，無法確認放回後的內容，未變更任何資料。" + DamagedHelp)

// DamagedHelp 說明損壞的紀錄在哪裡與下一步。Runtime Root 可以另外指定，因此不寫死完整路徑。
const DamagedHelp = damagedPlace + "。確定不需要某一筆時，以 munin memory-restore 列出代號，再執行 munin memory-purge --record <代號> 只移除那一筆"

const damagedPlace = "可能是驗證用的 " + forgottenKeyFile + " 遺失或換過，請先找回原本的檔案放回同一目錄，紀錄就能恢復。也可能只是較舊版本寫入、目前無法讀取的格式，內容不一定已毀損。紀錄原樣保留在本機狀態目錄（預設 ~/.munin）的 " + forgottenFile

// putInto 把內容放回移出時的位置，檔案與移出後不同時為否。放回後再移出一次須得到相同的檔案，不符時回傳錯誤，不猜測位置。
func (s setAside) putInto(doc *Document) (bool, error) {
	rest := string(doc.Bytes())
	if s.Rest != shortHash(rest) {
		return false, nil
	}
	if s.At > len(rest) {
		return true, errDamaged
	}
	text := []byte(rest[:s.At] + s.Text + rest[s.At:])
	joined, again := ParseDocument(text), ParseDocument(text)
	again.Remove(s.entry().ID)
	if string(again.Bytes()) != rest || !slices.ContainsFunc(joined.sections, func(x section) bool { return x.raw == s.Text }) {
		return true, errDamaged
	}
	*doc = *joined
	return true, nil
}

func (s setAside) entry() StoredEntry {
	e := ParseDocument([]byte(s.Text)).Entries()[0] // 讀取時已確認
	name := filepath.ToSlash(s.Path)
	e = judge(markdown{name: name, real: name}, e)
	if s.local != nil { // 與讀取、現存條目用同一個判斷，放回的仍是原文
		e.Scope = s.local.scope(e)
	}
	return StoredEntry{e, s.Path}
}

// signed 填入訊息鑑別碼，涵蓋整次的內容與各項的順序。沒有金鑰就算不出來，
// 因此內容不論怎麼改寫都會發現，不必逐一判斷改寫後是否合理。
func (f forgotten) signed(key []byte) forgotten {
	f.MAC = ""
	data, _ := json.Marshal(f) // 只含文字、數字與時間，不會失敗
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	f.MAC = hex.EncodeToString(mac.Sum(nil))
	return f
}

// recoveryKey 讀取復原紀錄的金鑰。還沒有時產生一把新的，fresh 為真，由 saveForgotten 保存。
// 新的金鑰與任何現有的紀錄都不相符，因此金鑰遺失時，原有的紀錄會視為損壞並保留。
func recoveryKey(runtimeRoot string) (key []byte, fresh bool, err error) {
	data, err := readRegular(filepath.Join(runtimeRoot, forgottenKeyFile))
	if errors.Is(err, fs.ErrNotExist) {
		key = make([]byte, sha256.Size)
		rand.Read(key)
		return key, true, nil
	}
	if err == nil {
		if key, err = hex.DecodeString(strings.TrimSpace(string(data))); err != nil || len(key) != sha256.Size {
			err = errors.New("內容不完整或已改動")
		}
	}
	if err != nil { // 不能自行換一把，否則原有的紀錄都不能復原
		return nil, false, fmt.Errorf("驗證復原紀錄的檔案 %s 無法讀取，未變更：%w。它在本機狀態目錄（預設 ~/.munin）。有備份時請放回，確定不需要現有的復原內容時可自行刪除，之後會重新產生", forgottenKeyFile, err)
	}
	return key, false, nil
}

// sound 檢查不需記憶庫就能判定的結構，不符的紀錄視為損壞。
func (f forgotten) sound() bool {
	if len(f.Items) == 0 || slices.ContainsFunc(f.Items, func(s setAside) bool { return !s.sound() }) {
		return false
	}
	ids := map[string]bool{}
	for _, e := range f.entries() {
		ids[e.ID] = true
	}
	return f.ID == f.Items[0].entry().ID && len(ids) == len(f.Items) && len(missing(itemsOf(f.entries()), f.Excluded)) == 0 &&
		slices.Equal(f.Excluded, mergeSources(nil, f.Excluded...)) && // 同一項只列一次
		!slices.ContainsFunc(f.Items[1:], func(s setAside) bool { return !s.follows() })
}

// follows 表示這一項可能隨另一筆一併移出，種類與 derived 相同。只看這一項：徹底刪除可以合法地只清除
// 同一批的一部分，留下的項目之間不一定相關。
func (s setAside) follows() bool {
	e := s.entry()
	return e.Status == "pending" && e.Replaces != "" || e.Kind == "history" && len(sourceItems(e)) > 0 || e.automatic()
}

// readForgotten 讀取一次遺忘，不完整或與鑑別碼不符時只保留原樣。
func readForgotten(data json.RawMessage, key []byte) (f forgotten) {
	err := json.Unmarshal(data, &f)
	f.At = f.At.UTC() // 寫入時一律為 UTC
	genuine := err == nil && hmac.Equal([]byte(f.MAC), []byte(f.signed(key).MAC))
	again, _ := json.Marshal(f)
	var plain bytes.Buffer
	_ = json.Compact(&plain, data)
	// 重新編碼後逐位元組相同，才沒有重複、缺漏、改名、型別不同或不認得的欄位。
	if genuine && bytes.Equal(again, plain.Bytes()) && f.sound() {
		f.raw = data
		return f
	}
	var known struct {
		ID    string
		MAC   *string
		Items []struct{ From, Cuts json.RawMessage } // 只移出一行時的欄位，現在的版本不使用
	}
	why := "損壞，內容不完整或不是遺忘寫得出來的"
	switch readable := json.Unmarshal(data, &known) == nil && len(known.Items) > 0; {
	case readable && (known.MAC == nil || slices.ContainsFunc(known.Items, func(s struct{ From, Cuts json.RawMessage }) bool { return s.From != nil || s.Cuts != nil })):
		why = "較舊版本的格式"
	case readable && err == nil && !genuine:
		why = MismatchedKey
	}
	return forgotten{ID: known.ID, damaged: data, why: why}
}

// MismatchedKey 是金鑰可能找得回來時的原因。
const MismatchedKey = "與鑑別碼不符，金鑰遺失或換過，或內容已改動"

// check 在遺忘變更任何資料以前，確認紀錄能通過讀取時的驗證，並由 edits 移出後的檔案重建出原本的檔案。
func (f forgotten) check(dataRoot string, edits []*fileEdit) bool {
	data, _ := json.Marshal(f.signed(nil)) // 只檢查內容，還不保存
	again := readForgotten(data, nil)
	ok := again.damaged == nil
	rebuilt := map[string]*Document{}
	for _, e := range edits {
		rebuilt[e.real] = ParseDocument(e.after.Bytes())
	}
	for _, s := range slices.Backward(again.Items) {
		// 以準備時記下的名稱找出改寫，不重新解析位置：連結在準備之後被換掉時會找不到文件。
		path := filepath.Join(dataRoot, s.Path)
		i := slices.IndexFunc(edits, func(e *fileEdit) bool {
			return slices.ContainsFunc(e.names, func(n seenName) bool { return n.path == path })
		})
		if i < 0 { // 沒有記下名稱的改寫，只有測試會直接組出來
			i = slices.IndexFunc(edits, func(e *fileEdit) bool { return e.real == realPath(path) })
		}
		if i < 0 {
			return false
		}
		done, err := s.putInto(rebuilt[edits[i].real])
		ok = ok && done && err == nil
	}
	for _, e := range edits {
		ok = ok && string(rebuilt[e.real].Bytes()) == string(e.before)
	}
	return ok
}

func (f forgotten) until() time.Time { return f.At.Add(RecoveryPeriod) }

// alone 表示這一次只含單獨的一筆，與其他遺忘無關。另一批損壞時，只有這種能確定可以復原。
func (f forgotten) alone() bool {
	e := f.Items[0].entry()
	return len(f.Items) == 1 && len(f.Excluded) == 0 && e.Kind != "history" && e.Replaces == "" && !e.automatic()
}

// expired 不含損壞的紀錄，它的時間無法確認。
func (f forgotten) expired(now time.Time) bool { return f.damaged == nil && !now.Before(f.until()) }

func (f forgotten) entries() (entries []StoredEntry) {
	for _, s := range f.Items {
		entries = append(entries, s.entry())
	}
	return entries
}

// holder 找出仍在遺忘中、e 由它衍生的內容，沒有時為 -1。在它復原以前，e 不能放回。
// 正在復原的 id 不算。索引只有標題，兩份索引不互相限制。
func holder(list []forgotten, id string, e StoredEntry) int {
	return slices.IndexFunc(list, func(f forgotten) bool {
		return f.ID != id && slices.ContainsFunc(f.Items, func(s setAside) bool {
			from := s.entry()
			return from.Kind != "history" && derived(from, e)
		})
	})
}

// loadForgotten 只回傳期限內的內容，changed 表示檔案中還有期滿的內容。
func loadForgotten(runtimeRoot string, now time.Time) (list []forgotten, changed bool, err error) {
	data, err := readRegular(filepath.Join(runtimeRoot, forgottenFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	var batches []json.RawMessage
	if err == nil {
		if err = json.Unmarshal(data, &batches); err == nil && batches == nil {
			err = errors.New("內容是 null，不是清單")
		}
	}
	if err != nil { // 不能當成沒有內容，改寫會失去其他復原資料
		return nil, false, fmt.Errorf("復原內容無法讀取，未變更：%w。%s。確定不需要其中任何復原內容時，可自行刪除該檔案", err, damagedPlace)
	}
	key, _, err := recoveryKey(runtimeRoot)
	if err != nil {
		return nil, false, err
	}
	copies := map[string]int{}
	topics := &indexTopics{runtimeRoot: runtimeRoot, strict: true}
	for _, batch := range batches {
		f := readForgotten(batch, key)
		if f.expired(now) {
			changed = true
			continue
		}
		for i := range f.Items {
			f.Items[i].local = topics
		}
		if f.damaged == nil {
			copies[f.MAC]++
		}
		list = append(list, f)
	}
	for i, f := range list {
		if copies[f.MAC] > 1 { // 同一次遺忘不會有兩份
			list[i] = forgotten{ID: f.ID, damaged: f.raw, why: "損壞，同一次遺忘有兩份"}
		}
	}
	return list, changed, nil
}

func saveKey(runtimeRoot string, key []byte) error {
	return writeState(filepath.Join(runtimeRoot, forgottenKeyFile), []byte(hex.EncodeToString(key)+"\n"))
}

// saveForgotten 須持有記憶庫鎖。失敗時紀錄與金鑰維持原狀，呼叫端不必還原它們。讀不懂的紀錄逐位元組保留。
func saveForgotten(runtimeRoot string, list []forgotten) error {
	path := filepath.Join(runtimeRoot, forgottenFile)
	if len(list) == 0 {
		if err := removeFile(path); err != nil {
			return err
		}
		_ = removeFile(filepath.Join(runtimeRoot, forgottenKeyFile)) // 沒有紀錄時已無用途。紀錄已經移除，留下金鑰不算失敗
		return nil
	}
	var key []byte
	var fresh bool
	if slices.ContainsFunc(list, func(f forgotten) bool { return f.damaged == nil }) { // 全部損壞時不產生金鑰，原本的那一把可能還找得回來
		var err error
		if key, fresh, err = recoveryKey(runtimeRoot); err == nil && fresh { // 先保存金鑰，中斷時才不會留下無法驗證的紀錄
			err = saveKey(runtimeRoot, key)
		}
		if err != nil {
			return err
		}
	}
	batches := make([][]byte, len(list))
	for i, f := range list {
		if batches[i] = f.damaged; f.damaged != nil {
			continue
		}
		data, err := json.Marshal(f.signed(key))
		if err != nil {
			return err
		}
		batches[i] = data
	}
	// 不以 json.Marshal 合併：它會重新編碼讀不懂的紀錄，改寫後可能與另一批相同而讓兩批都不能復原。
	err := writeState(path, slices.Concat([]byte("["), bytes.Join(batches, []byte(",")), []byte("]\n")))
	if err != nil && fresh {
		_ = removeFile(filepath.Join(runtimeRoot, forgottenKeyFile))
	}
	return err
}

// RemoveExpired 移除期滿的復原內容，沒有時不取得鎖也不寫入。
func RemoveExpired(runtimeRoot string, now time.Time) (err error) {
	defer conceal(runtimeRoot, &err)
	if _, expired, err := loadForgotten(runtimeRoot, now); err != nil || !expired {
		return err
	}
	unlock, err := lockLibrary(runtimeRoot)
	if err != nil {
		return err
	}
	defer unlock()
	list, _, err := loadForgotten(runtimeRoot, now)
	if err != nil {
		return err
	}
	return saveForgotten(runtimeRoot, list)
}

// exclude 設定或解除來源項目的排除，回傳實際改變的項目。須持有記憶庫鎖。
// 排除時會一併清掉對話的主題與情境，因此以 undo 放回原本的紀錄，不能只解除排除。
// entries 是這次移出或放回的條目，記在它所屬對話的 Gone。
func exclude(runtimeRoot string, items []string, on bool, entries []StoredEntry) (changed []string, undo func() error, err error) {
	undo = func() error { return nil }
	entries = slices.DeleteFunc(slices.Clone(entries), func(e StoredEntry) bool { return !slices.ContainsFunc(sourceItems(e), isChat) })
	if len(items)+len(entries) == 0 {
		return nil, undo, nil
	}
	path := filepath.Join(runtimeRoot, importRecordFile)
	before, err := readRegular(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, undo, err
	}
	err = updateImportRecord(runtimeRoot, func(record importRecord) {
		for _, e := range entries {
			for _, id := range sourceItems(e) {
				item := record[id]
				if on && isChat(id) {
					item.Gone = mergeSources(item.Gone, e.ID)
				} else if item.Gone = missing([]string{e.ID}, item.Gone); len(item.Gone) == 0 {
					item.Gone = nil
				}
				if record[id] = item; item.same(importedItem{}) {
					delete(record, id)
				}
			}
		}
		for _, id := range items {
			item := record[id]
			if item.Excluded == on {
				continue
			}
			item.Excluded = on
			changed = append(changed, id)
			if record[id] = item; item.same(importedItem{}) {
				delete(record, id) // 留下空紀錄會被當成有新內容
			}
		}
	})
	return changed, func() error {
		if before == nil {
			return removeFile(path)
		}
		return writeState(path, before)
	}, err
}

// ForgetResult 只描述實際發生的事。
type ForgetResult struct {
	Archived *WriteResult // 依設定改為封存時的結果，其他欄位為零值

	Entry      StoredEntry
	Until      time.Time     // 可復原的期限
	Waits      string        // 衍生自仍在遺忘中的另一筆，須先復原它
	Partly     bool          // 一併停用的內容有些也來自仍在遺忘中的另一筆，到那一筆復原時才放回
	Proposals  int           // 一併停用的待確認內容
	Indexes    int           // 一併停用的歷史索引
	Sources    int           // 不再匯入的來源項目
	Restricted bool          // 有相關內容因授權而沒有處理
	Dailies    []StoredEntry // 一併停用、由 Munin 寫入且含目前進度的每日摘要
	Remaining
	Remote RemoteState
}

// Remaining 是沒有變更、仍可能含相同資訊的內容。
type Remaining struct {
	Readable []StoredEntry // 仍讀得到概覽目前進度的每日摘要與它的待確認更正，使用者改過的一筆不自動移出
	Entries  []StoredEntry // 其他條目
	Files    []string      // 手寫內容與記憶庫內的其他檔案
}

// Forget 依設定遺忘或封存一筆條目，action 為空字串時採用 forget_action。
// 遺忘會移出正文與衍生內容，隔離到期限為止，並排除同一來源項目。它不永久移除任何內容，無法復原的內容只能徹底刪除。
func Forget(r LifecycleRequest, action string) (_ *ForgetResult, err error) {
	defer conceal(r.RuntimeRoot, &err)
	w, unlock, err := r.open()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if action == "" {
		if action, err = w.access.choice(keyForgetAction, ForgetEntry, ForgetArchive); err != nil {
			return nil, err
		}
	}
	switch action {
	case ForgetEntry:
		return w.forget(r)
	case ForgetArchive:
		result, err := w.archive(r)
		w.show(result)
		return &ForgetResult{Archived: result}, err
	}
	return nil, InvalidInput("處理方式須為 forget 或 archive")
}

func (w *writer) forget(r LifecycleRequest) (*ForgetResult, error) {
	e, err := w.target(r)
	if err != nil {
		return nil, err
	}
	pieces, restricted := w.withDerived(*e)
	if err := w.unique(pieces); err != nil {
		return nil, err
	}
	f := forgotten{ID: e.ID, At: r.Now.UTC()}
	var changes []fileChange // 依序移出，記下放回的位置
	for _, p := range pieces {
		if _, err := p.markdown(); err != nil { // 先於紅燈的確認，那項確認不包含永久移除
			return nil, &NeedsConfirmation{"這筆或一併停用的內容含明確的憑證，或手動改動後不符合條目格式，遺忘後無法復原，未變更。請使用者修正檔案後再遺忘，或查看範圍後徹底刪除：munin memory-purge --id " + r.ID}
		}
		changes = append(changes, w.change(p.Path, func(doc *Document) error {
			item, err := takeOut(p, doc)
			f.Items = append(f.Items, item)
			return err
		}))
	}
	edits, err := prepareEdits(w.dataRoot, changes...)
	if err != nil {
		return nil, err
	}
	defer closeFolders(edits)
	if !f.check(w.dataRoot, edits) {
		return nil, InvalidInput("這筆或一併停用的內容，寫法無法保證復原後相同，未變更。請先整理條目註解，或查看範圍後徹底刪除：munin memory-purge --id " + r.ID)
	}
	if !e.deep() {
		if err := r.checkRed(e.Entry); err != nil {
			return nil, err
		}
	}
	list, _, err := loadForgotten(r.RuntimeRoot, r.Now)
	if err != nil {
		return nil, err
	}
	_, fresh, err := recoveryKey(r.RuntimeRoot)
	if err != nil {
		return nil, err
	}
	record := filepath.Join(r.RuntimeRoot, forgottenFile)
	stored, err := readRegular(record)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, x := range w.entries {
		if x.ID != e.ID && sameUse(x, *e) {
			f.Beside = append(f.Beside, x.ID)
		}
	}
	for _, old := range list { // 並存的另一筆先遺忘時，復原的順序不影響結果
		if slices.Contains(old.Beside, e.ID) {
			f.Beside = append(f.Beside, old.ID)
		}
	}

	// 先保存復原內容與排除紀錄，最後才移出記憶庫。中斷時內容仍在，重做即可。
	old := slices.Clone(list)
	if i := latest(list, e.ID); i >= 0 && list[i].damaged == nil && f.absorb(list[i]) {
		list = slices.Delete(list, i, i+1)
	}
	sources := itemsOf(pieces)
	// 有損壞的紀錄時，只接受確定能復原的一筆。沒有任何紀錄與金鑰相符時，也不能確認金鑰是不是原本那一把，以它保存會讓兩邊無法同時復原。
	damaged := func(f forgotten) bool { return f.damaged != nil }
	if slices.ContainsFunc(old, damaged) && (!f.alone() || len(sources) > 0 || !slices.ContainsFunc(old, func(f forgotten) bool { return !damaged(f) })) {
		return nil, errors.New("隔離中有無法確認的復原紀錄，現在遺忘不能保證之後可以復原，未變更任何資料。請先處理那些紀錄再遺忘。" + DamagedHelp)
	}
	added, include, err := exclude(r.RuntimeRoot, sources, true, pieces)
	if err != nil {
		return nil, err
	}
	f.Excluded = mergeSources(f.Excluded, added...)
	if err := saveForgotten(r.RuntimeRoot, append(list, f)); err != nil {
		return nil, errors.Join(err, include())
	}
	if err := writeFiles(edits, nil); err != nil {
		if errors.Is(err, ErrNotRestored) { // 移出的部分只剩復原紀錄中的這一份
			return nil, fmt.Errorf("%w。復原內容已保留，問題排除後可放回：munin memory-restore --id %s", err, r.ID)
		}
		// 原樣放回紀錄檔，原本沒有時移除。金鑰只移除這次新產生的。
		var undone error
		if stored != nil {
			undone = writeState(record, stored)
		} else {
			undone = removeFile(record)
		}
		if undone == nil && fresh {
			undone = removeFile(filepath.Join(r.RuntimeRoot, forgottenKeyFile))
		}
		return nil, errors.Join(err, undone, include())
	}
	w.reload()
	var waits string
	if j := holder(list, f.ID, f.Items[0].entry()); j >= 0 {
		waits = w.named(list[j].Items[0].entry())
	}
	partly := slices.ContainsFunc(f.entries()[1:], func(e StoredEntry) bool { return holder(list, f.ID, e) >= 0 })
	remaining, _ := w.remaining(pieces, pieces)
	result := &ForgetResult{Entry: w.access.listed(pieces[0]), Until: f.until(), Waits: waits, Partly: partly, Restricted: restricted, Sources: len(sources),
		Remaining: remaining, Remote: w.remote(pieces[0].Path, true)}
	for _, p := range pieces[1:] {
		switch {
		case p.Kind == "history":
			result.Indexes++
		case p.Status == "pending":
			result.Proposals++
		default:
			result.Dailies = append(result.Dailies, w.access.listed(p))
		}
	}
	return result, nil
}

// takeOut 將 e 移出 doc，並記下逐位元組放回所需的位置。
func takeOut(e StoredEntry, doc *Document) (setAside, error) {
	s := setAside{Path: e.Path, Text: e.raw}
	for _, section := range doc.sections {
		if section.entry != nil && section.entry.ID == e.ID {
			break
		}
		s.At += len(section.raw)
	}
	err := removeSeen(doc, e)
	s.Rest = shortHash(string(doc.Bytes())) // 能不能據以放回，由 check 確認
	return s, err
}

func latest(list []forgotten, id string) int {
	for i, f := range slices.Backward(list) {
		if f.ID == id {
			return i
		}
	}
	return -1
}

// absorb 併入同一筆先前的遺忘，例如中斷後重做。位置或內容不同時不併入，兩個版本都保留到各自期滿。
func (f *forgotten) absorb(old forgotten) bool {
	for _, s := range old.Items {
		if !slices.ContainsFunc(f.Items, s.same) { // 併入這次沒有的項目會延長它的期限
			return false
		}
	}
	f.Excluded = old.Excluded
	return true
}

// withDerived 是 e 與記憶庫中由它衍生的內容，e 為第一筆。restricted 表示有些因授權而不能處理。
func (w *writer) withDerived(e StoredEntry) (pieces []StoredEntry, restricted bool) {
	found := related([]StoredEntry{e}, w.entries, func(i int) bool {
		other := w.entries[i]
		denied := w.checkWrite(other.Path, other.Entry, &other) != nil || !w.canHandle(other)
		restricted = restricted || denied
		return !denied
	})
	pieces = []StoredEntry{e}
	for _, i := range slices.Sorted(maps.Keys(found)) {
		pieces = append(pieces, w.entries[i])
	}
	return pieces, restricted
}

// unique 確認一併處理的條目識別不重複。使用者複製整筆時分不出哪一份才是，須先整理。
func (w *writer) unique(pieces []StoredEntry) error {
	for _, p := range pieces {
		if _, err := w.visibleByID(p.ID); err != nil {
			return err
		}
	}
	return nil
}

// reload 在寫入完成後重新讀取，之後輸出的版本才是改寫後的。內容已保存，讀取失敗不算失敗。
func (w *writer) reload() {
	if next := *w; next.load() == nil {
		*w = next
	}
}

// needles 是在其他位置找出同一筆內容的文字。太短的文字到處都有，不使用。
func needles(e StoredEntry) (texts []string) {
	lines := []string{e.Body}
	if e.Kind == "overview" || e.Kind == "daily" { // 逐行記錄，不比對欄位名稱
		lines = strings.Split(e.Body, "\n")
	}
	texts = []string{e.ID}
	for _, line := range lines {
		line = strings.TrimPrefix(strings.TrimSpace(line), "- ")
		if e.Kind == "overview" {
			_, line, _ = strings.Cut(line, "：")
		}
		if utf8.RuneCountInString(gist(line)) >= 4 {
			texts = append(texts, line)
		}
	}
	return texts
}

// alike 判斷其他內容是否可能含有相同資訊。以文字、來源與專案比對，不判斷語意。
type alike struct {
	entries                []StoredEntry
	sources, texts, titles []string
}

func alikeTo(entries []StoredEntry) (a alike) {
	a.entries, a.sources = entries, itemsOf(entries)
	for _, e := range a.entries {
		for _, text := range needles(e) {
			a.texts = append(a.texts, gist(text))
		}
		if title := gist(e.Title); utf8.RuneCountInString(title) >= 4 {
			a.titles = append(a.titles, title)
		}
	}
	return a
}

func saysAny(text string, texts []string) bool {
	text = gist(text)
	return slices.ContainsFunc(texts, func(s string) bool { return strings.Contains(text, s) })
}

func (a alike) entry(other StoredEntry) bool {
	return saysAny(other.plain(), a.texts) || overlaps(a.sources, sourceItems(other)) || slices.ContainsFunc(a.entries, func(e StoredEntry) bool {
		return other.Status == "pending" && sameTopic(e, other) || e.Kind == "overview" && other.isDailyOf(projectOf(e.Entry))
	})
}

// shows 表示 other 是使用者的每日摘要，其中仍讀得到停用的概覽目前的進度。
func (a alike) shows(other StoredEntry) bool {
	return slices.ContainsFunc(a.entries, func(e StoredEntry) bool {
		progress := foldText(fieldOf(e.Body, "進度"))
		return progress != "" && progressOf(e, other) && strings.Contains(foldText(other.Title+"\n"+other.Body), progress)
	})
}

// keeps 表示讀取不提供的一段原文仍含概覽的進度，與 shows 相同但沒有可用的條目。
func (a alike) keeps(raw string) bool {
	return slices.ContainsFunc(a.entries, func(e StoredEntry) bool {
		progress := foldText(fieldOf(e.Body, "進度"))
		return e.Kind == "overview" && progress != "" && strings.Contains(raw, projectOf(e.Entry)) && strings.Contains(foldText(raw), progress)
	})
}

// file 比對手寫內容與其他檔案，它們沒有來源，因此也比對標題。
func (a alike) file(text string) bool { return saysAny(text, a.texts) || saysAny(text, a.titles) }

// remaining 列出處理 pieces 之後，記憶庫中仍可能含相同資訊的內容。current 是 pieces 中位於記憶庫的部分。
// 只列出目前對話可讀的部分，是否處理由使用者決定。versions 是各項的位置與版本或內容的摘要，供確認代碼使用。
func (w *writer) remaining(pieces, current []StoredEntry) (r Remaining, versions []string) {
	like := alikeTo(pieces)
	for _, e := range w.entries {
		if slices.ContainsFunc(current, func(p StoredEntry) bool { return p.ID == e.ID }) || !w.access.offers(e) || unrecognized(e.Scope) || !like.entry(e) {
			continue
		}
		if like.shows(e) {
			r.Readable = append(r.Readable, w.access.listed(e))
		} else {
			r.Entries = append(r.Entries, w.access.listed(e))
		}
		versions = append(versions, shortHash(e.Path, e.ID, e.Version()))
	}
	add := func(path, version string) {
		if place := w.access.settings.known(path); !slices.Contains(r.Files, place) {
			r.Files = append(r.Files, place)
		}
		versions = append(versions, shortHash(path, version))
	}
	masked := w.maskedAnywhere(func(StoredEntry) bool { return true }) // 起始標記之後的內容不能比對，因此不論前面的內容都列出
	for _, path := range masked {
		add(path, "")
	}
	root := realPath(w.dataRoot)
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		rel, _ := filepath.Rel(root, path)
		if !d.Type().IsRegular() || w.access.Check(Read, Resource{Path: rel, Scope: locate(filepath.ToSlash(rel)).Scope}) != nil {
			return nil
		}
		data, err := readRegular(path)
		if err != nil {
			return nil
		}
		text, kept := string(data), false
		if strings.EqualFold(filepath.Ext(path), ".md") { // 條目已在上面比對
			text = ""
			for _, s := range ParseDocument(data).sections {
				// 讀取不提供的段落只在能確定不屬於隔離對象時比對。
				unsure := s.broken != intact || s.entry != nil && unrecognized(s.entry.Scope)
				if s.hidden || !unsure && s.entry != nil || unsure && (w.access.settings.isolates() || w.access.scopeLevel(s.scope) == Isolated) {
					continue
				}
				text, kept = text+s.raw, kept || unsure && like.keeps(s.raw)
			}
		}
		if (kept || like.file(text)) && !slices.Contains(masked, rel) {
			add(rel, shortHash(text))
		}
		return nil
	})
	return r, versions
}

// Recoverable 是期限內可復原的一筆。
type Recoverable struct {
	StoredEntry
	Until   time.Time
	Blocked bool // 因為另有損壞的紀錄，目前不能復原
	Waits   bool // 衍生自仍在遺忘中的另一筆，須先復原它
}

// Unreadable 是一筆讀不懂的復原紀錄，不含它的任何內容。
type Unreadable struct {
	Code   string // 在清單中的位置與原始位元組的摘要，不需要解析內容
	Size   int    // 位元組
	Reason string
	Level  Level // 目前對話對這一筆的權限，依仍看得出的範圍，見 scopesIn
}

// unreadable 供列出、預覽與確認共用。
func unreadable(list []forgotten, access *Access) (found []Unreadable) {
	topics := &indexTopics{runtimeRoot: access.runtimeRoot, strict: true}
	for i, f := range list {
		if f.damaged != nil {
			tags := topics.named(append(textsIn(f.damaged), string(f.damaged))) // 結構不完整時，原文也比對一次
			level := min(access.Level, access.scopeLevel(append(scopesIn(f.damaged), tags...)))
			if access.settings.names(string(f.damaged)) { // 只剩識別的 16 位也算，與讀取相同
				level = Isolated
			}
			found = append(found, Unreadable{fmt.Sprintf("%d-%s", i+1, shortHash(string(f.damaged))), len(f.damaged), f.why, level})
		}
	}
	return found
}

const unseen = `[\pZ\pC]*` // 空白、換行、控制字元與零寬字元

// 以下比對的文字都已轉成小寫，與 splitTag 相同。
var (
	limitNames  = `(` + strings.Join(limitKinds, "|") + `)`
	jsonEscapes = regexp.MustCompile(`(?:\\u[0-9a-fA-F]{4})+|\\["\\/bfnrt]`)
	projectID   = regexp.MustCompile(`\bp-[0-9a-f]{16}\b`) // NewID 的結果
	projectNext = regexp.MustCompile(`^` + unseen + `(p-[0-9a-f]{16})(?:[^\pL\pN_-]|$)`)
	// 概覽的目錄名稱，在結尾處可以是截斷的。
	overviewName = regexp.MustCompile(`\bproject-(?:overviews|[overiw]*(?:$|["\\\r\n]))[/\\]*`)
	// 類型名稱後接冒號。
	limitTag = regexp.MustCompile(`\b` + limitNames + unseen + `[:：]`)
	// 類型名稱之後就截斷：在文字結尾，或是字串只有它，也可能停在跳脫的中間。
	limitCut = regexp.MustCompile(`\b` + limitNames + unseen + `(?:\\+(?:u[0-9a-f]{0,3})?)?$` +
		`|"` + unseen + limitNames + `(?:` + unseen + `(?:\\+u?[0-9a-f]{0,3})?"|\pZ*[\r\n])`)
	quoteBefore = regexp.MustCompile(`[\[,]` + unseen + `(\\*)"` + unseen + `$`)
	quotedValue = regexp.MustCompile(`^` + unseen + `([^\pZ\pC",\[\]{}]*[^\pZ\pC",\[\]{}\\])` + unseen + `(\\*)"` + unseen + `(?:[,\]}:\\]|$)`)
)

// scopesIn 是讀不懂的紀錄仍看得出的適用範圍，取聯集，寧可多不可少。
func scopesIn(record json.RawMessage) (scope []string) {
	for _, text := range textsIn(record) {
		scope = append(scope, scopesInText(text)...)
	}
	return scope
}

// textsIn 是讀不懂的紀錄中的每一段文字，以及逐層解開跳脫的結果。它的結構不可靠，因此包含重複與改名的欄位、多層跳脫的內容。
func textsIn(record json.RawMessage) (texts []string) {
	d := json.NewDecoder(bytes.NewReader(record))
	for {
		token, err := d.Token()
		if err != nil {
			return texts
		}
		text, _ := token.(string)
		for before := ""; text != before; {
			texts = append(texts, text)
			before, text = text, jsonEscapes.ReplaceAllStringFunc(text, func(escape string) (plain string) {
				_ = json.Unmarshal([]byte(`"`+escape+`"`), &plain)
				return plain
			})
		}
	}
}

// scopesInText 的結果都由 splitTag 解讀：整段文字與其中每個引號內的字串原樣交給它，它認得的寫法這裡一定認得。
// 其他位置只補上兩件事：文字中任何一個完整的專案識別，以及看得出類型而看不出完整的識別時的 類型:，limitOf 會套用這一類最嚴的限制。
func scopesInText(text string) (scope []string) {
	scope = append(strings.Split(text, `"`), text)
	text = strings.ToLower(text)
	for _, id := range projectID.FindAllString(text, -1) {
		scope = append(scope, scopeProject+id)
	}
	for _, m := range anyProject.FindAllStringSubmatch(foldComment(text), -1) { // 夾了其他字元的寫法，與讀取相同
		scope = append(scope, scopeProject+"p-"+notHex.ReplaceAllString(m[1], ""))
	}
	for _, m := range overviewName.FindAllStringIndex(text, -1) {
		if !projectNext.MatchString(text[m[1]:]) {
			scope = append(scope, scopeProject)
		}
	}
	for _, m := range limitCut.FindAllStringSubmatch(text, -1) {
		scope = append(scope, m[1]+m[2]+":")
	}
	for _, m := range limitTag.FindAllStringSubmatchIndex(text, -1) {
		if name := text[m[2]:m[3]]; !wholeID(name, text, m[0], m[1]) {
			scope = append(scope, name+":")
		}
	}
	return scope
}

// wholeID 表示 text[start:end] 的 類型: 之後是完整的識別，而且 splitTag 也認得。專案的識別有固定的格式。
// 其他類型沒有，截斷後看不出來，因此只接受清單中前後引號成對的一個字串，與 scope、sources 的寫法相同。
func wholeID(name, text string, start, end int) bool {
	after := text[end:]
	value := projectNext.FindStringSubmatchIndex(after)
	if name+":" != scopeProject {
		open := quoteBefore.FindStringSubmatch(text[:start])
		value = quotedValue.FindStringSubmatchIndex(after)
		if open == nil || value != nil && open[1] != after[value[4]:value[5]] { // 跳脫的層數不同時，後面的引號屬於外層
			return false
		}
	}
	if value == nil {
		return false
	}
	kind, id := splitTag(text[start:end] + after[:value[3]])
	return kind == name && id == after[value[2]:value[3]]
}

// RecordRemoval 是移除一筆讀不懂的紀錄的預覽，或執行後的結果。
type RecordRemoval struct {
	Unreadable
	Confirm string // 代表這一筆的原始位元組，確認時須相同
	Changed bool   // 提供了代碼，但與這一筆不符
	Done    bool
	Expired bool // 同時移除了已期滿的復原內容
}

// RemoveRecord 只移除 record 所指的一筆讀不懂的復原紀錄，其他期限內的紀錄逐位元組不變。confirm 與預覽的代碼相符時才執行。
func RemoveRecord(r LifecycleRequest, record, confirm string) (_ *RecordRemoval, err error) {
	defer conceal(r.RuntimeRoot, &err)
	w, unlock, err := r.open()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := w.access.Check(Read, Resource{}); err != nil { // 帳號尚未接入時拒絕，寫入權已在 open 核對
		return nil, err
	}
	list, expired, err := loadForgotten(r.RuntimeRoot, r.Now)
	if err != nil {
		return nil, err
	}
	found := unreadable(list, w.access)
	i := slices.IndexFunc(found, func(u Unreadable) bool { return u.Code == record })
	if i < 0 {
		return nil, InvalidInput("沒有這個代號的讀不懂的復原紀錄，可能已移除、恢復，或內容與位置已改變，未變更任何資料。請以 munin memory-restore 重新列出")
	}
	at, _ := strconv.Atoi(record[:strings.Index(record, "-")])
	raw := list[at-1].damaged
	if found[i].Level < ReadWrite {
		return nil, &Restricted{"內容所屬範圍的授權不允許這項操作"}
	}
	result := &RecordRemoval{Unreadable: found[i], Confirm: shortHash(realPath(r.RuntimeRoot), record, string(raw))}
	if confirm != result.Confirm {
		result.Changed = confirm != ""
		return result, nil
	}
	var rest []forgotten
	for j, f := range list {
		if j != at-1 {
			if f.damaged == nil { // 讀得懂的也以原文寫回
				f.damaged = f.raw
			}
			rest = append(rest, f)
		}
	}
	result.Done, result.Expired = true, expired
	return result, saveForgotten(r.RuntimeRoot, rest)
}

// Recoverables 列出目前對話可讀的復原內容，不變更任何資料。Blocked 與 Waits 和 Restore 的判定相同。damaged 是無法列出內容與復原的紀錄。
func Recoverables(runtimeRoot string, c Context, now time.Time) (found []Recoverable, damaged []Unreadable, err error) {
	defer conceal(runtimeRoot, &err)
	if _, _, err := openLibrary(runtimeRoot); err != nil {
		return nil, nil, err
	}
	access, err := OpenAccess(runtimeRoot, c.outside())
	if err != nil {
		return nil, nil, err
	}
	if err := access.Check(Read, Resource{}); err != nil {
		return nil, nil, err
	}
	if err := checkLocalLimits(runtimeRoot); err != nil {
		return nil, nil, err
	}
	entries, _, _, err := loadEntries(access.dataRoot)
	if err != nil {
		return nil, nil, err
	}
	_, marks := splitExcluded(entries)
	list, _, err := loadForgotten(runtimeRoot, now)
	damaged = unreadable(list, access)
	for _, f := range list {
		if f.damaged != nil {
			continue
		}
		if e := f.Items[0].entry(); access.offers(e) {
			blocked := len(damaged) > 0 && (!f.alone() || list[latest(list, f.ID)].damaged != nil)
			found = append(found, Recoverable{access.listed(e), f.until(), blocked, holder(list, f.ID, e) >= 0 || excludedElsewhere(marks, f, e)})
		}
	}
	return found, damaged, err
}

// Restore 將期限內遺忘的內容放回原本的位置，並解除因此設定的來源排除。Seen 不使用。
func Restore(r LifecycleRequest) (_ *WriteResult, err error) {
	defer conceal(r.RuntimeRoot, &err)
	w, unlock, err := r.open()
	if err != nil {
		return nil, err
	}
	defer unlock()
	list, _, err := loadForgotten(r.RuntimeRoot, r.Now)
	if err != nil {
		return nil, err
	}
	i := latest(list, r.ID)
	if i < 0 {
		return nil, InvalidInput("沒有可復原的 " + r.ID + "，可能已期滿移除，或是在另一台設備遺忘")
	}
	f := list[i]
	if f.damaged != nil {
		return nil, errDamaged
	}
	rest := slices.Delete(slices.Clone(list), i, i+1)
	e := f.Items[0].entry()
	for _, item := range f.entries() { // 先確認有權處理，之後的檢查才能說明細節
		if err := w.checkWrite(item.Path, item.Entry, nil); err != nil {
			return nil, err
		}
		if !w.canHandle(item) {
			return nil, &Restricted{"內容所屬範圍的授權不允許這項操作"}
		}
	}
	if file, err := fileAt(w.dataRoot, filepath.Join(w.dataRoot, e.Path)); err == nil { // 同一個檔案的其他名稱可能更嚴，例如紅燈
		e.Entry = judge(file, ParseDocument([]byte(e.raw)).Entries()[0])
	}
	if j := holder(rest, r.ID, e); j >= 0 {
		return nil, InvalidInput("這筆衍生自仍在遺忘中的" + w.named(rest[j].Items[0].entry()) + "，放回會讓那筆內容重新出現，未變更。請先復原那一筆")
	}
	if excludedElsewhere(w.excluded, f, e) {
		return nil, InvalidInput("這筆索引的對話另有內容在其他設備遺忘，放回會讓它重新出現，未變更。請先在那一台復原並同步")
	}
	// 另一批損壞時，不能確認這一批是否也依據它的內容，只復原確定無關的一筆。
	if !f.alone() && slices.ContainsFunc(rest, func(other forgotten) bool { return other.damaged != nil }) {
		return nil, fmt.Errorf("%w。損壞的是另一次遺忘，無法確認這一筆是否與它有關", errDamaged)
	}
	if !e.deep() {
		if err := r.checkRed(e.Entry); err != nil {
			return nil, err
		}
	}
	if other := w.rival(e, f.Beside); other != nil {
		if e.Kind == "overview" {
			return nil, InvalidInput("這個專案已有另一份概覽，未變更：" + w.named(*other) + "。請由使用者決定保留哪一份，先遺忘另一份")
		}
		return nil, w.sameTopicError(*other)
	}

	// 衍生內容若也來自另一筆仍在遺忘中的內容，連同來源排除改由那一筆持有。
	var notes []string
	var changes []fileChange
	var back []StoredEntry
	for _, s := range f.Items {
		item := s.entry()
		if j := holder(rest, r.ID, item); j >= 0 {
			switch i := slices.IndexFunc(rest[j].Items, func(x setAside) bool { return x.entry().ID == item.ID }); {
			case i < 0:
				rest[j].Items = append(slices.Clone(rest[j].Items), s)
			case !s.same(rest[j].Items[i]): // 另一個版本，留在自己的一次遺忘中
				rest = append(rest, forgotten{ID: item.ID, At: f.At, Items: []setAside{s}})
			}
			notes = mergeSources(notes, "相關的索引或摘要也來自另一筆仍在遺忘中的內容，到那一筆也復原時才放回")
			continue
		}
		if excludedElsewhere(w.excluded, f, item) {
			rest = append(rest, forgotten{ID: item.ID, At: f.At, Items: []setAside{s}})
			notes = append(notes, "相關的歷史索引沒有放回：同一個對話另有內容在其他設備遺忘。在那一台復原並同步之後，可在這台以 munin memory-restore --id "+w.access.settings.id(item.ID)+" 放回")
			continue
		}
		if i := slices.IndexFunc(w.excluded, func(mark StoredEntry) bool { return mark.ID == exclusionID(item.ID) }); i >= 0 {
			changes = append(changes, w.removal(&w.excluded[i]))
		}
		back = append(back, item)
		change, err := w.putBack(s, item)
		if err != nil {
			return nil, err
		}
		if change != nil {
			changes = append(changes, *change)
		}
	}
	for j := range rest { // 同一筆較早的版本
		if rest[j].ID == r.ID {
			f.Excluded, rest[j].Excluded = mergeSources(f.Excluded, rest[j].Excluded...), nil
		}
	}
	var excluded []string
	for _, id := range f.Excluded {
		if j := slices.IndexFunc(rest, func(other forgotten) bool {
			return other.ID != r.ID && slices.Contains(itemsOf(other.entries()), id)
		}); j >= 0 {
			rest[j].Excluded = mergeSources(rest[j].Excluded, id)
		} else {
			excluded = append(excluded, id)
		}
	}
	slices.Reverse(changes) // 與移出的順序相反，同一個檔案的位置才相符
	edits, err := prepareEdits(w.dataRoot, changes...)
	if err != nil {
		return nil, err
	}
	defer closeFolders(edits)
	if err := writeFiles(edits, nil); err != nil {
		return nil, err
	}
	_, include, err := exclude(r.RuntimeRoot, excluded, false, back)
	if err == nil {
		if err = saveForgotten(r.RuntimeRoot, rest); err != nil {
			err = errors.Join(err, include())
		}
	}
	if err != nil {
		return nil, errors.Join(err, unwrite(edits))
	}
	w.reload()
	result := &WriteResult{State: Saved, Current: w.shown(&e), Remote: w.remote(e.Path, true), Notes: notes}
	if current, err := w.byID(e.ID); err == nil {
		result.Current = w.shown(current)
	}
	if !e.deep() {
		result.Notes = append(result.Notes, w.maskedNote()...)
	}
	return result, nil
}

// sameUse 表示兩筆不能同時使用：同專案的概覽，標題與保存位置不同也算，或同主題的有效內容。
func sameUse(a, b StoredEntry) bool {
	if a.Kind == "overview" {
		return b.Kind == "overview" && projectOf(a.Entry) == projectOf(b.Entry)
	}
	return !a.deep() && !b.deep() && sameTopic(a, b)
}

// rival 找出不能與 e 同時使用的另一筆，不含 beside。
func (w *writer) rival(e StoredEntry, beside []string) *StoredEntry {
	match := func(x, e StoredEntry) bool { return sameUse(x, e) && !slices.Contains(beside, x.ID) }
	if e.Kind != "overview" {
		return w.find(e.Entry, e.Path, w.isPrivate(e.Path), match)
	}
	for i, x := range w.entries {
		if x.ID != e.ID && match(x, e) {
			return &w.entries[i]
		}
	}
	return nil
}

// putBack 將復原內容放回原本的位置，不需要變更時為 nil。原處在遺忘期間沒有改動時逐位元組還原，
// 否則以原文加在檔案結尾，不與期間的內容合併。
func (w *writer) putBack(s setAside, item StoredEntry) (*fileChange, error) {
	if _, err := fileAt(w.dataRoot, filepath.Join(w.dataRoot, item.Path)); err != nil {
		return nil, err
	}
	if j := slices.IndexFunc(w.entries, func(x StoredEntry) bool { return x.ID == item.ID }); j >= 0 {
		if x := w.entries[j]; x.Path == item.Path && x.Version() == item.Version() { // 上次復原中斷，接著完成
			return nil, nil
		}
		return nil, InvalidInput("記憶庫已有相同識別但內容不同的條目，未復原：" + w.named(w.entries[j]))
	}
	change := w.change(item.Path, func(doc *Document) error {
		if done, err := s.putInto(doc); done {
			return err
		}
		text, newline := string(doc.Bytes()), "\n"
		if strings.Contains(text, "\r\n") {
			newline = "\r\n"
		}
		gap, err := paragraphGap(text, newline)
		*doc = *ParseDocument([]byte(text + gap + s.Text))
		return err
	})
	return &change, nil
}
