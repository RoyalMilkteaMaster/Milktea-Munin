package memory

import (
	"bytes"
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	Items    []setAside `json:"items"`              // 第一筆是遺忘的條目，其餘是一併停用的候選、索引與進度
	Excluded []string   `json:"excluded,omitempty"` // 因這次遺忘才排除的來源項目，復原時解除
	Beside   []string   `json:"beside,omitempty"`   // 遺忘當時就已並存的同主題條目，復原時不算衝突
	MAC      string     `json:"mac"`                // 以本機金鑰計算的訊息鑑別碼，見 signed

	raw     json.RawMessage // 讀取時的原文，發現與另一批重複時用來原樣保留
	damaged json.RawMessage // 損壞的紀錄，原樣保留。ID 盡可能讀出，其他欄位為零值
}

type setAside struct {
	Path string `json:"path"`
	Text string `json:"text"` // 移出的內容，自成一筆條目。不能放回原處時直接加入檔案

	// 以下用來逐位元組放回。Rest 是移出後剩下部分的摘要，剩下的部分又有改動時不使用。
	Rest string `json:"rest"`
	At   int    `json:"at"`             // 整筆移出時，在檔案中的位置
	From string `json:"from,omitempty"` // 只移出部分時，原本所在的條目
	Cuts []cut  `json:"cuts,omitempty"` // 只移出部分時，由條目原文切除的各段
}

// same 表示與 x 是同一次移出的內容，例如中斷後重做。
func (s setAside) same(x setAside) bool {
	if s.From != "" { // 自成一筆的文字每次使用新的識別
		return s.Path == x.Path && s.From == x.From && s.Rest == x.Rest && slices.Equal(s.Cuts, x.Cuts)
	}
	return s.Path == x.Path && x.From == "" && s.Text == x.Text
}

var hashForm = regexp.MustCompile(`^[0-9a-f]{16}$`) // shortHash 的結果

// maxPlace 是記憶檔案中位置的上限（1 GiB）。紀錄的數字來自檔案，先核對範圍，之後的加減才不會溢位。
const maxPlace = 1 << 30

func placed(at int) bool { return at >= 0 && at <= maxPlace }

// sound 確認這一項是遺忘寫得出來的：造出一份原文，用遺忘時的同一段程式再移出一次，要得到相同的紀錄。
// 紀錄不含剩下的內容，只有它的摘要，所以原文以最少的內容造出。有沒有改動原處都適用。
func (s setAside) sound() bool {
	doc := ParseDocument([]byte(s.Text))
	if len(doc.sections) != 1 || doc.sections[0].entry == nil || !hashForm.MatchString(s.Rest) || !placed(s.At) ||
		slices.ContainsFunc(s.Cuts, func(c cut) bool { return !placed(c.At) }) ||
		!filepath.IsLocal(s.Path) || filepath.Clean(s.Path) != s.Path || strings.Contains(s.Path, "\x00") || !strings.EqualFold(filepath.Ext(s.Path), ".md") {
		return false
	}
	if s.From != "" {
		name := filepath.ToSlash(s.Path)
		return s.At == 0 && slices.ContainsFunc(asRead(markdown{name, name}), s.splits)
	}
	before := ""
	if s.At > 0 { // 前面有任何內容時，條目由新的一行開始
		before = "\n"
	}
	p := whole(s.entry())
	text, err := p.text()
	_, failed := p.setAside(text, ParseDocument([]byte(before+s.Text)))
	return err == nil && failed == nil && s.Cuts == nil &&
		(s.At == 0 || s.Rest != shortHash(""))
}

// asRead 是 file 中的每日摘要可能被讀到的名稱。紀錄只有實際位置，但檔案另有連結時，沒有寫明的種類與狀態可能由連結的名稱補上。
func asRead(file markdown) []markdown {
	return []markdown{file, {"daily/x.md", file.real}, {"archive/daily/x.md", file.real}}
}

var (
	// literal 還原編碼時一定會跳脫、但 JSON 允許直接寫的字元。成對的反斜線先略過，它後面的文字不是跳脫。
	literal = strings.NewReplacer(`\\`, `\\`, `\u2028`, "\u2028", `\u2029`, "\u2029")
	// shorter 是轉成小寫後反而較長的字元，見 foldTag。
	shorter = strings.NewReplacer("ⱥ", "Ⱥ", "ⱦ", "Ⱦ")
)

