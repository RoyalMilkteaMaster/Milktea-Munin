package memory

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	coreText   = "[core]\n\trepositoryformatversion = 0\n"
	remoteText = "[remote \"o\"]\n\turl = x\n"
	perTree    = "[extensions]\n\tworktreeConfig = true\n"
)

// configLibrary 是只有空儲存庫的記憶庫。answer 是 git remote 的結果，ours 是不執行 Git 的判斷。
type configLibrary struct{ root string }

func newConfigLibrary(t *testing.T) configLibrary {
	l := configLibrary{filepath.Join(t.TempDir(), "library")}
	home := filepath.Join(filepath.Dir(l.root), "home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	if out, err := exec.Command("git", "init", "-q", l.root).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for name, text := range map[string]string{ // 供引用的檔案
		"library/.git/plain": "[user]\n\tname = x\n", "library/.git/has": remoteText, "library/.git/sub/has": "[include]\n\tpath = ../has\n", "library/.git/loop": "[include]\n\tpath = loop\n",
		"library/.git/bad": "[user\n", "library/.git/on": perTree, "home/loop": "[include]\n\tpath = ~/loop\n", "home/has": remoteText, "home/plain": "[user]\n\tname = x\n",
	} {
		l.write(t, filepath.Join("..", filepath.FromSlash(name)), text)
	}
	// Git 先跟隨連結才回到上層，因此讀到的是 extras/remoteconfig，不是 .git/remoteconfig
	l.write(t, "../extras/remoteconfig", remoteText)
	l.write(t, "../extras/dir/unused", "")
	if err := os.Symlink(filepath.Join(filepath.Dir(l.root), "extras", "dir"), filepath.Join(l.root, ".git", "configs")); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l configLibrary) write(t *testing.T, name, text string) {
	t.Helper()
	path := filepath.Join(l.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (l configLibrary) answer() (has bool, err error) {
	out, err := gitCommand(l.root, "remote").Output()
	return len(out) > 0, err
}

// 只讀記憶庫自己的設定檔，判斷與 git remote 一致，不能執行 Git 時也一樣。asks 是讀檔不能判定、交給 Git 的寫法，不能執行 Git 時是錯誤。
func TestRemoteConfiguredAgreesWithGit(t *testing.T) {
	l := newConfigLibrary(t)
	outside := filepath.ToSlash(filepath.Join(filepath.Dir(l.root), "home", "has"))
	include := func(path string) string { return coreText + "[include]\n\tpath = " + path + "\n" }
	when := func(condition, path string) string {
		return coreText + "[includeIf \"" + condition + "\"]\n\tpath = " + path + "\n"
	}
	for name, c := range map[string]struct {
		config, worktree string
		asks             bool
	}{
		"只有核心設定": {config: coreText}, "一般的遠端": {config: coreText + remoteText}, "沒有版本欄位": {config: "[core]\n\tbare = false\n"},
		"沒有版本欄位而有遠端": {config: "[core]\n\tbare = false\n" + remoteText}, "只有使用者": {config: "[user]\n\tname = x\n"},
		"BOM": {config: "\ufeff" + remoteText + coreText}, "CRLF": {config: strings.ReplaceAll(coreText+remoteText, "\n", "\r\n")}, "大寫": {config: coreText + "[REMOTE \"o\"]\nURL=x\n"},
		"同一行": {config: coreText + "[user] [remote \"o\"] url = x"}, "沒有子段落的引號": {config: coreText + "[remote.o]\nurl = x\n"}, "定位字元": {config: coreText + "[remote\t \"o\"]\nurl = x\n"},
		"名稱有跳脫與括號": {config: coreText + "[remote \"a\\\"]b\"]\nurl = x\n"}, "名稱是空的": {config: coreText + "[remote \"\"]\nurl = x\n"}, "名稱以斜線開頭": {config: coreText + "[remote \"/a\"]\nurl = x\n", asks: true},
		"空的段落": {config: coreText + "[remote \"o\"]\n"}, "段落只有註解": {config: coreText + "[remote \"o\"] # url = x\n\t; url = x\n"}, "註解掉的遠端": {config: coreText + "# [remote \"o\"]\n#\turl = x\n"},
		"只有 fetch": {config: coreText + "[remote \"o\"]\nfetch = x\n"}, "只有不認得的鍵": {config: coreText + "[remote \"o\"]\nfoo = x\n"}, "網址是空的": {config: coreText + "[remote \"o\"]\nurl =\n"},
		"遠端的一般設定": {config: coreText + "[remote]\n\tpushDefault = o\n"}, "只有分支的設定": {config: coreText + "[branch \"m\"]\n\tremote = o\n"}, "名稱相近的段落": {config: coreText + "[remotes \"o\"]\nurl = x\n[remote-x \"o\"]\nurl = x\n"},
		"值含遠端的文字": {config: coreText + "[user]\n\tname = \"[remote \\\"o\\\"]\"\n\temail = [remote.o] url=x\n"}, "接續的行": {config: coreText + "[user]\n\tname = a\\\n[remote \"o\"]\n"},
		"引號內接續的行": {config: coreText + "[user]\n\tname = \"a\\\n[remote \\\"o\\\"]\"\n\temail = x\n"}, "註解結尾的反斜線不接續": {config: coreText + "# a \\\n" + remoteText}, "值之後的註解不接續": {config: coreText + "[user]\n\tname = a # b \\\n" + remoteText},

		"檔尾是反斜線": {config: coreText + "[user]\n\tname = x\\"},

		// 有引用就不由讀檔判定：不解析也不開啟被引用的檔案
		"接續前的空白保留": {config: coreText + "[include]\n\tpath = has \\\n\n", asks: true}, "引用沒有遠端的檔案": {config: include("plain"), asks: true}, "引用有遠端的檔案": {config: include("has"), asks: true}, "引用的值有引號與註解": {config: include("\"ha\"s ; plain"), asks: true}, "巢狀引用": {config: include("sub/has"), asks: true},
		"引用不存在的檔案": {config: include("missing"), asks: true}, "上層不是資料夾": {config: include("plain/x"), asks: true}, "引用家目錄": {config: include("~/has"), asks: true}, "引用家目錄而沒有遠端": {config: include("~/plain"), asks: true}, "引用絕對路徑": {config: include(outside), asks: true},
		"段落多了名稱不是引用": {config: coreText + "[include \"x\"]\n\tpath = has\n", asks: true}, "先引用沒有的再有": {config: include("plain") + "\tpath = has\n", asks: true}, "引用同一行": {config: coreText + "[include] path = has\n", asks: true},
		"條件式引用而檔案沒有遠端": {config: when("gitdir:/nope/", "plain"), asks: true}, "條件式引用不存在的檔案": {config: when("gitdir:**", "missing"), asks: true},
		"引用經過連結再回到上層": {config: include("configs/../remoteconfig"), asks: true},

		"沒有啟用的工作樹設定": {config: coreText, worktree: remoteText}, "啟用的工作樹設定": {config: coreText + perTree, worktree: remoteText}, "啟用而沒有遠端": {config: coreText + perTree, worktree: "[core]\n\tbare = false\n"}, "啟用而沒有檔案": {config: coreText + perTree},
		"啟用，沒有等號": {config: coreText + "[extensions]\n\tworktreeConfig\n", worktree: remoteText}, "啟用，數字": {config: coreText + "[extensions]\n\tworktreeConfig = 1\n", worktree: remoteText}, "停用": {config: coreText + "[extensions]\n\tworktreeConfig = No\n", worktree: remoteText},
		"停用，空的值": {config: coreText + "[extensions]\n\tworktreeConfig =\n", worktree: remoteText}, "以最後一項為準": {config: coreText + perTree + "\tworktreeConfig = false\n", worktree: remoteText}, "由引用啟用無效": {config: include("on"), worktree: remoteText, asks: true},
		"沒有版本欄位的啟用": {config: "[core]\n\tbare = false\n" + perTree, worktree: remoteText}, "第 1 版": {config: "[core]\n\trepositoryformatversion = 1\n" + perTree, worktree: remoteText}, "工作樹設定引用": {config: coreText + perTree, worktree: "[include]\n\tpath = has\n", asks: true},

		"條件成立而有遠端": {config: when("gitdir:**", "has"), asks: true}, "條件不成立而有遠端": {config: when("gitdir:/nope/", "has"), asks: true}, "Git 的安裝位置": {config: include("%(prefix)/has"), asks: true},
		"段落沒有結束": {config: coreText + "[remote \"o\"\nurl = x\n", asks: true}, "段落前有空白": {config: coreText + "[ remote \"o\"]\nurl = x\n", asks: true}, "引號沒有結束": {config: coreText + "[user]\n\tname = \"x\n", asks: true}, "不能跳脫的字元": {config: coreText + "[user]\n\tname = \\x\n", asks: true},
		"內容損壞": {config: coreText + "\x00\x00", asks: true}, "引用資料夾": {config: include("refs"), asks: true}, "引用自己": {config: include("loop"), asks: true}, "由家目錄引用自己": {config: include("~/loop"), asks: true}, "引用損壞的檔案": {config: include("bad"), asks: true}, "引用沒有值": {config: coreText + "[include]\n\tpath\n", asks: true},
		"啟用的值損壞": {config: coreText + "[extensions]\n\tworktreeConfig = x\n", asks: true},
	} {
		t.Run(name, func(t *testing.T) {
			l.write(t, ".git/config", c.config)
			os.Remove(filepath.Join(l.root, ".git", "config.worktree"))
			if c.worktree != "" {
				l.write(t, ".git/config.worktree", c.worktree)
			}
			want, wantErr := l.answer()
			if got, err := remoteConfigured(l.root); got != want || (err != nil) != (wantErr != nil) {
				t.Errorf("判斷為 %v %v，Git 為 %v %v", got, err, want, wantErr)
			}
			t.Setenv("PATH", t.TempDir())
			if got, err := remoteConfigured(l.root); (err != nil) != c.asks || err == nil && got != want {
				t.Errorf("不能執行 Git 時判斷為 %v %v，應為 %v，需要 Git 為 %v", got, err, want, c.asks)
			}
		})
	}
}

// 隨機組合各種片段並改動其中的字元，與 git remote 比對。不執行 Git 就判定沒有遠端時，Git 必須也這麼說，否則遺忘的內容會回來。
// 判定有遠端時 Git 不能說沒有，否則沒有遠端的記憶庫會依賴 Git。
func TestRandomConfigsAgreeWithGit(t *testing.T) {
	l := newConfigLibrary(t)
	l.write(t, ".git/config.worktree", remoteText)
	pieces := []string{coreText, remoteText, perTree, "[include]\n", "[includeIf \"gitdir:**\"]\n", "path = has\n", "path = plain\n", "path = \"ha\\\ns\"\n", "[remote \"o\"]", "[remote \"a.b\"]\n", "[remote.x]", "[remote]\n", "[user]",
		"url = x\n", "url=x", " ", "\t", "\n", "\r\n", "\\\n", "\\", "\"", "# ", ";", "=", "a = \"b;c\" ; d\n", "name = [remote \"o\"]\n", "[", "]", "\ufeff", "x"}
	r, path, none := rand.New(rand.NewSource(1)), os.Getenv("PATH"), t.TempDir()
	counts := map[string]int{}
	for range 1500 {
		text := ""
		for range 1 + r.Intn(7) {
			text += pieces[r.Intn(len(pieces))]
		}
		if r.Intn(3) > 0 {
			text = coreText + text
		}
		if r.Intn(4) == 0 {
			at := r.Intn(len(text))
			text = text[:at] + text[at+1:]
		}
		l.write(t, ".git/config", text)
		t.Setenv("PATH", path)
		want, wantErr := l.answer()
		t.Setenv("PATH", none)
		got, err := remoteConfigured(l.root)
		items, parseErr := parseGitConfig([]byte(text))
		empty := parseErr == nil && len(items) == 0 // 看不出原本有沒有遠端
		counts[fmt.Sprintf("Git %v %v，讀檔 %v %v", want, wantErr != nil, got, err != nil)]++
		if err == nil && !empty && (!got && (want || wantErr != nil) || got && !want && wantErr == nil) {
			t.Errorf("Git 為 %v %v，讀檔為 %v：%q", want, wantErr, got, text)
		}
	}
	t.Log(counts)
}
