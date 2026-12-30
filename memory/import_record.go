package memory

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// importRecordFile 位於 Runtime Root，是唯一的增量紀錄，只有本人可讀，不同步也不進日誌。
// 對話的主題、工作目錄與專案以原文保存，因此這個檔案外洩時它們也會外洩。其他只含雜湊、版本與數量。
const importRecordFile = "import-record.json"

// importedItem 是一個來源項目的處理進度。Seen、Excluded 與 Scope 以外的欄位只用於對話。
type importedItem struct {
	Seen     string `json:"seen,omitempty"`     // 已分類的版本，沒有保存的項目也算。對話是已分類的位置範圍，見 spans
	Indexed  string `json:"indexed,omitempty"`  // 已建索引的位置，對話檔與匯出檔各一個，見 indexedAt
	Hidden   int    `json:"hidden,omitempty"`   // 疑似含憑證而沒有提供的訊息數，不重讀時仍能告知
	Excluded bool   `json:"excluded,omitempty"` // 不論內容是否改變都不再匯入，遺忘時由此防止同源項目回來

	// 這台須有排除標記，與已復原、等下一次提交移除標記。值是當時的提交，表示屬於哪一個記憶庫，見 exclusion.go。
	Mark   []string `json:"mark,omitempty"`
	Unmark []string `json:"unmark,omitempty"`

	Open   bool     `json:"open,omitempty"`   // 上次完整判斷沒有任何遮蔽，之後也沒有讀到遮蔽。沒有時都當成可能有
	From   []string `json:"from,omitempty"`   // 提供過副本，或與未完成的核對有關的來源。沒有時表示不知道
	Source string   `json:"source,omitempty"` // 上次完整判斷時，來源內容與所有判斷依據的摘要。空字串表示還須重新核對
	Done   bool     `json:"done,omitempty"`   // 全部處理完畢，Source 相同時不需重讀

	Topic string       `json:"topic,omitempty"` // 上次有效判斷允許提供的主題，見 import_topic.go
	Basis []topicBasis `json:"basis,omitempty"` // 提供主題前須重新核對的情境
	Chat  string       `json:"chat,omitempty"`  // 平台對話識別的雜湊，用來核對它是否為隨拋對話

	Scope  []string `json:"scope,omitempty"`  // 已知的範圍限制，原生記憶與指定文件則是決定時的歸屬。只增加，使用者確認後才移除
	Lifted []string `json:"lifted,omitempty"` // 使用者在這台電腦確認移除的限制，其他設備加回時不再採用
	Notice bool     `json:"notice,omitempty"` // 既有索引加上了限制，尚未告知使用者

	Titles map[string]string `json:"titles,omitempty"` // 各筆索引由這台電腦最後寫入的固定標題，只含來源與日期。看到其他標題後就移除
	Title  string            `json:"title,omitempty"`  // 舊版紀錄的索引標題的雜湊，只用來處理舊版的索引
}

// titled 記下這筆索引的標題由這台電腦寫入，空字串表示不再屬於它。
func (i importedItem) titled(entry, title string) importedItem {
	if i.Titles[entry] == title {
		return i
	}
	if i.Titles = maps.Clone(i.Titles); i.Titles == nil {
		i.Titles = map[string]string{}
	}
	if i.Titles[entry] = title; title == "" {
		delete(i.Titles, entry)
	}
	if len(i.Titles) == 0 {
		i.Titles = nil
	}
	return i
}

func (i importedItem) same(other importedItem) bool { return reflect.DeepEqual(i, other) }

type importRecord map[string]importedItem

// readState 以 read 讀取記下限制的本機紀錄或目錄，是唯一決定「沒有紀錄」（found 為 false）與「紀錄無法讀取」的地方。
// 名稱還在而目標不見的連結是無法讀取，不是沒有，因此呼叫端不另外以 fs.ErrNotExist 判斷。
func readState[T any](path string, read func(string) (T, error)) (data T, found bool, err error) {
	data, err = read(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, gone := os.Lstat(path); errors.Is(gone, fs.ErrNotExist) {
			return data, false, nil
		}
		data, err = read(path) // 剛好在這時建立的可以讀取，失效的連結仍然失敗
	}
	return data, true, err
}

func loadImportRecord(runtimeRoot string) (importRecord, error) {
	record := importRecord{}
	data, found, err := readState(filepath.Join(runtimeRoot, importRecordFile), readRegular)
	if !found {
		return record, nil
	}
	if err == nil {
		if err = json.Unmarshal(data, &record); err == nil && record == nil {
			err = errors.New("內容是 null")
		}
	}
	if err != nil { // 不能當成沒有紀錄，否則已排除的項目會回來
		return nil, fmt.Errorf("匯入紀錄 %s 無法讀取，未匯入：%w", importRecordFile, err)
	}
	return record, nil
}

// stateFault 由測試設定，模擬寫入中斷，平時是 nil。
var stateFault func(path string, data []byte) error

