package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// importRecordFile 位於 Runtime Root，是唯一的增量紀錄。只含來源項目的雜湊與版本，不含原文、標題與路徑。
const importRecordFile = "import-record.json"

// importedItem 是一個來源項目的處理進度。
type importedItem struct {
	Seen     string `json:"seen,omitempty"`     // 已分類到的版本，沒有保存的項目也算
	Indexed  string `json:"indexed,omitempty"`  // 對話已建索引的版本
	Stamp    string `json:"stamp,omitempty"`    // 對話檔案與相關設定的摘要，相同時不需重讀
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
		err = json.Unmarshal(data, &record)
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
var importRef = regexp.MustCompile(`^([a-z-]+:[0-9a-f]{16})@([0-9a-f]{1,16})$`)

// importedFrom 由有效、待確認與封存條目的來源找出已匯入的版本。紀錄遺失或在另一台設備時，仍能避免重複匯入。
func importedFrom(entries []StoredEntry) map[string]string {
	versions := map[string]string{}
	for _, e := range entries {
		for _, source := range e.Sources {
			if m := importRef.FindStringSubmatch(source); m != nil && (!isChat(m[1]) || !reached(m[1], versions[m[1]], m[2])) {
				versions[m[1]] = m[2]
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

// reached 表示項目已處理到 version。對話的版本是遞增的位置，其他是內容雜湊。
func reached(id, seen, version string) bool {
	if !isChat(id) {
		return seen == version
	}
	return position(seen) >= position(version)
}

func position(version string) int64 {
	pos, _ := strconv.ParseInt(version, 10, 64)
	return pos
}