// shortField 是註解中一個欄位最短的合法寫法。
func shortField(name string, value any) string {
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false) // 使用者手寫時不必跳脫
	_ = encoder.Encode(map[string]any{name: value})
	return literal.Replace(strings.TrimSuffix(strings.TrimPrefix(out.String(), "{"), "}\n"))
}

// splits 表示有一份原文，以 split 移出一行與它的標記後會得到這一項。原文只有必要的欄位，
// 檔案以 file 讀到，依序試各欄位在標記之前或之後、標記是整個欄位或陣列中的一個。JSON 可以加入任意空白，
// 因此只要位置與間距不小於這份原文，就有一份位置完全相同的原文。
func (s setAside) splits(file markdown) bool {
	e := ParseDocument([]byte(s.Text)).Entries()[0]
	random, made := strings.CutPrefix(e.ID, "m-")
	if !made || !hashForm.MatchString(random) || e.ID == s.From || s.Rest == shortHash("") { // 識別一律由 NewID 產生，原條目一定留下
		return false
	}
	if len(s.Cuts) == 0 || len(s.Cuts) > 2 || e.Kind != "daily" ||
		!slices.ContainsFunc(slices.Concat(e.Scope, e.Sources), func(tag string) bool { return strings.HasPrefix(tag, scopeProject) && tag != scopeProject }) {
		return false
	}
	field, line, newline, rest := s.Cuts[len(s.Cuts)-1], "", "", ""
	mark := cutMark(field.Text)
	if len(s.Cuts) == 2 {
		line = s.Cuts[0].Text
		mark = progressMark(s.From, "- "+fieldOf("- 進度："+strings.TrimPrefix(e.Body, "- "), "進度")) // 與 derived 相同
		if strings.HasSuffix(line, "\n") {
			newline, rest = "\n", "-"
		}
	}
	if !hashForm.MatchString(mark) {
		return false
	}

	fields := []string{shortField("id", s.From)}
	place := judge(file, Entry{ID: s.From}) // 沒有寫明時由位置補上的，原文可以沒有
	if e.Kind != place.Kind {
		fields = append(fields, shortField("kind", e.Kind))
	}
	if !slices.Equal(e.Scope, place.Scope) {
		scope := e.Scope
		if last := len(scope) - 1; last > 0 && locate(file.real).Kind == "overview" && scope[last] == locate(file.real).Scope[0] {
			scope = scope[:last] // 概覽檔案的專案由位置加在最後
		}
		fields = append(fields, shortField("scope", scope))
	}
	if len(e.Sources) > 0 {
		fields = append(fields, shortField("sources", e.Sources))
	}
	if e.Status != place.Status {
		fields = append(fields, shortField("status", shorter.Replace(e.Status)))
	}
	if e.Replaces != "" {
		fields = append(fields, shortField("replaces", e.Replaces))
	}
	heading := strings.TrimSpace("## "+e.Title) + "\n" + commentStart + "{"
	comma := func(a, b string) string {
		if a == "" || b == "" {
			return a + b
		}
		return a + "," + b
	}
	try := func(fields []string, after int, open, end, own string) bool {
		var parts [2]string
		for i, field := range fields {
			parts[after>>i&1] = comma(parts[after>>i&1], field)
		}
		text := heading + parts[0]
		if open != "" {
			text = heading + comma(parts[0], open)
		}
		cuts := []cut{{len(text), field.Text}}
		if text += field.Text + end; parts[1] != "" && (end != "" || strings.HasPrefix(strings.TrimLeft(field.Text, blank), ",")) {
			text += ","
		}
		text += parts[1] + "}" + commentEnd + own + newline
		if len(s.Cuts) == 2 {
			if s.Cuts[0].At-field.At < len(text)-cuts[0].At {
				return false
			}
			cuts = append([]cut{{len(text), line}}, cuts...)
			text += line + rest
		}
		if field.At < cuts[len(cuts)-1].At {
			return false
		}
		doc := ParseDocument([]byte(text))
		if len(doc.sections) != 1 || doc.sections[0].entry == nil || doc.sections[0].entry.ID != s.From {
			return false
		}
		p, ok := StoredEntry{judge(file, *doc.sections[0].entry), s.Path}.split(mark)
		if !ok || p.left == nil || !slices.Equal(p.cuts, cuts) {
			return false
		}
		own, err := p.alone(e.ID)
		return err == nil && own == s.Text
	}
	for _, fields := range [][]string{fields, append(fields, `"":0`)} { // 有自訂欄位的摘要，沒有其他正文時也只移出一行
		for after := range 1 << len(fields) {
			for _, own := range []string{"", "\n-"} { // 前面另有一行
				if try(fields, after, "", "", own) || try(fields, after, `"progress_marks":[`, `""]`, own) || try(fields, after, `"progress_marks":[""`, "]", own) {
					return true
				}
			}
		}
	}
	return false
}

