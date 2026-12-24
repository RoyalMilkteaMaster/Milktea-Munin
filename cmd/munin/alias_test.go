package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/cryptotest"

	"milktea-munin/memory"
)

// B27：同一個實際檔案可由連結與硬連結以多個名稱讀到，但只有一個判定，而且取最嚴的。

// tree 是整個使用者環境，另外記錄每個連結指向哪裡，換成一般檔案也看得出來。
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		switch rel = filepath.ToSlash(rel); {
		case d.IsDir():
			files[rel+"/"] = ""
		case d.Type()&fs.ModeSymlink != 0:
			files[rel+" ->"], err = os.Readlink(path)
		default:
			var data []byte
			data, err = os.ReadFile(path)
			files[rel] = string(data)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// alias 讓 text 成為 file（概覽的標準位置）的內容，並以另一種方式也能讀到。names 是可讀到它的其他名稱。
type alias struct {
	place func(at func(string) string, file, text string) error
	names []string
	bound string // 標記加在同一檔案時，實際要改的檔案，空字串表示 file
}

func aliases(id string) map[string]alias {
	put := func(path, text string) error {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return os.WriteFile(path, []byte(text), 0o600)
	}
	// linked 把內容放在 real，再依序建立連結，每一項是名稱與它指向的位置。
	linked := func(real string, links ...string) func(func(string) string, string, string) error {
		return func(at func(string) string, file, text string) error {
			if real == "" {
				real = file
			} else {
				os.Remove(at(file))
			}
			if err := put(at(real), text); err != nil {
				return err
			}
			for i := 0; i < len(links); i += 2 {
				name := links[i]
				if name == "" {
					name = file
				}
				if err := os.MkdirAll(filepath.Dir(at(name)), 0o700); err != nil {
					return err
				}
				if err := os.Symlink(filepath.FromSlash(links[i+1]), at(name)); err != nil {
					return err
				}
			}
			return nil
		}
	}
	hard := func(name string) func(func(string) string, string, string) error {
		return func(at func(string) string, file, text string) error {
			if err := put(at(file), text); err != nil {
				return err
			}
			os.MkdirAll(filepath.Dir(at(name)), 0o700)
			return os.Link(at(file), at(name))
		}
	}
	// 整個概覽目錄是連結
	moved := func(at func(string) string, file, text string) error {
		if err := put(at(file), text); err != nil {
			return err
		}
		if err := os.Rename(at("project-overviews"), at("team")); err != nil {
			return err
		}
		return os.Symlink("team", at("project-overviews"))
	}
	own := "../project-overviews/" + id + ".md"
	return map[string]alias{
		"概覽連到偏好":      {linked("preferences/target.md", "", "../preferences/target.md"), []string{"preferences/target.md"}, "preferences/target.md"},
		"概覽連到決策":      {linked("decisions/target.md", "", "../decisions/target.md"), []string{"decisions/target.md"}, "decisions/target.md"},
		"概覽連到紅燈":      {linked("lessons/red/target.md", "", "../lessons/red/target.md"), []string{"lessons/red/target.md"}, "lessons/red/target.md"},
		"概覽連到沒有種類的檔案": {linked("notes.md", "", "../notes.md"), []string{"notes.md"}, "notes.md"},
		"概覽連到當日摘要":    {linked("daily/2026-01-05.md", "", "../daily/2026-01-05.md"), []string{"daily/2026-01-05.md"}, "daily/2026-01-05.md"},
		"偏好連到概覽":      {linked("", "preferences/link.md", own), []string{"preferences/link.md"}, ""},
		"沒有種類的檔案連到概覽": {linked("", "a.md", "project-overviews/"+id+".md"), []string{"a.md"}, ""},
		"目錄連到概覽目錄":    {linked("", "decisions/team", "../project-overviews"), []string{"decisions/team/" + id + ".md"}, ""},
		"概覽目錄連到其他目錄":  {moved, []string{"team/" + id + ".md"}, ""},
		"兩層連結":        {linked("preferences/target.md", "decisions/mid.md", "../preferences/target.md", "", "../decisions/mid.md"), []string{"preferences/target.md", "decisions/mid.md"}, "preferences/target.md"},
		"硬連結":         {hard("preferences/hard.md"), []string{"preferences/hard.md"}, ""},
		"硬連結，名稱在後":    {hard("z.md"), []string{"z.md"}, ""},
		"指向記憶庫外":      {linked("../outside.md", "", "../../outside.md"), nil, "../outside.md"},
	}
}

func TestAliasesNeverWeakenTheOverviewGuard(t *testing.T) {
	g := newOverviewGuard(t)
	g.base = snapshot(t, g.home)
	own := "project-overviews/" + g.idA + ".md"
	at := func(name string) string { return filepath.Join(g.library, filepath.FromSlash(name)) }
	const id = "m-00000000000000a1"
	scope := `"project:` + g.idA + `"`
	entry := func(kind, status string) string {
		text := item(0xa1, "甲", kind, scope, status, "", "- 簡介：甲簡介")
		if kind == "" {
			text = strings.Replace(text, `"kind":"",`, "", 1)
		}
		return strings.TrimRight(text, "\n") + "\n"
	}
	bodies := map[string]string{
		"沒有種類的概覽": entry("", "active"), "概覽": entry("overview", "active"), "沒有種類的候選": entry("", "pending"), "概覽的候選": entry("overview", "pending"),
		"誤放的偏好": entry("preference", "active"), "誤放的偏好候選": entry("preference", "pending"),
	}
	marks := map[string]string{"沒有標記": "", "同一檔案": own, "本機限定": "private/notes.md", "另一份概覽檔案": "project-overviews/copy.md"}

	call := func(args ...string) (int, string) {
		cryptotest.SetGlobalRandom(t, 13)
		var out bytes.Buffer
		return run(args, &out, &out), out.String()
	}
	type outcome struct {
		code  int
		shown string // 執行後 project-show 的結果
	}
	cases, shown := 0, 0
	for name, text := range bodies {
		version := memory.ParseDocument([]byte(text)).Entries()[0].Version()
		pending := strings.Contains(text, `"pending"`)
		commands := map[string][]string{
			"沒有欄位": {"project-update", "--seen", version}, "簡介": {"project-update", "--seen", version, "--summary", "新"}, "進度": {"project-update", "--seen", version, "--progress", "新"},
			"沒有版本": {"project-update", "--summary", "新"}, "拆分": {"project-update", "--new", "--seen", version, "--summary", "新"}, "重跑新增": {"project-update", "--new", "--summary", "新"},
			"由他處指定": {"project-update", "--dir", g.other, "--project", g.idA, "--seen", version, "--summary", "新"},
			"採用":    {"memory-pending", "--id", id, "--seen", version, "--accept"}, "捨棄": {"memory-pending", "--id", id, "--seen", version, "--discard"},
			"更正正文": {"memory-write", "--basis", "requested", "--id", id, "--seen", version, "--body", "新"}, "更正標題": {"memory-write", "--basis", "requested", "--id", id, "--seen", version, "--title", "新"},
		}
		for where, mark := range marks {
			prepare := func(form *alias) error {
				for name := range tree(t, g.home) { // restore 只處理一般檔案
					if link, ok := strings.CutSuffix(name, " ->"); ok {
						os.Remove(filepath.Join(g.home, filepath.FromSlash(link)))
					}
				}
				restore(t, g.home, g.base)
				os.Remove(at("notes.md"))
				body, marked := text, at(own)
				if form != nil && form.bound != "" {
					marked = at(form.bound)
				}
				var err error
				if form == nil {
					write(t, at(own), body)
				} else {
					err = form.place(at, own, body)
				}
				if mark != "" && err == nil {
					if mark != own {
						marked = at(mark)
					}
					old, _ := os.ReadFile(marked)
					os.MkdirAll(filepath.Dir(marked), 0o700)
					f, open := os.OpenFile(marked, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // 保留硬連結
					if open != nil {
						t.Fatal(open)
					}
					fmt.Fprint(f, strings.Repeat("\n", len(old)-len(strings.TrimRight(string(old), "\n"))), guardMark)
					f.Close()
				}
				return err
			}
			// 直接呼叫共用寫入處：修改條目，或換成另一個種類。
			save := func(file, kind string) error {
				e := memory.ParseDocument([]byte(text)).Entries()[0]
				e.Body = "新"
				if kind != "" {
					e.Kind = kind
				}
				return memory.SaveEntry(filepath.Join(g.home, ".munin"), at(file), version, e)
			}
			show := func() string {
				_, out := call("project-show", "--project", g.idA)
				return versionID.ReplaceAllString(out, "") // 紅燈的判定會寫回檔案，版本因此不同
			}
			do := func(op string, file string) outcome {
				if kind, direct := strings.CutPrefix(op, "直接"); direct {
					if err := save(file, kind); err != nil {
						return outcome{exitFailed, ""}
					}
					return outcome{exitOK, show()}
				}
				code, _ := call(commands[op]...)
				if code != exitOK {
					return outcome{code, ""}
				}
				return outcome{code, show()}
			}
			ops := append(slices.Sorted(maps.Keys(commands)), "直接", "直接preference")
			plain := map[string]outcome{}
			if err := prepare(nil); err != nil {
				t.Fatal(err)
			}
			listed := munin(t, exitOK, "memory-pending", "--id", id, "--seen", version)
			seen := show()
			for _, op := range ops {
				prepare(nil)
				plain[op] = do(op, own)
			}
			for form, a := range aliases(g.idA) {
				label := name + "，" + form + "，標記在" + where
				if err := prepare(&a); err != nil {
					t.Skip("無法建立連結：", err)
				}
				if out := show(); a.names != nil && out != seen {
					t.Errorf("%s：project-show 不同\n%s\n----\n%s", label, seen, out)
				}
				if a.names != nil && strings.Contains(seen, "- 簡介：甲簡介") {
					shown++
					// 讀取不能把同一筆同時當成概覽與其他種類。
					if out := munin(t, exitOK, "memory-search", "--budget", "2000", "甲簡介"); strings.Count(out, "- 簡介：甲簡介") > 1 {
						t.Errorf("%s：memory-search 列出多種判定\n%s", label, out)
					}
				}
				offered := map[string]bool{}
				if pending {
					out := munin(t, exitOK, "memory-pending", "--id", id, "--seen", version)
					for _, choice := range []string{"--accept", "--discard"} {
						offered[choice] = strings.Contains(out, choice)
						if offered[choice] && !strings.Contains(listed, choice) {
							t.Errorf("%s：清單仍提供 %s\n%s", label, choice, out)
						}
					}
				}
				for _, op := range ops {
					files := []string{own}
					if strings.HasPrefix(op, "直接") {
						files = append(files, a.names...)
					}
					for _, file := range files {
						prepare(&a)
						before := tree(t, g.home)
						got := do(op, file)
						after := tree(t, g.home)
						cases++
						switch want := plain[op]; {
						case got.code != exitOK && changes(before, after) != "":
							t.Errorf("%s，%s（%s）：結束碼 %d，但有變更\n%s", label, op, file, got.code, changes(before, after))
						case got.code == exitFailed && (op == "採用" && offered["--accept"] || op == "捨棄" && offered["--discard"]):
							t.Errorf("%s，%s：清單提供的命令被拒", label, op)
						case got.code == exitOK && want.code != exitOK:
							t.Errorf("%s，%s（%s）：沒有別名時結束碼 %d，經別名卻成功\n%s", label, op, file, want.code, changes(before, after))
						case got.code == exitOK && got.shown != want.shown && !(strings.HasPrefix(form, "硬連結") && file != own): // 改寫會讓硬連結分開，另一個名稱維持原內容
							t.Errorf("%s，%s（%s）：執行後 project-show 與沒有別名時不同\n%s\n----\n%s", label, op, file, want.shown, got.shown)
						}
						for link := range before { // 連結不能換成檔案，也不能失效
							if name, ok := strings.CutSuffix(link, " ->"); ok && a.names != nil {
								if _, err := os.Stat(filepath.Join(g.home, filepath.FromSlash(name))); err != nil || after[link] != before[link] {
									t.Errorf("%s，%s（%s）：連結 %s 被取代或失效：%v", label, op, file, name, err)
								}
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d 種情況，%d 種可讀的概覽", cases, shown)
	if cases < 4000 || shown == 0 {
		t.Errorf("只檢查了 %d 種情況，%d 種可讀的概覽", cases, shown)
	}
}

// 替補 Reviewer B 的三組重現，以及紅燈與概覽同時成立的情況。
func TestAliasedFilesHaveOneJudgement(t *testing.T) {
	g := newOverviewGuard(t)
	own := "project-overviews/" + g.idA + ".md"
	at := func(name string) string { return filepath.Join(g.library, filepath.FromSlash(name)) }
	unnamed := func(id int, status, extra string) string {
		return strings.Replace(item(id, "甲", "", `"project:`+g.idA+`"`, status, extra, "- 簡介：甲簡介"), `"kind":"",`, "", 1)
	}
	version := func(text string) string { return memory.ParseDocument([]byte(text)).Entries()[0].Version() }
	link := func(name, to string) {
		t.Helper()
		os.MkdirAll(filepath.Dir(at(name)), 0o700)
		os.Remove(at(name))
		if err := os.Symlink(filepath.FromSlash(to), at(name)); err != nil {
			t.Skip("無法建立符號連結：", err)
		}
	}
	refused := func(name string, code int, part string, args ...string) {
		t.Helper()
		before := tree(t, g.home)
		wantContains(t, munin(t, code, args...), part)
		if diff := changes(before, tree(t, g.home)); diff != "" {
			t.Errorf("%s 被拒但有變更：\n%s", name, diff)
		}
	}
	fresh := func() {
		t.Helper()
		for name := range tree(t, g.home) {
			if link, ok := strings.CutSuffix(name, " ->"); ok {
				os.Remove(filepath.Join(g.home, filepath.FromSlash(link)))
			}
		}
		restore(t, g.home, g.base)
		os.Remove(at("notes.md"))
	}

	// D1：概覽是指向偏好目錄的連結。
	active := unnamed(0xd1, "active", "")
	fresh()
	write(t, at("preferences/target.md"), active+guardMark)
	link(own, "../preferences/target.md")
	wantContains(t, munin(t, exitOK, "project-show"), "- 簡介：甲簡介")
	refused("project-update", exitFailed, "PEM 的起始標記", "project-update", "--seen", version(active), "--summary", "新")
	refused("memory-write", exitUsage, "munin project-update", "memory-write", "--basis", "requested", "--id", "m-00000000000000d1", "--seen", version(active), "--body", "新")

	// D1c：同樣的連結，條目是候選，標記在另一種保存範圍的檔案。
	pending := unnamed(0xd2, "pending", "")
	fresh()
	write(t, at("preferences/target.md"), pending)
	link(own, "../preferences/target.md")
	decide := []string{"memory-pending", "--id", "m-00000000000000d2", "--seen", version(pending)}
	wantContains(t, munin(t, exitOK, decide...), "--accept", "--discard")
	write(t, at("private/notes.md"), guardMark)
	list := munin(t, exitOK, decide...)
	wantContains(t, list, "目前不能採用，也不能捨棄")
	wantLacks(t, list, "--accept", "--discard")
	refused("採用", exitFailed, "PEM 的起始標記", append(decide, "--accept")...)
	refused("捨棄", exitFailed, "PEM 的起始標記", append(decide, "--discard")...)
	os.Remove(at("private/notes.md"))
	munin(t, exitOK, append(decide, "--discard")...)
	if data, err := os.ReadFile(at(own)); err != nil || len(data) != 0 {
		t.Errorf("捨棄後概覽的連結應指向空檔：%q，%v", data, err)
	}
	munin(t, exitOK, "project-update", "--summary", "重新建立")

	// D2b：概覽檔案是實體檔，由偏好目錄的連結寫入。
	stray := item(0xd3, "偏好", "preference", `"project:`+g.idA+`"`, "active", "", "正文")
	fresh()
	write(t, at(own), stray+guardMark)
	link("preferences/link.md", "../"+own)
	for _, file := range []string{own, "preferences/link.md"} {
		before := tree(t, g.home)
		e := memory.ParseDocument([]byte(stray)).Entries()[0]
		e.Body = "新正文"
		if err := memory.SaveEntry(filepath.Join(g.home, ".munin"), at(file), version(stray), e); err == nil || !strings.Contains(err.Error(), "PEM 的起始標記") {
			t.Errorf("%s 應被拒：%v", file, err)
		}
		if diff := changes(before, tree(t, g.home)); diff != "" {
			t.Errorf("%s 被拒但有變更：\n%s", file, diff)
		}
	}

	// 實際位置在概覽目錄，但自己的名稱不會列出，仍是概覽檔案。
	fresh()
	write(t, at("project-overviews/note.txt"), stray+guardMark)
	link("preferences/link.md", "../project-overviews/note.txt")
	refused("連到概覽目錄內的其他檔案", exitFailed, "PEM 的起始標記", "memory-write", "--basis", "requested", "--id", "m-00000000000000d3", "--seen", version(stray), "--body", "新正文")

	// 檔名屬於另一個專案，但另有名稱是這個專案的標準位置，因此不能證明與這個專案無關。
	local := "private/" + own
	fresh()
	write(t, at(local), active)
	os.Remove(at(own))
	write(t, at("project-overviews/p-00000000000000ff.md"), guardMark)
	munin(t, exitOK, "project-update", "--seen", version(active), "--summary", "甲簡介")
	link(own, "p-00000000000000ff.md")
	refused("由這個專案的名稱連到另一個專案", exitFailed, "PEM 的起始標記", "project-update", "--seen", version(active), "--summary", "新")

	// 概覽連到當日摘要的檔案：那一筆是概覽，進度另外記成一筆摘要，不併入概覽。
	const today = "daily/2026-01-05.md" // newOverviewGuard 固定的日期
	fresh()
	write(t, at(today), active)
	link(own, "../"+today)
	munin(t, exitOK, "project-update", "--seen", version(active), "--progress", "新進度")
	data, _ := os.ReadFile(at(today))
	if entries := memory.ParseDocument(data).Entries(); len(entries) != 2 || strings.Contains(entries[0].Body, "\n- 新進度") || entries[1].Kind != "daily" {
		t.Errorf("進度應另外記成一筆摘要：\n%s", data)
	}

	// 範圍依各個名稱的位置：概覽目錄內只適用該專案，但不能因此讓其他專案讀不到另一個名稱的共同內容。
	shared := item(0xd6, "偏好", "preference", `"global"`, "active", "", "全部專案適用")
	fresh()
	write(t, at("project-overviews/"+g.idB+".md"), shared)
	if err := os.Link(at("project-overviews/"+g.idB+".md"), at("z.md")); err != nil {
		t.Skip("無法建立硬連結：", err)
	}
	wantContains(t, munin(t, exitOK, "memory-search", "--budget", "2000", "全部專案適用"), "z.md")

	// 紅燈與概覽同時成立：讀取仍列為必讀的紅燈，寫入仍當成概覽，符號連結與硬連結相同。
	for name, link := range map[string]func(){
		"符號連結": func() { link(own, "../lessons/red/x.md") },
		"硬連結":  func() { os.Remove(at(own)); os.Link(at("lessons/red/x.md"), at(own)) },
	} {
		fresh()
		write(t, at("lessons/red/x.md"), active)
		link()
		out := munin(t, exitOK, "memory-check")
		if strings.Count(out, "[紅燈] 甲") != 1 || strings.Count(out, "甲簡介") != 1 {
			t.Errorf("%s：應只列一次，而且是紅燈\n%s", name, out)
		}
		if name == "符號連結" { // 硬連結是兩筆相同識別，另有檢查
			refused(name, exitUsage, "munin project-update", "memory-write", "--basis", "requested", "--confirm", "--id", "m-00000000000000d1", "--seen", version(active), "--body", "新")
		}
	}

	// 種類與等級都由位置決定的一筆，由任何名稱讀到都是紅燈，只列一次。
	red := strings.Replace(unnamed(0xd4, "active", `,"level":"rde"`), "甲簡介", "禁止部署", 1)
	fresh()
	write(t, at("decisions/x.md"), red)
	link("lessons/red/x.md", "../../decisions/x.md")
	if out := munin(t, exitOK, "memory-search", "--budget", "2000", "禁止部署"); strings.Count(out, "- 簡介：禁止部署") != 1 || !strings.Contains(out, "[紅燈]") {
		t.Errorf("應只列一次，而且是紅燈\n%s", out)
	}
	refused("紅燈", exitNeedsConfirm, "紅燈", "memory-write", "--basis", "inferred", "--id", "m-00000000000000d4", "--seen", version(red), "--body", "新")

	// 概覽連到沒有種類的檔案：只有看不出種類的那個名稱是缺口，概覽仍照常提供。
	fresh()
	write(t, at("notes.md"), active)
	link(own, "../notes.md")
	if out := munin(t, exitOK, "memory-read"); strings.Count(out, "種類無法辨識") != 1 || !strings.Contains(out, "notes.md：種類無法辨識") || strings.Count(out, "- 簡介：甲簡介") != 1 {
		t.Errorf("應提供概覽一次，並只列一個缺口\n%s", out)
	}

	// 封存目錄的連結不改變實際位置的內容，也不成為它的位置。
	note := item(0xd5, "偏好", "preference", `"global"`, "active", "", "不換位置")
	fresh()
	write(t, at("preferences/x.md"), note)
	link("archive/x.md", "../preferences/x.md")
	out := munin(t, exitOK, "memory-search", "--deep", "--budget", "2000", "不換位置")
	wantContains(t, out, "preferences/x.md")
	wantLacks(t, out, "archive/x.md")
}

// 候選所在的檔案是連到概覽目錄內其他檔案的連結，而且含標記時，執行會被拒，因此清單也不提供命令。
func TestPendingOffersOnlyWhatWillRun(t *testing.T) {
	g := newOverviewGuard(t)
	at := func(name string) string { return filepath.Join(g.library, filepath.FromSlash(name)) }
	stray := item(0xe1, "偏好", "preference", `"project:`+g.idA+`"`, "pending", "", "正文")
	decide := []string{"memory-pending", "--id", "m-00000000000000e1", "--seen", memory.ParseDocument([]byte(stray)).Entries()[0].Version()}
	write(t, at("project-overviews/note.txt"), stray)
	if err := os.Symlink(filepath.FromSlash("../project-overviews/note.txt"), at("preferences/link.md")); err != nil {
		t.Skip("無法建立符號連結：", err)
	}
	wantContains(t, munin(t, exitOK, decide...), "--accept", "--discard")
	write(t, at("project-overviews/note.txt"), stray+guardMark)
	out := munin(t, exitOK, decide...)
	wantContains(t, out, "正文", "目前不能採用，也不能捨棄", "preferences/link.md", "整個 PEM 區塊")
	wantLacks(t, out, "--accept", "--discard")
	for _, how := range []string{"--accept", "--discard"} {
		before := tree(t, g.home)
		wantContains(t, munin(t, exitFailed, append(decide, how)...), "preferences/link.md")
		if diff := changes(before, tree(t, g.home)); diff != "" {
			t.Errorf("%s 被拒但有變更：\n%s", how, diff)
		}
	}

	// 不在概覽目錄的檔案含標記時，標記之前的候選仍可捨棄。
	os.Remove(at("preferences/link.md"))
	g.add(t, "preferences/plain.md", stray+guardMark)
	wantContains(t, munin(t, exitOK, decide...), "--discard")
	munin(t, exitOK, append(decide, "--discard")...)
}

// F17：現值的識別由多筆條目使用時（例如硬連結的兩個名稱），採用與更正的檢查相同。只改其中一筆會留下另一筆有效的舊值。
func TestAcceptingNeedsAUniqueCurrentEntry(t *testing.T) {
	g := newOverviewGuard(t)
	at := func(name string) string { return filepath.Join(g.library, filepath.FromSlash(name)) }
	version := func(text string) string { return memory.ParseDocument([]byte(text)).Entries()[0].Version() }
	current := item(0xe2, "縮排", "preference", `"global"`, "active", "", "用兩格")
	const id, both = "m-00000000000000e2", "多筆條目使用識別 m-00000000000000e2，請先修正："
	refused := func(name string, args ...string) string {
		t.Helper()
		before := tree(t, g.home)
		out := munin(t, exitUsage, args...)
		if diff := changes(before, tree(t, g.home)); diff != "" {
			t.Errorf("%s 被拒但有變更：\n%s", name, diff)
		}
		return out
	}
	for name, second := range map[string]func() error{
		"硬連結": func() error { return os.Link(at("decisions/h.md"), at("preferences/real.md")) },
		"副本":  func() error { write(t, at("preferences/real.md"), current); return nil },
	} {
		for how, replaces := range map[string]string{"指定現值": `,"replaces":"` + id + `"`, "同主題": ""} {
			name := name + "，" + how
			restore(t, g.home, g.base)
			proposal := item(0xe3, "縮排", "preference", `"global"`, "pending", replaces, "用四格")
			write(t, at("decisions/h.md"), current)
			if err := second(); err != nil {
				t.Skip("無法建立硬連結：", err)
			}
			g.add(t, "notes.md", proposal)
			decide := []string{"memory-pending", "--id", "m-00000000000000e3", "--seen", version(proposal)}

			out := munin(t, exitOK, decide...)
			wantContains(t, out, both+"decisions/h.md、preferences/real.md", "用兩格", "用四格", "--discard")
			wantLacks(t, out, "--accept", "PEM")
			accept := append(slices.Clone(decide), "--current", version(current), "--accept")
			wantContains(t, refused(name, accept...), both+"decisions/h.md、preferences/real.md")
			wantContains(t, refused(name, "memory-write", "--basis", "requested", "--id", id, "--seen", version(current), "--body", "用四格"), both+"decisions/h.md、preferences/real.md")

			// 沒有看過的同主題內容另存為候選時，也不提供會被拒的命令。
			out = munin(t, exitNeedsConfirm, "memory-write", "--basis", "requested", "--kind", "preference", "--scope", "global", "--title", "縮排", "--body", "用八格")
			wantContains(t, out, both, "--discard")
			wantLacks(t, out, "--accept", "PEM")

			// 只留一筆後恢復正常，而且只有新值有效。
			os.Remove(at("preferences/real.md"))
			wantContains(t, munin(t, exitOK, decide...), "--accept")
			munin(t, exitOK, accept...)
			out = munin(t, exitOK, "memory-search", "--budget", "2000", "縮排")
			wantContains(t, out, "用四格")
			wantLacks(t, out, "用兩格")
		}
	}

	// 候選本身由多筆條目使用時，採用與捨棄都會被拒，因此兩個命令都不提供。
	restore(t, g.home, g.base)
	proposal := item(0xe4, "引號", "preference", `"global"`, "pending", "", "用單引號")
	write(t, at("decisions/h.md"), proposal)
	write(t, at("preferences/real.md"), proposal)
	decide := []string{"memory-pending", "--id", "m-00000000000000e4", "--seen", version(proposal)}
	out := munin(t, exitOK, decide...)
	wantContains(t, out, "目前不能採用，也不能捨棄", "多筆條目使用識別 m-00000000000000e4，請先修正：decisions/h.md、preferences/real.md")
	wantLacks(t, out, "--accept", "--discard")
	for _, how := range []string{"--accept", "--discard"} {
		refused("候選重複", append(slices.Clone(decide), how)...)
	}

	// 另一筆在這次對話無權得知的位置時，不能說出它在哪裡。
	restore(t, g.home, g.base)
	proposal = item(0xe3, "縮排", "preference", `"global"`, "pending", `,"replaces":"`+id+`"`, "用四格")
	write(t, at("decisions/h.md"), current)
	write(t, at("project-overviews/"+g.idB+".md"), strings.Replace(current, `"global"`, `"project:`+g.idB+`"`, 1))
	g.add(t, "notes.md", proposal)
	memoryAccess(t, exitOK, "--limit", "project:"+g.idB+"=isolated")
	more := []string{"--project", g.idA, "--ai", "codex"}
	decide = slices.Concat([]string{"memory-pending", "--id", "m-00000000000000e3", "--seen", version(proposal)}, more)
	for _, out := range []string{munin(t, exitOK, decide...), refused("隔離", append(decide, "--current", version(current), "--accept")...)} {
		wantContains(t, out, both+"decisions/h.md、", "這次對話無權得知")
		wantLacks(t, out, g.idB)
	}
}
