package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"milktea-munin/memory"
)

// 同一個來源內的副本，任意改變檔名、路徑、列舉順序或互換內容之後，預檢、直接執行、強制重算與全新設備的結果都相同。
// 預期的結果由 model 依文件推算，只有一種。

// evenLong 的兩份最後一則都是長訊息，位元組數與位置相同，只有保存時分成的段數不同。
const evenLong = "長訊息的段數不同"

// variants 是另一份副本與原本的差異。
var variants = []struct {
	name   string
	change func(s *scene, c *talk)
}{
	{"相同", func(*scene, *talk) {}},
	{"只差結尾的私鑰標記", func(_ *scene, c *talk) { c.head, c.at = !c.head, len(c.messages) }},
	{"標記的位置不同", func(s *scene, c *talk) { c.head, c.at = true, s.IntN(len(c.messages)) }},
	{"較短", func(s *scene, c *talk) { c.messages = c.messages[:1+s.IntN(len(c.messages)-1)] }},
	{"較短而且結尾有標記", func(s *scene, c *talk) {
		c.messages = c.messages[:1+s.IntN(len(c.messages)-1)]
		c.head, c.at = true, len(c.messages)
	}},
	{"內容不同", func(s *scene, c *talk) {
		m := &c.messages[s.IntN(len(c.messages))]
		m.text = tokenPattern.ReplaceAllString(m.text, s.token())
	}},
	{"長度不同", func(s *scene, c *talk) { m := &c.messages[s.IntN(len(c.messages))]; m.text = "改寫後 " + m.text }},
	{"最後一則較長", func(s *scene, c *talk) {
		if m := &c.messages[len(c.messages)-1]; !m.ask {
			m.text = "已寫完 " + s.token() + "\n補充說明"
		}
	}},
	{evenLong, func(_ *scene, c *talk) {
		m := &c.messages[len(c.messages)-1]
		m.text = strings.ReplaceAll(m.text, " "+strings.Repeat("x", 2100), " "+strings.Repeat("花", 700))
	}},
	{"標題不同", func(s *scene, c *talk) { c.titles = []string{"改名 " + s.token()} }},
	{"標題提到標示詞", func(s *scene, c *talk) { c.titles = []string{sensitive + s.token()} }},
	{"一則的第二行有標記", func(s *scene, c *talk) {
		if m := &c.messages[s.IntN(len(c.messages))]; !m.ask && !m.mark {
			m.text, m.mark = m.text+"\n"+pemLine, true
		}
	}},
}

// newScene 準備一個已授權兩個來源的環境，另有一個全新的記憶庫供比較。
func newScene(t *testing.T, f chatFormat, rng *rand.Rand, seed uint64, path string, full bool) *scene {
	s := &scene{T: t, world: &world{Rand: rng}, format: f, seed: seed, path: path, full: full, seen: map[string]int{}, applied: map[string]int{}, triples: map[string]bool{}}
	sources := t.TempDir()
	s.roots = [2]string{filepath.Join(sources, "one"), filepath.Join(sources, "two")}
	for _, root := range s.roots {
		f.put(t, root, nil)
	}
	prepare := func() string {
		home := filepath.Dir(newMemory(t))
		if full {
			prefer(t, "history_import=full")
		}
		return home
	}
	s.fresh = prepare()
	s.pristine = snapshot(t, s.fresh)
	s.home = prepare()
	t.Chdir(s.home)
	s.allow(false)
	return s
}

// place 將副本依序放在第一個來源的這些位置。匯出檔也可以全部在同一個檔案。
func (s *scene) place(names []string, copies []talk, together bool) {
	s.Helper()
	s.format.put(s.T, s.roots[0], nil)
	var objects []string
	for i, c := range copies {
		c.folder, c.file = names[i], names[i]
		text := s.format.render(c, c.times())
		if together {
			objects = append(objects, strings.TrimSuffix(strings.TrimPrefix(text, "["), "]\n"))
			continue
		}
		write(s.T, s.format.path(s.roots[0], c), text)
	}
	if together {
		write(s.T, filepath.Join(s.roots[0], "conversations.json"), "["+strings.Join(objects, ",")+"]\n")
	}
}

