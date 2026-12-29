package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
		"記憶庫以外":    {&fs.PathError{Op: "open", Path: "/other/" + id + "/a.md", Err: fs.ErrPermission}, "open 記憶庫以外的位置: permission denied"},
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
