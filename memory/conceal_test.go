package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// 錯誤只換掉位置，種類與原因不變。沒有標明路徑的錯誤也不能漏出。
func TestConcealKeepsTheCause(t *testing.T) {
	const id = "p-00000000000000bb"
	runtimeRoot, root := t.TempDir(), t.TempDir()
	full := filepath.Join(root, "decisions", id, "a b：c.md")
	settle := func(limits string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(runtimeRoot, "config.json"), fmt.Appendf(nil, `{%q: %q%s}`, keyDataRoot, root, limits), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	denied := &fs.PathError{Op: "open", Path: full, Err: fs.ErrPermission}
	for name, c := range map[string]struct {
		err  error
		want string // 空字串表示不變
	}{
		"作業系統的錯誤":  {denied, "open decisions: permission denied"},
		"更名失敗":     {&os.LinkError{Op: "rename", Old: full + ".123", New: full, Err: fs.ErrPermission}, "rename decisions decisions: permission denied"},
		"多個原因":     {errors.Join(denied, ErrNotRestored, &fileError{full, full + " 是連結"}), "open decisions: permission denied\n" + ErrNotRestored.Error() + "\ndecisions 是連結"},
		"加上說明":     {fmt.Errorf("寫入失敗：%w", denied), "寫入失敗：open decisions: permission denied"},
		"庫內的名稱":    {&fileError{"history/" + id + ".md", "請檢查：history/" + id + ".md"}, "請檢查：history"},
		"記憶庫以外":    {&fs.PathError{Op: "open", Path: filepath.Join(t.TempDir(), id, "a.md"), Err: fs.ErrPermission}, "open 記憶庫以外的位置: permission denied"},
		"其他種類":     {InvalidInput("位置：" + full), "位置：記憶庫內的檔案"},
		"沒有標明的路徑":  {errors.New("壞了：" + full + "\n下一行"), "壞了：記憶庫內的檔案\n下一行"},
		"沒有標明的名稱":  {errors.New("壞了：decisions/" + strings.ToUpper(id) + "/a.md、b.md"), "壞了：記憶庫內的檔案、b.md"},
		"需要確認":     {&NeedsConfirmation{"請決定：" + full}, "請決定：記憶庫內的檔案"},
		"這次輸入的識別":  {InvalidInput("找不到專案 " + id), ""},
		"已決定怎麼說出來": {maskedError(unlisted), ""},
		"無關的錯誤":    {ErrVersionChanged, ""},
	} {
		t.Run(name, func(t *testing.T) {
			settle("")
			got := c.err
			if conceal(runtimeRoot, &got); got != c.err {
				t.Errorf("沒有隔離時改變了 %v", got)
			}
			settle(fmt.Sprintf(`, %q: {"project:%s": "isolated"}`, keyAccessLimits, id))
			conceal(runtimeRoot, &got)
			if want := c.want; want == "" && got != c.err || want != "" && got.Error() != want {
				t.Errorf("得到 %q", got)
			}
			for _, cause := range []error{fs.ErrPermission, ErrNotRestored} {
				if errors.Is(c.err, cause) != errors.Is(got, cause) {
					t.Errorf("改變了原因 %v", cause)
				}
			}
			var invalid InvalidInput
			var question *NeedsConfirmation
			if errors.As(c.err, &invalid) != errors.As(got, &invalid) || errors.As(c.err, &question) != errors.As(got, &question) {
				t.Errorf("改變了種類 %T", got)
			}
			if question != nil && question.Question != c.want {
				t.Errorf("問題仍是 %q", question.Question)
			}
		})
	}
}

// 隔離專案的識別 × 路徑的寫法。看起來是路徑時不論名稱裡有什麼都不顯示識別，單獨的識別照常顯示。
func TestConcealHidesNamesWithSpaces(t *testing.T) {
	const id, shown = "p-00000000000000bb", "\x00"
	settings := AccessSettings{Limits: map[string]Level{"project:" + id: Isolated}}
	for text, want := range map[string]string{ // shown 表示不變
		"壞了：topics/ID notes/x y.md":              "壞了：記憶庫內的檔案",
		"壞了：topics/ID notes.md":                  "壞了：記憶庫內的檔案",
		"壞了：topics/甲 ID notes/x y.md":            "壞了：記憶庫內的檔案",
		"壞了：topics/甲 ID":                         "壞了：記憶庫內的檔案",
		"壞了：topics/甲 乙/丙 ID\n下一行 ID":             "壞了：記憶庫內的檔案\n下一行 ID",
		"壞了：ID notes/x.md":                       "壞了：記憶庫內的檔案",
		"壞了：甲 ID notes.md，請修正":                   "壞了：甲 記憶庫內的檔案，請修正",
		"壞了：topics/甲　ID　x y.md":                  "壞了：記憶庫內的檔案",
		"壞了：甲　ID　x y.md":                         "壞了：記憶庫內的檔案",
		`open "topics/甲 ID x.md": denied`:        "open 記憶庫內的檔案",
		`壞了："ID.md"`:                             "壞了：記憶庫內的檔案",
		`壞了："甲 ID.md" 不存在`:                       `壞了："甲 記憶庫內的檔案`,
		"壞了：「topics/甲 ID x」":                     "壞了：記憶庫內的檔案",
		"壞了：topics/甲 (ID) x.md":                  "壞了：記憶庫內的檔案",
		"壞了：topics/甲（ID）x y.md":                  "壞了：topics/甲（記憶庫內的檔案）x y.md",
		"壞了：甲（ID）x y.md":                         "壞了：甲（記憶庫內的檔案）x y.md",
		"壞了（topics/甲 ID x.md）請修正":                "壞了（記憶庫內的檔案）請修正",
		`壞了：topics\甲 ID x y.md`:                  "壞了：記憶庫內的檔案",
		`壞了：topics\甲 ID`:                         "壞了：記憶庫內的檔案",
		"壞了：topics/甲：乙，丙 ID x":                   "壞了：topics/甲：乙，丙 記憶庫內的檔案",
		"壞了：topics/甲 P-0000_0000 0000-00BB x.md": "壞了：記憶庫內的檔案",
		"壞了：甲 P-0000_0000 0000-00BB x.md":        "壞了：記憶庫內的檔案",
		"找不到專案 ID":                               shown,
		"找不到專案（ID），請重試":                          shown,
		`專案識別 "ID" 無效`:                           shown,
		"專案 ID 有 2 份概覽，請先決定保留哪一份：private/project-overviews、project-overviews": shown,
		"找不到專案 ID。\n請檢查 topics/a.md":                                          shown,
		"壞了：topics/a b.md": shown,
	} {
		for _, spelled := range []string{id, strings.ToUpper(id)} {
			in := strings.ReplaceAll(text, "ID", spelled)
			if want == shown {
				want = text
			}
			if got := settings.conceal("/庫", in, nil); got != strings.ReplaceAll(want, "ID", spelled) {
				t.Errorf("%q\n得到 %q\n預期 %q", in, got, want)
			}
		}
	}
	// 設定無法解析時不知道哪些專案受隔離，任何像路徑的文字都不顯示。
	broken := AccessSettings{Limits: map[string]Level{"project:": Isolated}}
	for text, want := range map[string]string{
		"壞了：topics/機密 名稱.md，請修正":   "壞了：記憶庫內的檔案，請修正",
		"壞了：topics/甲（" + id + "）x": "壞了：記憶庫內的檔案（記憶庫內的檔案）x",
		"找不到專案 " + id:              "找不到專案 " + id,
	} {
		if got := broken.conceal("/庫", text, nil); got != want {
			t.Errorf("%q\n得到 %q\n預期 %q", text, got, want)
		}
	}
}

// 識別本身可以含分句用的標點、括號與空白，切開句子時不能切斷它。單獨的識別照常顯示。
func TestConcealKeepsNamesWhole(t *testing.T) {
	limits := map[string]Level{}
	for _, id := range []string{"alpha，beta", "alpha（team）", "甲：乙、丙；丁。戊", "my team", "a/b，c"} {
		limits["project:"+id] = Isolated
	}
	settings := AccessSettings{Limits: limits}
	for text, want := range map[string]string{
		"壞了：topics/alpha，beta.md":              "壞了：記憶庫內的檔案",
		"壞了：topics/甲 ALPHA，BETA notes/x y.md":  "壞了：記憶庫內的檔案",
		"壞了：topics/alpha（team）.md，請修正":         "壞了：記憶庫內的檔案，請修正",
		"壞了（topics/alpha（team））請修正":            "壞了（記憶庫內的檔案）請修正",
		"遠端 topics/alpha，beta 對應多個位址：/x、/y":    "遠端 記憶庫內的檔案：/x、/y",
		"壞了：topics/甲：乙、丙；丁。戊/x.md":             "壞了：記憶庫內的檔案",
		"壞了：甲：乙、丙；丁。戊 x.md":                    "壞了：記憶庫內的檔案",
		"壞了：Zmy team/x.md":                     "壞了：記憶庫內的檔案",
		"壞了：說明 my team/x.md":                   "壞了：說明 記憶庫內的檔案",
		"找不到專案 a/b，c":                          "找不到專案 記憶庫內的檔案",
		"找不到專案 alpha，beta、alpha（team）、my team": "找不到專案 alpha，beta、alpha（team）、my team",
		"壞了：topics/alpha，gamma（team）.md":       "壞了：topics/alpha，gamma（team）.md",
	} {
		if got := settings.hideNamed(text); got != want {
			t.Errorf("%q\n得到 %q\n預期 %q", text, got, want)
		}
	}
	// 夾了空白的寫法不留下前半段。
	formal := AccessSettings{Limits: map[string]Level{"project:p-00000000000000bb": Isolated}}
	for _, text := range []string{"壞了：甲 p-0000_0000 0000-00BB/x.md", "壞了：甲 p-0000_0000 0000-00BB/p-00000000000000bb.md"} {
		if got := formal.hideNamed(text); got != "壞了：記憶庫內的檔案" {
			t.Errorf("%q\n得到 %q", text, got)
		}
	}
}

// 任何識別與文字，緊接著識別的路徑（到空白或標點為止）都不顯示。識別與文字都含分句用的每一個字元，其他位置的字各不相同，才看得出留下了哪一個。
func TestConcealHidesEveryPathAroundAName(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	const marks = "：、；，。（）\n \t"
	pick := func(from string) string { all := []rune(from); return string(all[random.IntN(len(all))]) }
	hidden := 0
	for range 20000 {
		limits, ids := map[string]Level{}, []string{}
		for range 1 + random.IntN(3) {
			id := ""
			for range 1 + random.IntN(5) {
				id += pick(marks + `abcdefgh/\.`)
			}
			if _, id = splitTag("project:" + id); id != "" {
				limits["project:"+id], ids = Isolated, append(ids, id)
			}
		}
		text, filler := "", rune('一')
		for range 2 + random.IntN(10) {
			switch random.IntN(5) {
			case 0, 1:
				if len(ids) > 0 {
					text += ids[random.IntN(len(ids))]
				}
			case 2:
				text += pick(marks)
			case 3:
				text += []string{"/", `\`, ".md", ".MD"}[random.IntN(4)]
			default:
				text += string(filler)
				filler++
			}
		}
		if random.IntN(2) == 0 {
			text = strings.ToUpper(text)
		}
		got := AccessSettings{Limits: limits}.hideNamed(text)
		for _, id := range ids {
			const part = `[^\s：、；，。（）]*`
			left := map[string]int{} // 同樣的文字在其他位置可能不是路徑，因此比較出現的次數
			for _, path := range regexp.MustCompile(`(?i)`+part+regexp.QuoteMeta(id)+part).FindAllString(text, -1) {
				if !strings.ContainsAny(path, `/\`) && !strings.HasSuffix(strings.ToLower(path), ".md") {
					continue
				}
				hidden++
				if _, ok := left[path]; !ok {
					left[path] = strings.Count(text, path)
				}
				left[path]--
				if strings.Count(got, path) > left[path] || strings.ContainsFunc(path, func(c rune) bool { return c >= '一' && c < filler && strings.ContainsRune(got, c) }) {
					t.Fatalf("識別 %q\n文字 %q\n得到 %q\n留下 %q", ids, text, got, path)
				}
			}
		}
		if !pathLike.MatchString(text) && got != text {
			t.Fatalf("識別 %q\n沒有路徑的文字 %q\n得到 %q", ids, text, got)
		}
	}
	if hidden < 1000 {
		t.Errorf("只比對到 %d 個路徑", hidden)
	}
}