// agrees 確認目前的結果與全新的記憶庫、以及文件的規則相同，回傳與位置無關的部分。
func (s *scene) agrees(out string, copies []talk) result {
	s.Helper()
	fresh, got := s.newly(), s.result(filepath.Join(s.home, "agents-memory"), out)
	if out == "" { // Keeper 不列出內容
		fresh.offered = ""
	}
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", fresh) {
		s.broken("P2", "與全新的記憶庫不同：\n目前\n%+v\n全新\n%+v", got, fresh)
	}
	want := model(s.format, copies...)
	var record map[string]struct{ Topic string }
	if err := json.Unmarshal([]byte(readFile(s.T, filepath.Join(s.home, ".munin", "import-record.json"))), &record); err != nil {
		s.Fatal(err)
	}
	topic := tokenPattern.FindString(record[s.itemID()].Topic)
	if topic != want.topic || tokenPattern.FindString(got.shown) != want.topic || !slices.Equal(tokenPattern.FindAllString(got.history, -1), want.shown) || len(got.entries) != 1 || !strings.Contains(got.entries[0], want.period) {
		s.broken("P1、P2", "依文件應為 %+v，實際的主題是 %q\n%+v", want, topic, got)
	}
	got.offered, got.places = "", "" // 前者在處理後改變，後者含檔案的位置
	return got
}

func TestCopiesInAnyOrderGiveTheSameResult(t *testing.T) {
	seed := seedOf(t)
	for n, f := range chatFormats() {
		for k, path := range []string{"使用者", "Keeper"} {
			t.Run(f.name+"/"+path, func(t *testing.T) {
				s := newScene(t, f, rand.New(rand.NewPCG(seed, uint64(2*n+k))), seed, path, n%2 == 1 && path == "使用者")
				for i, v := range variants {
					s.now = talk{id: conversation(s.IntN(1e9)), folder: "x", messages: []spoken{s.say(false), s.say(false), s.say(false)}}
					if s.now.messages[0].user = true; s.chance() { // 最後一則或中間提到標示詞
						s.now.messages = slices.Insert(s.now.messages, 1+s.IntN(3), s.say(true))
					}
					if f.titles && s.chance() {
						s.now.titles = []string{"討論 " + s.token()}
					}
					if v.name == evenLong {
						s.now.messages[len(s.now.messages)-1].text += " " + strings.Repeat("x", 2100)
					}
					copies := []talk{s.now}
					kinds := []string{v.name}
					for more := s.IntN(3); more > 0; more-- {
						kinds = append(kinds, variants[s.IntN(len(variants))].name)
					}
					for _, kind := range kinds {
						for _, v := range variants {
							if v.name == kind && (f.titles || !strings.Contains(kind, "標題")) {
								c := s.now.clone()
								v.change(s, &c)
								copies = append(copies, c)
							}
						}
					}
					var names []string
					rename := func() {
						names = nil
						for range copies {
							names = append(names, "."+s.token())
						}
					}
					rename()
					var before result
					for step, name := range []string{"第一次", "互換內容", "改變檔名", "改變次序與檔名"} {
						switch step {
						case 1:
							slices.Reverse(copies)
						case 2:
							rename()
						case 3:
							rename()
							s.Shuffle(len(copies), func(i, j int) { copies[i], copies[j] = copies[j], copies[i] })
						}
						s.steps = []string{fmt.Sprintf("副本 %v，%s：%v %+v", kinds, name, names, copies)}
						s.place(names, copies, strings.HasSuffix(f.name, "-export") && i%2 == 0)
						out, _ := s.check(path)
						got := s.agrees(out, copies)
						if step > 0 && fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", before) {
							s.broken("次序不變", "%s之後結果不同：\n%+v\n%+v", name, before, got)
						}
						before = got
						if m := regexp.MustCompile(regexp.QuoteMeta(s.itemID()) + `@\S+`).FindString(out); m != "" && s.chance() { // 處理過的部分也不受次序影響
							apply(t, exitOK, []string{m}, "--skip")
						}
					}
				}
			})
		}
	}
}

// B12：標題屬於個別的索引條目。同一個對話在兩台設備各有自己的索引，程式只改寫自己最後寫過、之後沒有看到其他標題的那一筆。