var errDamaged = errors.New("復原紀錄已損壞，無法確認放回後的內容，未變更任何資料。" + DamagedHelp)

// DamagedHelp 說明損壞的紀錄在哪裡與下一步。Runtime Root 可以另外指定，因此不寫死完整路徑。
const DamagedHelp = "可能是驗證用的 " + forgottenKeyFile + " 遺失或換過，請先找回原本的檔案放回同一目錄，紀錄就能恢復。也可能只是較舊版本寫入、目前無法讀取的格式，內容不一定已毀損。紀錄原樣保留在本機狀態目錄（預設 ~/.munin）的 " + forgottenFile + "。確定不需要其中任何復原內容時，可自行刪除該檔案"

// join 把內容接回剩下的部分 rest，並確認再移出一次會得到相同的紀錄。不符時回傳錯誤，不猜測位置。
// file 是移出時所在的檔案，條目沒有寫明的種類與狀態由此補上。
func (s setAside) join(rest string, file markdown) (*Document, error) {
	cuts := s.Cuts
	if s.From == "" {
		cuts = []cut{{s.At, s.Text}}
	}
	text := rest
	for _, c := range slices.Backward(cuts) {
		if c.At < 0 || c.At > len(text) {
			return nil, errDamaged
		}
		text = c.into(text)
	}
	doc := ParseDocument([]byte(text))
	if s.From == "" {
		again := ParseDocument([]byte(text))
		again.Remove(s.entry().ID)
		if string(again.Bytes()) != rest || !slices.ContainsFunc(doc.sections, func(x section) bool { return x.raw == s.Text }) {
			return nil, errDamaged
		}
		return doc, nil
	}
	if len(doc.sections) == 1 && doc.sections[0].entry != nil && doc.sections[0].entry.ID == s.From {
		mark := cutMark(s.Cuts[len(s.Cuts)-1].Text)
		for _, file := range asRead(file) {
			p, ok := StoredEntry{judge(file, *doc.sections[0].entry), s.Path}.split(mark)
			if _, left := markCut(rest, mark); ok && !left && p.left != nil && p.left.raw == rest && slices.Equal(p.cuts, s.Cuts) {
				if text, err := p.alone(s.entry().ID); err == nil && text == s.Text {
					return doc, nil
				}
			}
		}
	}
	return nil, errDamaged
}

// putInto 把內容放回移出時的位置，剩下的部分與移出當時不同時為否。
func (s setAside) putInto(doc *Document, file markdown) (bool, error) {
	if s.From == "" {
		if text := string(doc.Bytes()); s.Rest == shortHash(text) {
			joined, err := s.join(text, file)
			if err == nil {
				*doc = *joined
			}
			return true, err
		}
		return false, nil
	}
	for i, x := range doc.sections {
		if x.entry != nil && x.entry.ID == s.From && s.Rest == shortHash(x.raw) {
			joined, err := s.join(x.raw, file)
			if err == nil {
				doc.sections[i] = joined.sections[0]
			}
			return true, err
		}
	}
	return false, nil
}

func (s setAside) entry() StoredEntry {
	e := ParseDocument([]byte(s.Text)).Entries()[0] // 讀取時已確認
	name := filepath.ToSlash(s.Path)
	return StoredEntry{judge(markdown{name, name}, e), s.Path}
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
	data, err := os.ReadFile(filepath.Join(runtimeRoot, forgottenKeyFile))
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
	return s.From != "" || e.Status == "pending" && e.Replaces != "" || e.Kind == "history" && len(sourceItems(e)) > 0 || e.Kind == "daily" && e.emptied()
}

