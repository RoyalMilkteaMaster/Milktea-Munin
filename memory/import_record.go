package memory

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// importRecordFile 位於 Runtime Root，是唯一的增量紀錄。只含來源項目的雜湊與版本，不含原文、標題與路徑。
const importRecordFile = "import-record.json"

// importedItem 是一個來源項目的處理進度。
type importedItem struct {
	Seen     string `json:"seen,omitempty"`     // 已分類的版本，沒有保存的項目也算。對話是已分類的位置範圍，見 spans
	Indexed  string `json:"indexed,omitempty"`  // 對話已建索引的版本
	Stamp    string `json:"stamp,omitempty"`    // 對話各份副本的內容與相關設定的摘要，相同時不需重讀
	Hidden   int    `json:"hidden,omitempty"`   // 對話中疑似含憑證而沒有提供的訊息數，不重讀時仍能告知
	Masked   bool   `json:"masked,omitempty"`   // 對話有內容被遮蔽，索引標題只能由程式產生
	Title    string `json:"title,omitempty"`    // 程式產生的索引標題的雜湊，不同時表示使用者修改過
	Excluded bool   `json:"excluded,omitempty"` // 不論內容是否改變都不再匯入，遺忘時由此防止同源項目回來
}

type importRecord map[string]importedItem

func loadImportRecord(runtimeRoot string) (importRecord, error) {
	record := importRecord{}
	data, err := os.ReadFile(filepath.Join(runtimeRoot, importRecordFile))
	if errors.Is(err, fs.ErrNotExist) {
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

// updateImportRecord 改寫紀錄，須持有記憶庫鎖。
func updateImportRecord(runtimeRoot string, change func(importRecord)) error {
	record, err := loadImportRecord(runtimeRoot)
	if err != nil {
		return err
	}
	change(record)
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(runtimeRoot, importRecordFile), append(data, '\n'))
}

// importRef 是條目來源與命令使用的代號：項目識別加上當時的版本。
var importRef = regexp.MustCompile(`^([a-z-]+:[0-9a-f]{16})@([0-9a-f]{1,16}|\d+-\d+)$`)

// importedFrom 由有效、待確認與封存條目的來源找出已匯入的版本。紀錄遺失或在另一台設備時，仍能避免重複匯入。
func importedFrom(entries []StoredEntry) map[string]string {
	versions := map[string]string{}
	for _, e := range entries {
		for _, source := range e.Sources {
			if m := importRef.FindStringSubmatch(source); m != nil {
				versions[m[1]] = merged(m[1], versions[m[1]], m[2])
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

// merged 將新處理的版本加入先前的紀錄。
func merged(id, seen, version string) string {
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
		if s := (span{position(from), position(to)}); s.to > 0 {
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