// titleDevice 是一台離線工作的設備，有自己的來源與記憶庫。
type titleDevice struct {
	*scene
	talk []said
	mine map[string]string // 各筆索引最後由這台設備寫入的標題，看到其他標題後就不再屬於它
	user map[string]bool   // 目前的標題由使用者寫成
}

// indexes 是這台設備的記憶庫中，每一筆索引與所在的檔案。
func (d *titleDevice) indexes() (entries map[string]memory.Entry, files map[string]string) {
	entries, files = map[string]memory.Entry{}, map[string]string{}
	paths, _ := filepath.Glob(filepath.Join(d.home, "agents-memory", "history", "*.md"))
	for _, path := range paths {
		for _, e := range memory.ParseDocument([]byte(readFile(d.T, path))).Entries() {
			entries[e.ID], files[e.ID] = e, filepath.Base(path)
		}
	}
	return entries, files
}

func (d *titleDevice) put(file string, e memory.Entry) {
	d.Helper()
	path := filepath.Join(d.home, "agents-memory", "history", file)
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		d.Fatal(err)
	}
	doc := memory.ParseDocument(data)
	if err := doc.Put(e); err != nil {
		d.Fatal(err)
	}
	write(d.T, path, string(doc.Bytes()))
}

func titleOf(e memory.Entry) string {
	_, day, _ := strings.Cut(e.Body, "- 期間：")
	day, _, _ = strings.Cut(day, " ")
	return "Claude Code 對話 " + day
}

func (d *titleDevice) load(update string) {
	d.Helper()
	d.use(d.home)
	defer d.use(d.fresh)
	write(d.T, d.format.path(d.roots[0], d.now), claudeLines("", d.talk...))
	before, _ := d.indexes()
	d.check(update)
	after, _ := d.indexes()
	for id, e := range after {
		old, existed := before[id]
		switch {
		case !existed || old.Title == "":
			if e.Title != titleOf(e) {
				d.broken("逐筆歸屬", "%s 沒有標題時應為 %q：%q", id, titleOf(e), e.Title)
			}
		case old.Title != d.mine[id]:
			if e.Title != old.Title {
				d.broken("逐筆歸屬", "%s 的標題 %q 不是這台設備寫的（使用者 %v），變成 %q", id, old.Title, d.user[id], e.Title)
			}
			delete(d.mine, id)
		case e.Title != titleOf(e) && (e.Title != old.Title || e.Body != old.Body): // 對話沒有改變時不重讀，整筆都不更新
			d.broken("逐筆歸屬", "%s 的標題由這台設備寫入，應隨來源更新為 %q：%q", id, titleOf(e), e.Title)
		}
		if !existed || old.Title != e.Title {
			d.mine[id], d.user[id] = e.Title, false
		}
	}
	for id := range before {
		if _, ok := after[id]; !ok {
			d.broken("逐筆歸屬", "%s 不見了", id)
		}
	}
}

