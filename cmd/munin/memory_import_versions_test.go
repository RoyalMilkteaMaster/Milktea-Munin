package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/environment"
)

// earlierRecords 是由第 8 輪（aeaecef）與第 9 輪（b9431da）的執行檔，以相同的合成來源產生的紀錄與索引，未經修改。
// 來源中的私鑰起始標記以 {PEM} 代替。紀錄中與來源位置有關的摘要與環境的名稱，由 relocate 改為測試使用的。
type earlierRecords struct {
	Cases []struct {
		Name, Item string
		Files      map[string]string
	}
	Versions map[string]struct {
		Root, Key string
		Record    map[string]map[string]any
		Index     map[string]string
	}
}

func shortHash(parts ...string) string { return fullHash(strings.Join(parts, "\n"))[:16] }

const wholeRange = "全部日期與專案"

// earlierSource 是規則版本「1」對來源內容與判斷依據的摘要，時區為 UTC，設定都是預設值。
// 這是當時算法的紀錄，不隨程式修改。它能算出存檔紀錄中的摘要，因此換了位置之後，仍是當時的程式會寫下的值。
func earlierSource(key, root string, files map[string]string, dirs []string) string {
	parts := []string{"1", shortHash(make([]string, 7)...), "0:0,"}
	var stamps []string
	for name, text := range files {
		format, _, _ := strings.Cut(name, "/")
		content := fullHash(text)
		if strings.HasSuffix(format, "-export") {
			content = shortHash(strings.TrimSuffix(strings.TrimPrefix(text, "["), "]\n"))
		}
		stamps = append(stamps, shortHash(content, shortHash(format, root+"/"+format)[:8], "", wholeRange, ""))
	}
	slices.Sort(stamps)
	parts = append(parts, stamps...)
	for _, dir := range dirs {
		parts = append(parts, dir, "")
	}
	secret, _ := hex.DecodeString(key)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(mac.Sum(nil)[:8])
}

// 去敏、主題或副本的規則改變後，上一版的紀錄都要重新核對，結果與全新匯入相同。
func TestRecordsFromEarlierVersionsAreCheckedAgain(t *testing.T) {
	original := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = original })
	var data earlierRecords
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join("..", "..", "memory", "testdata", "import-records.json"))), &data); err != nil {
		t.Fatal(err)
	}
	for version, old := range data.Versions {
		for _, update := range []string{"使用者", "Keeper"} {
			t.Run(version+"/"+update, func(t *testing.T) {
				root := filepath.ToSlash(t.TempDir())
				relocate := []string{`"environment":"wsl"`, `"environment":"` + environment.Current() + `"`}
				for _, f := range chatFormats() {
					from, to := old.Root+"/"+f.name, root+"/"+f.name
					relocate = append(relocate, shortHash(f.name, from, "", wholeRange), shortHash(f.name, to, "", wholeRange),
						`"`+shortHash(f.name, from)[:8]+`"`, `"`+shortHash(f.name, to)[:8]+`"`)
				}
				for i := range data.Cases {
					c := &data.Cases[i]
					files := map[string]string{}
					for name, text := range c.Files {
						files[name] = strings.ReplaceAll(text, "{PEM}", pemLine)
						write(t, filepath.Join(root, name), files[name])
					}
					record := old.Record[c.Item]
					var dirs []string
					for _, basis := range record["basis"].([]any) {
						if dir, ok := basis.(map[string]any)["dir"].(string); ok {
							dirs = append(dirs, dir)
						}
					}
					if earlierSource(old.Key, old.Root, files, dirs) != record["source"] || record["done"] != true {
						t.Fatalf("%s 的存檔紀錄與當時的算法不符：%v", c.Name, record)
					}
					relocate = append(relocate, record["source"].(string), earlierSource(old.Key, root, files, dirs))
				}
				prepare := func(record string) *scene {
					s := &scene{T: t, path: update, home: filepath.Dir(newMemory(t))}
					for _, f := range chatFormats() {
						allow(t, f.name, filepath.Join(root, f.name))
					}
					write(t, filepath.Join(s.home, ".munin", "import-key"), old.Key+"\n")
					write(t, filepath.Join(s.home, ".munin", "import-record.json"), record)
					return s
				}
				seen := map[string]any{} // 全新匯入只帶入已處理的進度
				for item, record := range old.Record {
					seen[item] = map[string]any{"seen": record["seen"]}
				}
				fresh := prepare(jsonLine(seen))
				munin(t, exitOK, "memory-import")
				want := map[string]result{}
				for _, c := range data.Cases {
					want[c.Name+c.Item] = fresh.stored(c.Item)
				}

				s := prepare(strings.NewReplacer(relocate...).Replace(jsonLine(old.Record)))
				for name, text := range old.Index {
					write(t, filepath.Join(s.home, "agents-memory", "history", name), text)
				}
				t.Chdir(s.home)
				if !checkJob(t, "history-index") {
					t.Error("預檢沒有發現規則已改變")
				}
				s.load(update)
				for _, c := range data.Cases {
					if got := s.stored(c.Item); fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want[c.Name+c.Item]) {
						t.Errorf("%s 與全新匯入不同：\n%+v\n全新\n%+v\n先前的紀錄 %v", c.Name, got, want[c.Name+c.Item], old.Record[c.Item])
					}
				}
				before := snapshot(t, s.home)
				if checkJob(t, "history-index") || !sameFiles(before, snapshot(t, s.home)) {
					t.Error("更新後應停止")
				}
			})
		}
	}
}

// load 執行一次匯入，不列出待分類的內容。
func (s *scene) load(update string) {
	s.Helper()
	if update != "Keeper" {
		munin(s.T, exitOK, "memory-import")
	} else if _, err := keeperJobs["history-index"].Run(s.Context()); err != nil {
		s.Fatal(err)
	}
}

var entryVersion = regexp.MustCompile(`m-[0-9a-f]{16}；版本 [0-9a-f]{64}`)

// stored 是一個對話目前的索引、主題、原文與紀錄，不含隨機的識別與累計的欄位。
func (s *scene) stored(item string) result {
	s.Helper()
	s.use(s.home)
	var records map[string]map[string]any
	if err := json.Unmarshal([]byte(readFile(s.T, filepath.Join(s.home, ".munin", "import-record.json"))), &records); err != nil {
		s.Fatal(err)
	}
	record := records[item]
	for _, name := range []string{"generic", "titles"} { // 標題的歸屬，不知道舊版寫入的索引屬於誰
		delete(record, name)
	}
	for _, name := range []string{"basis", "from"} { // 換了位置之後，依摘要排列的次序不同
		list, _ := record[name].([]any)
		slices.SortFunc(list, func(a, b any) int { return strings.Compare(jsonLine(a), jsonLine(b)) })
	}
	search := entryVersion.ReplaceAllString(munin(s.T, exitOK, "memory-search", "--deep", item), "")
	_, search, _ = strings.Cut(search, "\n\n")
	search = strings.TrimPrefix(search, "ORCA 管理的 ") // 內容相同的副本改採另一個來源時，不知道是誰寫的標題保留原本的來源名稱
	return result{places: jsonLine(record), shown: search, history: munin(s.T, exitOK, "memory-history", item)}
}