// emptied 表示依序移出每個標記所指的一行後，整筆都會移出。
func (e StoredEntry) emptied() bool {
	for _, mark := range e.Progress {
		if p, ok := e.split(mark); ok && p.left == nil {
			return true
		} else if ok {
			e.Entry = *p.left
		}
	}
	return false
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
	var known struct{ ID string }
	_ = json.Unmarshal(data, &known)
	return forgotten{ID: known.ID, damaged: data}
}

// check 在遺忘變更任何資料以前，確認紀錄能通過讀取時的驗證，並由移出後的 docs 重建出原本的檔案 before。
func (f forgotten) check(dataRoot string, docs map[string]*Document, before map[string]string) error {
	data, err := json.Marshal(f.signed(nil)) // 只檢查內容，還不保存
	if err != nil {
		return err
	}
	again := readForgotten(data, nil)
	ok := again.damaged == nil
	for _, s := range slices.Backward(again.Items) {
		file, wrong := fileAt(dataRoot, filepath.Join(dataRoot, s.Path))
		done, err := s.putInto(docs[s.Path], file)
		ok = ok && done && err == nil && wrong == nil
	}
	for path, text := range before {
		ok = ok && string(docs[path].Bytes()) == text
	}
	if !ok {
		return InvalidInput("這筆或一併停用的內容，寫法無法保證復原後相同，未變更。請先整理條目註解，或查看範圍後徹底刪除：munin memory-purge --id " + f.ID)
	}
	return nil
}

func (f forgotten) until() time.Time { return f.At.Add(RecoveryPeriod) }

// alone 表示這一次只含單獨的一筆，與其他遺忘無關。另一批損壞時，只有這種能確定可以復原。
func (f forgotten) alone() bool {
	e := f.Items[0].entry()
	return len(f.Items) == 1 && len(f.Excluded) == 0 && e.Kind != "history" && e.Replaces == "" && len(e.Progress) == 0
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
			p, ok := derived(from, e)
			return ok && from.Kind != "history" && (p.left == nil || p.Body != "") // 只剩失效的標記時不含那筆內容
		})
	})
}

// loadForgotten 只回傳期限內的內容，changed 表示檔案中還有期滿的內容。
func loadForgotten(runtimeRoot string, now time.Time) (list []forgotten, changed bool, err error) {
	data, err := os.ReadFile(filepath.Join(runtimeRoot, forgottenFile))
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
		return nil, false, fmt.Errorf("復原內容無法讀取，未變更：%w。%s", err, DamagedHelp)
	}
	key, _, err := recoveryKey(runtimeRoot)
	if err != nil {
		return nil, false, err
	}
	copies := map[string]int{}
	for _, batch := range batches {
		f := readForgotten(batch, key)
		if f.expired(now) {
			changed = true
			continue
		}
		if f.damaged == nil {
			copies[f.MAC]++
		}
		list = append(list, f)
	}
	for i, f := range list {
		if copies[f.MAC] > 1 { // 同一次遺忘不會有兩份
			list[i] = forgotten{ID: f.ID, damaged: f.raw}
		}
	}
	return list, changed, nil
}

func saveKey(runtimeRoot string, key []byte) error {
	return WriteFileAtomic(filepath.Join(runtimeRoot, forgottenKeyFile), []byte(hex.EncodeToString(key)+"\n"))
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
	err := WriteFileAtomic(path, slices.Concat([]byte("["), bytes.Join(batches, []byte(",")), []byte("]\n")))
	if err != nil && fresh {
		_ = removeFile(filepath.Join(runtimeRoot, forgottenKeyFile))
	}
	return err
}