func TestTitlesBelongToEachIndex(t *testing.T) {
	seed := seedOf(t)
	rng := rand.New(rand.NewPCG(seed, 0))
	total := map[string]int{}
	var played []string
	for round := range 24 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			var steps []string
			id := conversation(rng.IntN(1e9))
			world := &world{Rand: rng}
			date := func(n int) string { return lastTime.AddDate(0, 0, n-20).Format(time.DateOnly) }
			var devices []*titleDevice
			for i := range 2 {
				s := newScene(t, chatFormats()[0], rng, seed, fmt.Sprint(round), false)
				s.world = world
				s.now = talk{id: id, folder: "x"}
				start := said{"user", date(10 * i), "先處理 " + world.token()} // 兩台的對話開始的日期不同
				devices = append(devices, &titleDevice{scene: s, talk: []said{start}, mine: map[string]string{}, user: map[string]bool{}})
			}
			a, b := devices[0], devices[1]
			shared := map[string]string{} // 上次同步後的內容
			var born []string             // 依建立的次序走訪，條目的識別是隨機的，依它排序就不能以 seed 重播
			raw := func(e memory.Entry) string { return fmt.Sprint(e.Title, "\n", e.Body, e.Scope) }
			sync := func() {
				one, oneFile := a.indexes()
				two, twoFile := b.indexes()
				for _, id := range born {
					e, had := one[id]
					other, ok := two[id]
					if !had || ok && (raw(other) == raw(e) || raw(e) == shared[id] || raw(other) != shared[id] && rng.IntN(2) == 0) {
						continue
					}
					b.put(oneFile[id], e)
					b.user[id] = a.user[id]
				}
				two, _ = b.indexes()
				for _, id := range born {
					e := two[id]
					if raw(one[id]) != raw(e) {
						if oneFile[id] == "" {
							oneFile[id] = twoFile[id]
						}
						a.put(oneFile[id], e)
						a.user[id] = b.user[id]
					}
					shared[id] = raw(e)
				}
			}
			for len(steps) < 14 {
				which := rng.IntN(2)
				d, update := devices[which], []string{"使用者", "Keeper"}[rng.IntN(2)]
				entries, files := d.indexes()
				ids := slices.DeleteFunc(slices.Clone(born), func(id string) bool { return entries[id].ID == "" })
				var name string
				switch op := rng.IntN(9); {
				case op < 3 || len(ids) == 0:
					name = "匯入"
				case op < 5:
					e := entries[ids[rng.IntN(len(ids))]]
					titles := []string{"我的標題 " + world.token(), "Claude Code 對話", "Claude Code 對話 2025-12-31"}
					for _, other := range devices { // 與任何一台設備會寫的相同
						titles = append(titles, "Claude Code 對話 "+other.talk[0].day)
					}
					titles = slices.DeleteFunc(titles, func(title string) bool { return title == e.Title })
					name, e.Title = "使用者改標題", titles[rng.IntN(len(titles))]
					d.put(files[e.ID], e)
					d.user[e.ID] = true
					name += fmt.Sprintf("（第 %d 筆）%s", slices.Index(born, e.ID)+1, e.Title)
				case op < 6:
					e := entries[ids[rng.IntN(len(ids))]]
					name, e.Title = fmt.Sprintf("清空標題（第 %d 筆）", slices.Index(born, e.ID)+1), ""
					d.put(files[e.ID], e)
					d.user[e.ID] = false
				case op < 7:
					name = "同步"
				case op < 8:
					name = "追加訊息"
					d.talk = append(d.talk, said{"assistant", date(20 + len(d.talk)), "續談 " + world.token()})
				default:
					name = "改變開始的日期"
					d.talk[0].day = date(rng.IntN(20))
				}
				kind, _, _ := strings.Cut(name, "（")
				total[kind]++
				steps = append(steps, fmt.Sprintf("設備 %d %s（%s）", which, name, update))
				played = append(played, steps[len(steps)-1])
				a.steps, b.steps = steps, steps
				switch kind {
				case "同步":
					sync()
				case "匯入":
					d.load(update)
					for id := range d.mine { // 一次最多建立一筆
						if !slices.Contains(born, id) {
							born = append(born, id)
						}
					}
				}
			}
		})
	}
	t.Logf("seed %d，各項操作的次數：%v，操作序列的摘要 %s", seed, total, shortHash(played...))
}

// B14：長訊息分段保存，段數不是採用的條件。則數、遮蔽與最後的位置都相同時，採用內容摘要較大的一份。
func TestSegmentCountDoesNotChooseTheCopy(t *testing.T) {
	for _, f := range chatFormats() {
		t.Run(f.name, func(t *testing.T) {
			s := newScene(t, f, rand.New(rand.NewPCG(1, 1)), 1, "使用者", false)
			long := func(text string) talk {
				return talk{id: conversation(1), folder: "x", messages: []spoken{{user: true, text: text}}}
			}
			many := long("Zqaaaaaa " + strings.Repeat("x", 2100)) // 段數較多
			few := many
			for first := many.rank(f); slices.Compare(few.rank(f), first) <= 0; { // 段數較少的一份摘要較大
				few = long(s.token() + " " + strings.Repeat("花", 700))
			}
			if last := len(few.rank(f)) - 1; !slices.Equal(few.rank(f)[:last], many.rank(f)[:last]) {
				t.Fatalf("兩份只應有摘要不同：%v、%v", few.rank(f), many.rank(f))
			}
			for _, copies := range [][]talk{{many, few}, {few, many}} {
				s.now = few
				s.place([]string{".a", ".b"}, copies, false)
				out, _ := s.check(s.path)
				s.agrees(out, copies)
			}
		})
	}
}