// writeState 寫入這台電腦的匯入與遺忘狀態，不是記憶庫的檔案。
func writeState(path string, data []byte) error {
	if stateFault != nil {
		return stateFault(path, data)
	}
	return WriteFileAtomic(path, data)
}

// updateImportRecord 改寫紀錄，須持有記憶庫鎖。
func updateImportRecord(runtimeRoot string, change func(importRecord)) error {
	record, err := loadImportRecord(runtimeRoot)
	if err != nil {
		return err
	}
	change(record)
	for id, item := range record {
		if item.Excluded { // 不再讀取的對話不留下主題
			item.Topic, item.Basis, item.Source, item.Done = "", nil, "", false
			record[id] = item
		}
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return writeState(filepath.Join(runtimeRoot, importRecordFile), append(data, '\n'))
}

// itemRef 是命令使用的代號：條目來源的寫法，對話另加上所列內容的短碼。只指明對話時沒有版本。
var itemRef = regexp.MustCompile(`^([a-z-]+:[0-9a-f]{16})(?:@([0-9a-f]{1,16}|\d+-\d+)(?:/([0-9a-f]{16}))?)?$`)

// importRef 是條目的來源：項目識別加上當時的版本。
var importRef = regexp.MustCompile(`^([a-z-]+:[0-9a-f]{16})@([0-9a-f]{1,16}|\d+-\d+)$`)

// importedFrom 由有效、待確認與封存條目的來源找出已匯入的版本。紀錄遺失或在另一台設備時，仍能避免重複匯入。
func importedFrom(entries []StoredEntry) map[string]string {
	versions := map[string]string{}
	for _, e := range entries {
		for _, source := range e.Sources {
			if m := importRef.FindStringSubmatch(source); m != nil {
				versions[m[1]] = mergedVersions(m[1], versions[m[1]], m[2])
			}
		}
	}
	return versions
}

// chatTag 是對話項目的類型結尾，例如 codex-chat。
const chatTag = "-chat"

func isChat(id string) bool {
	tag, _, _ := strings.Cut(id, ":")
	return strings.HasSuffix(tag, chatTag)
}

// reached 表示項目的這個版本已處理。對話的版本是位置範圍，其他是內容雜湊。
func reached(id, seen, version string) bool {
	if !isChat(id) {
		return seen == version
	}
	done := parseSpans(seen)
	return !slices.ContainsFunc(parseSpans(version), func(s span) bool { return !done.covers(s) })
}

// mergedVersions 將新處理的版本加入先前的紀錄。
func mergedVersions(id, seen, version string) string {
	if !isChat(id) {
		return version
	}
	done := parseSpans(seen)
	for _, s := range parseSpans(version) {
		done = done.add(s)
	}
	return done.String()
}

// span 是對話中連續的一段位置，包含兩端。
type span struct{ from, to int64 }

func (s span) String() string { return fmt.Sprintf("%d-%d", s.from, s.to) }

// spans 依順序排列且互不相連。文字形式為「1-607,900-1200」，只有一個數字時表示從頭到該處。
// 日期條件或授權範圍可能只提供對話的一部分，因此不能只記最後的位置。
type spans []span

func parseSpans(text string) (list spans) {
	for part := range strings.SplitSeq(text, ",") {
		from, to, ranged := strings.Cut(part, "-")
		if !ranged {
			from, to = "1", from
		}
		s := span{position(from), position(to)}
		if s.from < exportStart && s.to >= exportStart { // 舊版匯出檔的位置由 1 開始
			s.from = exportStart
		}
		if s.to > 0 {
			list = list.add(s)
		}
	}
	return list
}

func (l spans) add(s span) spans {
	rest := spans{}
	for _, other := range l {
		if other.to+1 < s.from || s.to+1 < other.from {
			rest = append(rest, other)
		} else {
			s = span{min(s.from, other.from), max(s.to, other.to)}
		}
	}
	rest = append(rest, s)
	slices.SortFunc(rest, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	return rest
}

func (l spans) covers(s span) bool {
	return slices.ContainsFunc(l, func(other span) bool { return other.from <= s.from && s.to <= other.to })
}

func (l spans) String() string {
	var parts []string
	for _, s := range l {
		parts = append(parts, s.String())
	}
	return strings.Join(parts, ",")
}

func position(version string) int64 {
	pos, _ := strconv.ParseInt(version, 10, 64)
	return pos
}

// indexedAt 取得與 end 相同格式的位置，沒有時為 0。
func indexedAt(indexed string, end int64) int64 {
	for part := range strings.SplitSeq(indexed, ",") {
		if at := position(part); at >= exportStart == (end >= exportStart) {
			return at
		}
	}
	return 0
}

// withIndexed 記下 end，保留另一種格式的位置。
func withIndexed(indexed string, end int64) string {
	parts := []string{strconv.FormatInt(end, 10)}
	for part := range strings.SplitSeq(indexed, ",") {
		if at := position(part); at > 0 && at >= exportStart != (end >= exportStart) {
			parts = append(parts, part)
		}
	}
	slices.SortFunc(parts, func(a, b string) int { return cmp.Compare(position(a), position(b)) })
	return strings.Join(parts, ",")
}