// RemoveExpired 移除期滿的復原內容，沒有時不取得鎖也不寫入。
func RemoveExpired(runtimeRoot string, now time.Time) error {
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

// exclude 設定或解除來源項目的排除，回傳實際改變的項目。紀錄只有項目識別，須持有記憶庫鎖。
func exclude(runtimeRoot string, items []string, on bool) (changed []string, err error) {
	if len(items) == 0 {
		return nil, nil
	}
	return changed, updateImportRecord(runtimeRoot, func(record importRecord) {
		for _, id := range items {
			item := record[id]
			if item.Excluded == on {
				continue
			}
			item.Excluded = on
			changed = append(changed, id)
			if record[id] = item; item == (importedItem{}) {
				delete(record, id) // 留下空紀錄會被當成有新內容
			}
		}
	})
}

// ForgetResult 只描述實際發生的事。
type ForgetResult struct {
	Archived *WriteResult // 依設定改為封存時的結果，其他欄位為零值

	Entry      StoredEntry
	Until      time.Time // 可復原的期限
	Waits      string    // 衍生自仍在遺忘中的另一筆，須先復原它
	Partly     bool      // 一併停用的內容有些也來自仍在遺忘中的另一筆，到那一筆復原時才放回
	Proposals  int       // 一併停用的待確認內容
	Indexes    int       // 一併停用的歷史索引
	Dailies    int       // 一併停用相同進度的每日摘要
	Sources    int       // 不再匯入的來源項目
	Restricted bool      // 有相關內容因授權而沒有處理
	Remaining
	Remote RemoteState
}

// Remaining 是沒有變更、仍可能含相同資訊的內容。
type Remaining struct {
	Entries []StoredEntry
	Files   []string // 手寫內容與記憶庫內的其他檔案

	fileVersions []string // Files 的路徑與內容摘要，供確認代碼使用
}

// Forget 依設定遺忘或封存一筆條目，action 為空字串時採用 forget_action。
// 遺忘會移出正文與衍生內容，隔離到期限為止，並排除同一來源項目。它不永久移除任何內容，無法復原的內容只能徹底刪除。
func Forget(r LifecycleRequest, action string) (*ForgetResult, error) {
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
	docs, before := map[string]*Document{}, map[string]string{} // 依序試算移出後的檔案，記下放回的位置
	for _, p := range pieces {
		text, err := p.text()
		if err != nil { // 先於紅燈的確認，那項確認不包含永久移除
			return nil, &NeedsConfirmation{"這筆或一併停用的內容含明確的憑證，或手動改動後不符合條目格式，遺忘後無法復原，未變更。請使用者修正檔案後再遺忘，或查看範圍後徹底刪除：munin memory-purge --id " + e.ID}
		}
		if docs[p.Path] == nil {
			data, err := os.ReadFile(filepath.Join(w.dataRoot, p.Path))
			if err != nil {
				return nil, err
			}
			docs[p.Path], before[p.Path] = ParseDocument(data), string(data)
		}
		item, err := p.setAside(text, docs[p.Path])
		if err != nil {
			return nil, err
		}
		f.Items = append(f.Items, item)
	}
	if err := f.check(w.dataRoot, docs, before); err != nil {
		return nil, err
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
	stored, err := os.ReadFile(record)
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
	sources := itemsOf(contents(pieces))
	// 有損壞的紀錄時，只接受確定能復原的一筆。沒有任何紀錄與金鑰相符時，也不能確認金鑰是不是原本那一把，以它保存會讓兩邊無法同時復原。
	damaged := func(f forgotten) bool { return f.damaged != nil }
	if slices.ContainsFunc(old, damaged) && (!f.alone() || len(sources) > 0 || !slices.ContainsFunc(old, func(f forgotten) bool { return !damaged(f) })) {
		return nil, errors.New("隔離中有無法確認的復原紀錄，現在遺忘不能保證之後可以復原，未變更任何資料。請先處理那些紀錄再遺忘。" + DamagedHelp)
	}
	added, err := exclude(r.RuntimeRoot, sources, true)
	if err != nil {
		return nil, err
	}
	f.Excluded = mergeSources(f.Excluded, added...)
	if err := saveForgotten(r.RuntimeRoot, append(list, f)); err != nil {
		_, undone := exclude(r.RuntimeRoot, added, false)
		return nil, errors.Join(err, undone)
	}
	if _, err := w.rewrite(takeOuts(pieces)); err != nil {
		if errors.Is(err, errHalfway) { // 移出的部分只剩復原紀錄中的這一份
			return nil, fmt.Errorf("%w。復原內容已保留，問題排除後可放回：munin memory-restore --id %s", err, f.ID)
		}
		// 原樣放回紀錄檔，原本沒有時移除。金鑰只移除這次新產生的。
		var undone error
		if stored != nil {
			undone = WriteFileAtomic(record, stored)
		} else {
			undone = removeFile(record)
		}
		if undone == nil && fresh {
			undone = removeFile(filepath.Join(r.RuntimeRoot, forgottenKeyFile))
		}
		_, included := exclude(r.RuntimeRoot, added, false)
		return nil, errors.Join(err, undone, included)
	}
	w.reload()
	var waits string
	if j := holder(list, f.ID, f.Items[0].entry()); j >= 0 {
		waits = w.named(list[j].Items[0].entry())
	}
	partly := slices.ContainsFunc(f.entries()[1:], func(e StoredEntry) bool { return holder(list, f.ID, e) >= 0 })
	result := &ForgetResult{Entry: pieces[0].StoredEntry, Until: f.until(), Waits: waits, Partly: partly, Restricted: restricted, Sources: len(sources),
		Remaining: w.remaining(pieces, pieces), Remote: w.remote(pieces[0].Path, true)}
	for _, p := range pieces[1:] {
		switch {
		case p.left != nil: // 摘要或它的更正仍在使用，只停用其中的進度
			if p.Body != "" {
				result.Dailies++
			}
		case p.Kind == "history":
			result.Indexes++
		case p.Status == "pending":
			result.Proposals++
		default:
			result.Dailies++
		}
	}
	return result, nil
}

// setAside 將 p 移出 doc，並記下逐位元組放回所需的位置。
func (p piece) setAside(text string, doc *Document) (setAside, error) {
	s := setAside{Path: p.Path, Text: text, Cuts: p.cuts}
	for _, section := range doc.sections {
		if section.entry != nil && section.entry.ID == p.ID {
			break
		}
		s.At += len(section.raw)
	}
	if err := p.takeOut(doc); err != nil {
		return s, err
	}
	rest := string(doc.Bytes())
	if p.left != nil {
		s.At, s.From, rest = 0, p.ID, p.left.raw
	}
	s.Rest = shortHash(rest) // 能不能據以放回，由 check 確認
	return s, nil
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
	key := func(s setAside) string { return cmp.Or(s.From, s.entry().ID) }
	for _, s := range old.Items {
		i := slices.IndexFunc(f.Items, func(x setAside) bool { return key(x) == key(s) })
		if i < 0 || !s.same(f.Items[i]) { // 併入這次沒有的項目會延長它的期限
			return false
		}
	}
	f.Excluded = old.Excluded
	return true
}

// withDerived 是 e 與記憶庫中由它衍生的內容，e 為第一筆。restricted 表示有些因授權而不能處理。
func (w *writer) withDerived(e StoredEntry) (pieces []piece, restricted bool) {
	found := related([]StoredEntry{e}, w.entries, func(i int) bool {
		other := w.entries[i]
		denied := w.checkWrite(other.Path, other.Entry, &other) != nil
		restricted = restricted || denied
		return !denied
	})
	pieces = []piece{whole(e)}
	for _, i := range slices.Sorted(maps.Keys(found)) {
		pieces = append(pieces, found[i])
	}
	return pieces, restricted
}

// unique 確認一併處理的條目識別不重複。使用者複製整筆時分不出哪一份才是，須先整理。
func (w *writer) unique(pieces []piece) error {
	for _, p := range pieces {
		if _, err := w.visibleByID(p.ID); err != nil {
			return err
		}
	}
	return nil
}

// reload 在寫入完成後重新讀取，之後輸出的版本才是改寫後的。內容已保存，讀取失敗不算失敗。
func (w *writer) reload() {
	if entries, _, err := loadEntries(w.dataRoot); err == nil {
		w.entries = entries
	}
}

// rewriting 是對一個檔案的改寫。
type rewriting struct {
	path   string
	change func(*Document) error
}

func takeOuts(pieces []piece) (changes []rewriting) {
	for _, p := range pieces {
		changes = append(changes, rewriting{p.Path, p.takeOut})
	}
	return changes
}

// errHalfway 表示寫入失敗後，已改寫的檔案也無法還原。
var errHalfway = errors.New("已改寫的檔案無法還原")

// rewrite 先算出所有檔案改寫後的內容，全部成功才開始寫入，寫入失敗時還原已改寫的部分，還原也失敗時為 errHalfway。
// 回傳還原全部檔案的動作。
func (w *writer) rewrite(changes []rewriting) (undo func() error, err error) {
	type file struct {
		path, before string
		doc          *Document
	}
	var files []file
	for _, c := range changes {
		i := slices.IndexFunc(files, func(f file) bool { return f.path == c.path })
		if i < 0 {
			data, err := os.ReadFile(filepath.Join(w.dataRoot, c.path))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			i, files = len(files), append(files, file{c.path, string(data), ParseDocument(data)})
		}
		if err := c.change(files[i].doc); err != nil {
			return nil, err
		}
	}
	replace := func(path, from string, to *Document) error {
		_, err := w.edit(path, func(doc *Document) error {
			if string(doc.Bytes()) != from {
				return ErrVersionChanged
			}
			*doc = *to
			return nil
		}, "")
		return err
	}
	written := 0
	undo = func() (err error) {
		for _, f := range files[:written] {
			err = errors.Join(err, replace(f.path, string(f.doc.Bytes()), ParseDocument([]byte(f.before))))
		}
		return err
	}
	for _, f := range files {
		if err := replace(f.path, f.before, f.doc); err != nil {
			if data, _ := os.ReadFile(filepath.Join(w.dataRoot, f.path)); string(data) == string(f.doc.Bytes()) { // 已寫入，之後才失敗
				written++
			}
			if undone := undo(); undone != nil {
				err = errors.Join(err, errHalfway, undone)
			}
			return nil, err
		}
		written++
	}
	return undo, nil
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

func alikeTo(pieces []piece) (a alike) {
	a.entries = contents(pieces)
	a.sources = itemsOf(a.entries)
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

// file 比對手寫內容與其他檔案，它們沒有來源，因此也比對標題。
func (a alike) file(text string) bool { return saysAny(text, a.texts) || saysAny(text, a.titles) }

// remaining 列出處理 pieces 之後，記憶庫中仍可能含相同資訊的內容。current 是 pieces 中位於記憶庫的部分。
// 只列出目前對話可讀的部分，是否處理由使用者決定。
func (w *writer) remaining(pieces, current []piece) (r Remaining) {
	like := alikeTo(pieces)
	for _, e := range w.entries {
		kept := e
		if i := slices.IndexFunc(current, func(p piece) bool { return p.ID == e.ID }); i >= 0 {
			if current[i].left == nil {
				continue
			}
			kept.Entry = *current[i].left
		}
		if w.canRead(e) && like.entry(kept) {
			r.Entries = append(r.Entries, e)
		}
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
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		text := string(data)
		if strings.EqualFold(filepath.Ext(path), ".md") { // 條目已在上面比對
			text = ""
			for _, s := range ParseDocument(data).sections {
				if s.entry == nil {
					text += s.raw
				}
			}
		}
		if like.file(text) {
			r.Files = append(r.Files, rel)
			r.fileVersions = append(r.fileVersions, rel+" "+shortHash(text))
		}
		return nil
	})
	return r
}

// Recoverable 是期限內可復原的一筆。
type Recoverable struct {
	StoredEntry
	Until   time.Time
	Blocked bool // 因為另有損壞的紀錄，目前不能復原
	Waits   bool // 衍生自仍在遺忘中的另一筆，須先復原它
}

// Recoverables 列出目前對話可讀的復原內容，不變更任何資料。Blocked 與 Waits 和 Restore 的判定相同。damaged 是紀錄已損壞、無法列出與復原的次數。
func Recoverables(runtimeRoot string, c Context, now time.Time) (found []Recoverable, damaged int, err error) {
	if _, _, err := openLibrary(runtimeRoot); err != nil {
		return nil, 0, err
	}
	access, err := OpenAccess(runtimeRoot, inProject(runtimeRoot, c))
	if err != nil {
		return nil, 0, err
	}
	if err := access.Check(Read, Resource{}); err != nil {
		return nil, 0, err
	}
	list, _, err := loadForgotten(runtimeRoot, now)
	for _, f := range list {
		if f.damaged != nil {
			damaged++
		}
	}
	for _, f := range list {
		if f.damaged != nil {
			continue
		}
		if e := f.Items[0].entry(); access.Check(Read, Resource{Path: e.Path, Scope: e.Scope}) == nil {
			blocked := damaged > 0 && (!f.alone() || list[latest(list, f.ID)].damaged != nil)
			found = append(found, Recoverable{e, f.until(), blocked, holder(list, f.ID, e) >= 0})
		}
	}
	return found, damaged, err
}

// Restore 將期限內遺忘的內容放回原本的位置，並解除因此設定的來源排除。Seen 不使用。
func Restore(r LifecycleRequest) (*WriteResult, error) {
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
	}
	if j := holder(rest, r.ID, e); j >= 0 {
		return nil, InvalidInput("這筆衍生自仍在遺忘中的" + w.named(rest[j].Items[0].entry()) + "，放回會讓那筆內容重新出現，未變更。請先復原那一筆")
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
		return nil, sameTopicError(*other)
	}

	// 衍生內容若也來自另一筆仍在遺忘中的內容，連同來源排除改由那一筆持有。
	result := &WriteResult{State: Saved}
	var changes []rewriting
	for _, s := range f.Items {
		item := s.entry()
		if j := holder(rest, r.ID, item); j >= 0 {
			switch i := slices.IndexFunc(rest[j].Items, func(x setAside) bool { return x.entry().ID == item.ID }); {
			case i < 0:
				rest[j].Items = append(slices.Clone(rest[j].Items), s)
			case !s.same(rest[j].Items[i]): // 另一個版本，留在自己的一次遺忘中
				rest = append(rest, forgotten{ID: item.ID, At: f.At, Items: []setAside{s}})
			}
			result.Notes = []string{"相關的索引或摘要也來自另一筆仍在遺忘中的內容，到那一筆也復原時才放回"}
			continue
		}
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
	undo, err := w.rewrite(changes)
	if err != nil {
		return nil, err
	}
	released, err := exclude(r.RuntimeRoot, excluded, false)
	if err == nil {
		if err = saveForgotten(r.RuntimeRoot, rest); err != nil {
			_, undone := exclude(r.RuntimeRoot, released, true)
			err = errors.Join(err, undone)
		}
	}
	if err != nil {
		return nil, errors.Join(err, undo())
	}
	w.reload()
	result.Current, result.Remote = &e, w.remote(e.Path, true)
	if current, err := w.byID(e.ID); err == nil {
		result.Current = current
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
// 否則以原文自成一筆加在檔案結尾，不與期間的內容合併。
func (w *writer) putBack(s setAside, item StoredEntry) (*rewriting, error) {
	file, err := fileAt(w.dataRoot, filepath.Join(w.dataRoot, item.Path))
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(w.entries, func(x StoredEntry) bool { return s.From != "" && x.ID == s.From }); i >= 0 {
		from := w.entries[i]
		if s.Rest == shortHash(from.raw) {
			if err := w.checkWrite(from.Path, from.Entry, &from); err != nil {
				return nil, err
			}
			return &rewriting{from.Path, func(doc *Document) error {
				if done, err := s.putInto(doc, file); done {
					return err
				}
				return ErrVersionChanged
			}}, nil
		}
		if p, ok := from.split(progressMark(from.ID, item.Body)); ok && p.Body == item.Body { // 已經放回，例如上次復原中斷
			return nil, nil
		}
	}
	if s.From != "" && item.Body == "" { // 只有失效的標記，摘要又有改動時沒有要放回的內容
		return nil, nil
	}
	if s.From != "" { // 由 Munin 另成一筆的文字。整筆移出的維持原文
		item.Replaces = "" // 只有一行，不能再用來取代整筆摘要
		text, err := item.markdown()
		if err != nil {
			return nil, err
		}
		item.raw = text + "\n"
	}
	if j := slices.IndexFunc(w.entries, func(x StoredEntry) bool { return x.ID == item.ID }); j >= 0 {
		if x := w.entries[j]; x.Path == item.Path && x.Version() == item.Version() { // 上次復原中斷，接著完成
			return nil, nil
		}
		return nil, InvalidInput("記憶庫已有相同識別但內容不同的條目，未復原：" + w.named(w.entries[j]))
	}
	return &rewriting{item.Path, func(doc *Document) error {
		if s.From == "" {
			if done, err := s.putInto(doc, file); done {
				return err
			}
		}
		text, own, newline := string(doc.Bytes()), item.raw, "\n"
		if strings.Contains(text, "\r\n") {
			newline = "\r\n"
		}
		if s.From != "" { // 換行與檔案一致
			own = strings.ReplaceAll(own, "\n", newline)
		}
		gap, err := blankLine(text, newline)
		*doc = *ParseDocument([]byte(text + gap + own))
		return err
	}}, nil
}
