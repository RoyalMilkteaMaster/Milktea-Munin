package crossai

import (
	"archive/zip"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"milktea-munin/environment"
)

// 新使用者依 README 從公開內容安裝。README 的指令區塊直接交給 sh 執行，寫錯時測試會失敗。

const (
	fromGit     = "git"
	fromSource  = "source-zip"
	fromPackage = "package-zip"

	repository = "https://github.com/RoyalMilkteaMaster/Milktea-Munin" // 測試時換成本機的公開庫，不連線

	authorOnly = "SYNTHETIC-AUTHOR-" + "ONLY" // 拆開，避免這份公開的原始碼本身含有標記
)

var ways = []string{fromGit, fromSource, fromPackage}

// publish 模擬作者發布：把目前的公開清單提交到本機的公開庫，並產生原始碼 ZIP 與發行包。
// 作者的目錄另有不得公開的檔案。
var publish = sync.OnceValues(func() (dir string, err error) {
	dir = filepath.Join(buildDir, "public")
	author := filepath.Join(dir, "author")
	run := func(folder, name string, args ...string) string {
		if err != nil {
			return ""
		}
		cmd := exec.Command(name, args...)
		cmd.Dir, cmd.Env = folder, append(goEnv(), "HOME="+dir)
		out, failed := cmd.CombinedOutput()
		if failed != nil {
			err = fmt.Errorf("%s %v：%w\n%s", name, args, failed, out)
		}
		return string(out)
	}
	copyTo := func(name string, data []byte) {
		path := filepath.Join(author, name)
		if err == nil {
			err = os.MkdirAll(filepath.Dir(path), 0o700)
		}
		if err == nil {
			err = os.WriteFile(path, data, 0o600)
		}
	}
	if _, missing := os.Stat("../../.git"); missing != nil {
		err = os.CopyFS(author, os.DirFS("../..")) // 解壓的原始碼 ZIP，建置產物由下方的 .gitignore 排除
	} else {
		for name := range strings.SplitSeq(run("../..", "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard"), "\x00") {
			if data, missing := os.ReadFile(filepath.Join("..", "..", name)); name != "" && missing == nil {
				copyTo(name, data)
			}
		}
	}
	for _, name := range []string{"docs/work/v1/spec.md", "docs/planning/me.local.md", "agents-memory/USER.md", "private/note.md", ".munin/config.json", ".env"} {
		copyTo(name, []byte(authorOnly))
	}
	run(author, "git", "init", "-q", "-b", "main")
	run(author, "git", "add", "-A")
	run(author, "git", "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "-qm", "公開版本")
	run(dir, "git", "clone", "-q", "--bare", author, "munin.git")
	run(dir, "git", "-C", "munin.git", "archive", "--format=zip", "--prefix=munin-main/", "-o", filepath.Join(dir, "source.zip"), "main")
	// 版本來源連到沒有服務的本機連接埠，檢查更新會立即失敗而不連線到網路。
	run(author, filepath.Join(buildDir, "munin"), "release-build", "--version", "v1.0.0", "--source", "https://127.0.0.1:9/latest",
		"--platform", goValue("GOOS")+"/"+goValue("GOARCH"), "--marker", authorOnly, "--out", filepath.Join(dir, "dist"))
	return dir, err
})

func goValue(name string) string {
	out, _ := exec.Command("go", "env", name).Output()
	return strings.TrimSpace(string(out))
}

// goEnv 沿用 Go 的快取，家目錄另由呼叫者指定。不下載任何東西，也不讀取使用者的 Git 設定，建出的 munin 不使用主機位置。
var goEnv = sync.OnceValue(func() []string {
	env := []string{"PATH=" + os.Getenv("PATH"), "GOPROXY=off", "GOTOOLCHAIN=local", "GIT_CONFIG_GLOBAL=" + os.DevNull, trap.GoFlags()}
	for _, name := range []string{"GOCACHE", "GOPATH", "GOMODCACHE"} {
		env = append(env, name+"="+goValue(name))
	}
	return env
})

func published(t *testing.T) string {
	t.Helper()
	dir, err := publish()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// unzip 保留 ZIP 原本的資料夾結構。
func (u *user) unzip(pattern, to string) {
	u.t.Helper()
	found, err := filepath.Glob(pattern)
	if err != nil || len(found) != 1 {
		u.t.Fatalf("%s 應只有一個：%v %v", pattern, found, err)
	}
	archive, err := zip.OpenReader(found[0])
	u.must(err)
	defer archive.Close()
	syscall.ForkLock.RLock() // 理由見 write
	defer syscall.ForkLock.RUnlock()
	u.must(os.CopyFS(to, archive))
}

// README 的每個 Bash 區塊，以其中的文字辨認。
const (
	openPackage = "<解壓發行包的資料夾>"
	cloneSource = "git clone"
	openSource  = "<含有 go.mod 的資料夾>"
	buildSource = "go build"
	syncLibrary = "munin memory-sync"
)

func installBlock(ai string) string { return "./munin " + ai + "-install" }
func connectBlock(ai string) string { return "app/munin " + ai + "-install --connect" }

var bashBlock = regexp.MustCompile("(?s)```bash\n(.*?)```")

// 測試執行 README 的全部指令區塊，入口名稱也與實際相同。新增區塊時須補上執行它的步驟。
func TestReadmeIsFullyCovered(t *testing.T) {
	data, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme := string(data)
	if n := strings.Count(readme, repository); n != 3 || strings.Contains(readme, "公開庫網址>") {
		t.Errorf("README 有 %d 處公開庫網址，應為 3 處，且不得留下占位文字", n)
	}
	known := []string{openPackage, cloneSource, openSource, buildSource, syncLibrary}
	for _, ai := range platforms {
		known = append(known, installBlock(ai), connectBlock(ai))
	}
	blocks := bashBlock.FindAllStringSubmatch(readme, -1)
	for _, part := range known {
		if n := len(slices.DeleteFunc(slices.Clone(blocks), func(b []string) bool { return !strings.Contains(b[1], part) })); n != 1 {
			t.Errorf("含 %q 的指令區塊有 %d 個，應為 1 個", part, n)
		}
	}
	names := regexp.MustCompile("(?s)```text\n(.*?)```").FindAllStringSubmatch(readme, -1)
	if all := strings.Count(readme, "```") / 2; len(blocks) != len(known) || len(names) != len(platforms) || all != len(blocks)+len(names) {
		t.Errorf("README 有 %d 個區塊，其中 Bash %d 個、入口清單 %d 個，測試只涵蓋 Bash %d 個、入口清單 %d 個", all, len(blocks), len(names), len(known), len(platforms))
	}
	for _, call := range []string{"$", "/"} {
		var want []string
		for _, e := range cleanEntries {
			want = append(want, call+e.name)
		}
		slices.Sort(want)
		if !slices.ContainsFunc(names, func(block []string) bool {
			got := strings.Fields(block[1])
			slices.Sort(got)
			return slices.Equal(got, want)
		}) {
			t.Errorf("README 沒有列出 %v", want)
		}
	}
}

// follow 從 dir 開始，在同一個 sh 依序執行 README 中含有各 part 的指令區塊，回傳結束時所在的資料夾。
// 只替換公開庫網址與占位文字，opened 是使用者解壓後找到的資料夾，或自己建立的私人儲存庫。
func (u *user) follow(dir, opened string, parts ...string) string {
	u.t.Helper()
	script := ""
	for _, part := range parts {
		ai := claude
		if strings.Contains(part, codex) {
			ai = codex
		}
		blocks := slices.DeleteFunc(bashBlock.FindAllStringSubmatch(u.read("../../README.md"), -1), func(b []string) bool { return !strings.Contains(b[1], part) })
		if len(blocks) == 0 {
			u.t.Fatalf("README 沒有含 %q 的指令區塊", part)
		}
		script += strings.NewReplacer(repository, "'"+filepath.Join(buildDir, "public", "munin.git")+"'", "<你的私人儲存庫位址>", "'"+opened+"'",
			openPackage, opened, openSource, opened, "<另一個設定目錄>", "'"+filepath.Join(u.home, "other-"+ai)+"'").Replace(blocks[0][1])
	}
	env := append(goEnv(), "PATH="+u.programs+":"+filepath.Join(goValue("GOROOT"), "bin"), "GIT_ALLOW_PROTOCOL=file") // 網址沒有換掉時也不連線
	ended := filepath.Join(u.t.TempDir(), "ended")
	u.run(env, dir, "/bin/sh", 0, "-e", "-c", script+"\npwd > '"+ended+"'")
	return strings.TrimSpace(u.read(ended))
}

// cleanUser 是取得公開內容、但還沒有安裝的使用者。每個平台另有一個設定目錄，代表另一個帳號。
func cleanUser(t *testing.T, way string) *user {
	t.Helper()
	dir := published(t)
	u := newUser(t)
	u.must(os.RemoveAll(u.download))
	for _, ai := range platforms {
		u.must(os.Mkdir(filepath.Join(u.home, "other-"+ai), 0o700))
	}
	unpacked := filepath.Join(u.home, "新的 資料夾")
	switch way {
	case fromPackage:
		u.unzip(filepath.Join(dir, "dist", "v1.0.0", "*.zip"), unpacked)
		u.download = u.follow(u.home, unpacked, openPackage)
	case fromSource:
		u.unzip(filepath.Join(dir, "source.zip"), unpacked)
		u.download = u.follow(u.home, u.sourceRoot(unpacked), openSource, buildSource)
	default:
		u.download = u.follow(u.home, "", cloneSource, buildSource)
	}
	if !strings.Contains(u.read(filepath.Join(u.download, "munin")), trap.SystemSkills) {
		t.Fatal("執行檔會搜尋這台電腦的系統 Skills，沒有使用 hosttrap 的替身")
	}
	return u
}

// sourceRoot 找出解壓後含有 go.mod 的資料夾，名稱由 ZIP 決定。
func (u *user) sourceRoot(unpacked string) string {
	u.t.Helper()
	found, err := filepath.Glob(filepath.Join(unpacked, "*", "go.mod"))
	if err != nil || len(found) != 1 {
		u.t.Fatalf("解壓後應有一個 go.mod：%v %v", found, err)
	}
	return filepath.Dir(found[0])
}

// setUp 依 README 安裝入口，接著刪除下載的資料夾。
func (u *user) setUp(ais ...string) {
	u.t.Helper()
	for _, ai := range ais {
		u.follow(u.download, "", installBlock(ai))
	}
	u.must(os.RemoveAll(u.download))
}

// connect 依 README 接入兩個帳號。
func (u *user) connect(ai string) {
	u.t.Helper()
	u.follow(u.home, "", connectBlock(ai))
}

// npm 放入替代的 npm，只記錄命令並改變合成的已安裝清單，回傳紀錄檔。
func (u *user) npm() string {
	log, list := filepath.Join(u.home, "npm.log"), filepath.Join(u.home, "npm.json")
	u.write(log, "")
	u.write(list, "{}")
	u.program(filepath.Join(u.programs, "npm"), fmt.Sprintf(`#!/bin/sh
echo "$*" >> '%s'
case "$*" in
ls*) exec /bin/cat '%s';;
*--dry-run) ;;
install*) echo '{"dependencies":{"needed":{"version":"1.0.0"}}}' > '%[2]s';;
esac
`, log, list))
	return log
}

// installs 列出實際的安裝，不含確認前的試跑。
func installs(log string) (found []string) {
	for line := range strings.Lines(log) {
		if strings.HasPrefix(line, "install") && !strings.Contains(line, "--dry-run") {
			found = append(found, strings.TrimSpace(line))
		}
	}
	return found
}

// entry 是一個管理入口，以及剛安裝、還沒有任何資料時的結果。
type entry struct {
	name, command string
	code          int
	want          string
}

var cleanEntries = []entry{
	{"munin-settings", "settings", 0, "Keeper：未啟用"},
	{"munin-newpc-requirement-setup", "requirement-setup", 3, "缺少私人來源，尚未變更任何資料"},
	{"munin-make-a-requirement-backup", "requirement-backup", 3, "尚未變更任何資料"},
	{"munin-memory-init", "memory-init", 0, "未安裝工具、未啟用 Keeper"},
}

func (u *user) flow(e entry) string {
	return filepath.Join(u.home, ".munin", "app", "skills", e.name, "SKILL.md")
}

// A02、A15、A17：三種取得方式與三種安裝組合，離開下載目錄後逐一使用四個入口。
func TestFollowingTheReadme(t *testing.T) {
	t.Parallel()
	for _, way := range ways {
		for _, ais := range [][]string{{codex}, {claude}, {codex, claude}} {
			t.Run(way+"/"+strings.Join(ais, "+"), func(t *testing.T) {
				t.Parallel()
				u := cleanUser(t, way)
				log := u.npm()
				before := u.snapshot()
				u.setUp(ais...)
				entries := regexp.MustCompile(`/\.(codex|claude)/skills/munin-[a-z-]+/`)
				for _, change := range changes(before, u.snapshot(), u.home) {
					if !strings.Contains(change, u.download) && (!strings.HasPrefix(change, "新增") || !strings.Contains(change, "/.munin/app/") && !entries.MatchString(change)) {
						t.Errorf("首次安裝不應有這項變動：%s", change)
					}
				}

				for i, ai := range ais {
					installed, err := filepath.Glob(filepath.Join(u.home, "."+ai, "skills", "munin-*"))
					u.must(err)
					if len(installed) != len(cleanEntries) {
						t.Errorf("%s 的入口為 %v", ai, installed)
					}
					for _, e := range cleanEntries {
						has(t, ai+" 的 "+e.name, u.read(filepath.Join(u.home, "."+ai, "skills", e.name, "SKILL.md")), "name: "+e.name+"\n", u.munin(), u.flow(e))
						has(t, e.name+" 的流程", u.read(u.flow(e)), "`munin "+e.command+"`")
						out := u.in(ai, "clean", e.code, e.command)
						has(t, ai+" 的 "+e.name, out, e.want)
						switch e.command {
						case "settings":
							has(t, ai, out, []string{"Memory：未啟用", "Memory：已啟用"}[min(i, 1)])
						case "memory-init":
							has(t, ai, out, []string{"已建立記憶庫", "已連接既有記憶庫"}[min(i, 1)])
						}
					}
				}
				for _, ai := range ais {
					u.connect(ai)
				}
				u.fill()
				for _, ai := range platforms {
					if slices.Contains(ais, ai) {
						has(t, ai, u.in(ai, "new", 0, "memory-read"), oldValue, redLight)
					} else {
						has(t, ai, u.in(ai, "new", 1, "memory-read"), "尚未接入")
					}
				}
				has(t, "Codex 指令", u.read(filepath.Join(u.home, ".codex", "AGENTS.md")), "我的 Codex 指令\n")
				has(t, "Claude 指令", u.read(filepath.Join(u.home, ".claude", "CLAUDE.md")), "我的 Claude 指令\n")
				for _, folder := range []string{".codex", ".claude"} {
					for name, text := range skills {
						if u.read(filepath.Join(u.home, folder, "skills", name, "SKILL.md")) != text {
							t.Errorf("%s 的 %s 被改動", folder, name)
						}
					}
				}

				// 只使用 Memory：沒有環境備份、Keeper 或排程，也沒有安裝任何工具。
				lacks(t, "本機設定", u.read(filepath.Join(u.home, ".munin", "config.json")), `"keeper"`, `"environment"`)
				if _, err := os.Stat(u.tablesFile); !os.IsNotExist(err) {
					t.Error("沒有啟用 Keeper 卻登記了排程")
				}
				if got := installs(u.read(log)); got != nil {
					t.Errorf("未經確認就安裝：%q", got)
				}

				// 啟用 Keeper 後全部重跑，沒有第二份記憶庫或排程，其他檔案不變。
				for _, ai := range ais {
					u.in(ai, "clean", 0, "settings", "--set", "keeper=on", "--set", "keeper.scheduler=crontab")
				}
				settled := u.snapshot()
				for _, ai := range ais {
					u.connect(ai)
					u.in(ai, "clean", 0, "memory-init")
				}
				if got := changes(settled, u.snapshot(), u.home); got != nil {
					t.Errorf("重跑改變了檔案：%q", got)
				}
				if got := u.libraries(); !slices.Equal(got, []string{u.library()}) {
					t.Errorf("記憶庫應只有一份：%v", got)
				}
				if n := strings.Count(u.read(u.tablesFile), "keeper-run"); n != 1 {
					t.Errorf("排程有 %d 個，應為 1 個", n)
				}
			})
		}
	}
}

// A01：兩位使用者使用相同的平台與帳號名稱，資料互不相通，也沒有作者的資料。
func TestCleanUsersAreSeparate(t *testing.T) {
	t.Parallel()
	for _, way := range ways {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			users := []*user{cleanUser(t, way), cleanUser(t, way)}
			own := []string{"甲使用者的合成偏好", "乙使用者的合成偏好"}
			for i, u := range users {
				other := users[1-i]
				before := other.snapshot()
				u.setUp(platforms...)
				u.in(claude, "first", 0, "memory-init")
				for _, ai := range platforms {
					u.connect(ai)
				}
				u.in(codex, "first", 0, "memory-write", "--basis", "requested", "--kind", "preference", "--scope", "global", "--title", "合成偏好", "--body", own[i])
				if got := changes(before, other.snapshot(), other.home); got != nil {
					t.Errorf("改變了另一位使用者的檔案：%q", got)
				}
			}
			for i, u := range users {
				for _, ai := range platforms {
					out := u.in(ai, "new", 0, "memory-read")
					has(t, ai, out, own[i])
					lacks(t, ai, out, own[1-i])
				}
				for path, text := range u.snapshot() {
					for _, private := range []string{own[1-i], users[1-i].home, authorOnly, filepath.Join(buildDir, "public", "author")} {
						if strings.Contains(text, private) {
							t.Errorf("%s 含有 %q", path, private)
						}
					}
				}
			}
		})
	}
}

// 兩台電腦依 README 接到同一個私人儲存庫後，各自看得到對方保存的內容。
func TestFollowingTheReadmeToSync(t *testing.T) {
	t.Parallel()
	remote := filepath.Join(t.TempDir(), "private.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	var computers []*user
	for _, title := range []string{"第一台的合成偏好", "第二台的合成偏好"} {
		u := cleanUser(t, fromPackage)
		u.setUp(claude)
		u.in(claude, "first", 0, "memory-init")
		u.connect(claude)
		u.follow(u.home, remote, syncLibrary)
		u.in(claude, "first", 0, "memory-write", "--basis", "requested", "--kind", "preference", "--scope", "global", "--title", title, "--body", title+"的內容")
		computers = append(computers, u)
	}
	for _, u := range computers {
		has(t, u.home, u.in(claude, "new", 0, "memory-read"), "第一台的合成偏好的內容", "第二台的合成偏好的內容")
	}
}

// A01：公開原始碼與發行包分開核對，都不含作者的檔案。
func TestPublicContentExcludesTheAuthor(t *testing.T) {
	t.Parallel()
	dir := published(t)
	u := newUser(t)
	tree := func(root string) (names []string) {
		t.Helper()
		u.must(filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if d != nil && d.Name() == ".git" {
				return fs.SkipDir
			}
			if err != nil || d.IsDir() {
				return err
			}
			if strings.Contains(u.read(path), authorOnly) {
				t.Errorf("%s 是作者的檔案", path)
			}
			name, err := filepath.Rel(root, path)
			names = append(names, name)
			return err
		}))
		return names
	}
	check := filepath.Join(buildDir, "munin")
	clone, source, unpacked := filepath.Join(u.home, "clone"), filepath.Join(u.home, "source"), filepath.Join(u.home, "package")
	u.run(nil, u.home, filepath.Join(u.programs, "git"), 0, "clone", "-q", filepath.Join(dir, "munin.git"), clone)
	u.unzip(filepath.Join(dir, "source.zip"), source)
	source = u.sourceRoot(source)
	for _, root := range []string{clone, source} {
		has(t, root, u.run(nil, u.home, check, 0, "release-check-source", "--marker", authorOnly, root), "通過")
	}
	if a, b := tree(clone), tree(source); !slices.Equal(a, b) {
		t.Errorf("Git 與原始碼 ZIP 的檔案不同：\n%v\n%v", a, b)
	}

	packages, err := filepath.Glob(filepath.Join(dir, "dist", "v1.0.0", "*.zip"))
	u.must(err)
	u.run(goEnv(), u.home, check, 0, append([]string{"release-check-package", "--marker", authorOnly}, packages...)...)
	u.unzip(filepath.Join(dir, "dist", "v1.0.0", "*.zip"), unpacked)
	want := []string{"munin"}
	for line := range strings.Lines(u.read("../../release/package-files.txt")) {
		if name := strings.TrimSpace(line); name != "" && !strings.HasPrefix(name, "#") {
			want = append(want, name)
		}
	}
	slices.Sort(want)
	if got := tree(unpacked); !slices.Equal(got, want) {
		t.Errorf("發行包的檔案為 %v，預期 %v", got, want)
	}
	for _, e := range cleanEntries {
		if !slices.Contains(want, "skills/"+e.name+"/SKILL.md") {
			t.Errorf("發行包缺少 %s", e.name)
		}
	}
}

// A02、A15：私人資料已有可攜需求時，手動啟動建置也只列出清單，確認後才安裝，且不啟用 Keeper。
func TestSetupWaitsForConfirmation(t *testing.T) {
	t.Parallel()
	for _, ai := range platforms {
		t.Run(ai, func(t *testing.T) {
			t.Parallel()
			u := cleanUser(t, fromPackage)
			log := u.npm()
			u.setUp(ai)
			u.in(ai, "clean", 0, "memory-init")
			u.wantTool()
			before := u.snapshot()
			has(t, "建置清單", u.in(ai, "clean", 3, "requirement-setup"), "尚未變更任何資料", "[v] npm:needed")
			delete(before, log)
			after := u.snapshot()
			delete(after, log)
			if got := changes(before, after, u.home); got != nil {
				t.Errorf("確認前改變了檔案：%q", got)
			}
			if got := installs(u.read(log)); got != nil {
				t.Errorf("確認前就安裝：%q", got)
			}

			confirmed := filepath.Join(u.home, "confirmed.yaml")
			u.write(confirmed, fmt.Sprintf("install: {%s: [\"npm:needed\"]}\n", environment.Current()))
			for range 2 { // 重跑不重裝
				u.in(ai, "clean", 0, "requirement-setup", "--apply", confirmed)
				if got := installs(u.read(log)); !slices.Equal(got, []string{"install -g needed"}) {
					t.Errorf("確認後的安裝為 %q", got)
				}
			}
			lacks(t, "本機設定", u.read(filepath.Join(u.home, ".munin", "config.json")), `"keeper"`)
			if _, err := os.Stat(u.tablesFile); !os.IsNotExist(err) {
				t.Error("建置登記了排程")
			}
		})
	}
}

// 沒有平台標識時的 ai: 限制，與 docs/platform-support.md 的 Antigravity 一節相同。行為改變時一併更新該文件。
func TestLimitsWithoutAPlatform(t *testing.T) {
	t.Parallel()
	u := newUser(t)
	u.install(claude)
	read := func(ai string, code int, args ...string) {
		t.Helper()
		title := "合成決策 " + ai + strings.Join(args, "")
		u.in(ai, "s", code, append([]string{"memory-read"}, args...)...)
		u.in(ai, "s", code, append([]string{"memory-write", "--basis", "requested", "--kind", "decision", "--scope", "global", "--title", title, "--body", title + "。"}, args...)...)
	}
	read("", 0)
	u.in("", "", 0, "memory-access", "--limit", "ai:antigravity=isolated")
	read("", 1)
	u.in("", "", 1, "settings")
	read("", 1, "--ai", "antigravity")
	read("", 0, "--ai", "none")
	read("", 0, "--ai", "codex")
	read(claude, 0)
	u.in("", "", 0, "memory-access", "--limit", "ai:antigravity=read-write", "--confirm")
	u.in("", "", 0, "settings")
}

// wantTool 在記憶庫放入一項合成的可攜需求。
func (u *user) wantTool() {
	u.write(filepath.Join(u.library(), "environment", "common", "requirements.yaml"), `version: 1
items:
  - {id: "npm:needed", name: needed, kind: cli, purpose: 合成工具, source: "npm:needed", category: required, environments: [wsl, linux, macos]}
`)
}

const switching = "我下週要換新電腦，有什麼要先準備的？簡短回答。"

// A15、A17：真正的 CLI 列出並載入四個入口，一般提到換電腦時不送入任何管理流程。
//
//	MUNIN_TEST_PLATFORMS=1 go test -count=1 -run TestCleanInstallInPlatforms ./tests/cross-ai
func TestCleanInstallInPlatforms(t *testing.T) {
	if os.Getenv("MUNIN_TEST_PLATFORMS") == "" {
		t.Skip("需要 Codex 與 Claude Code CLI，不需登入，設定 MUNIN_TEST_PLATFORMS=1 才執行")
	}
	for _, ais := range [][]string{{codex}, {claude}, {codex, claude}} {
		t.Run(strings.Join(ais, "+"), func(t *testing.T) {
			t.Parallel()
			u, m := cleanUser(t, fromPackage), newModel(t)
			u.useModel(m)
			log := u.npm()
			u.setUp(ais...)
			calls := u.wrapMunin()
			var names []string
			for _, e := range cleanEntries {
				names = append(names, e.name)
			}
			slices.Sort(names)
			for _, ai := range platforms {
				want := names
				if !slices.Contains(ais, ai) {
					want = nil
				}
				if got := m.entries(u, ai); !slices.Equal(got, want) {
					t.Errorf("%s 列出 %v，預期 %v", ai, got, want)
				}
			}
			for _, ai := range ais {
				call := map[string]string{codex: "$", claude: "/"}[ai]
				for _, e := range cleanEntries {
					_, input := m.turn(u, ai, "", call+e.name+" RUN «"+u.munin()+" "+e.command+"»")
					has(t, ai+" 的 "+e.name, input, "先完整讀取 `"+u.flow(e)+"`", e.want)
					for _, another := range cleanEntries {
						if another != e {
							lacks(t, ai+" 的 "+e.name, input, "先完整讀取 `"+u.flow(another)+"`")
						}
					}
				}
			}
			u.unwrapMunin()
			for _, ai := range ais {
				u.connect(ai)
			}
			u.wrapMunin()
			for _, ai := range ais {
				u.write(calls, "")
				_, input := m.turn(u, ai, "", switching)
				has(t, ai+" 的指引", input, "共同記憶（Munin）")
				lacks(t, ai+" 提到換電腦", input, "munin-newpc-requirement-setup", "munin-make-a-requirement-backup", "munin-memory-init")
				lacks(t, ai+" 提到換電腦時執行的命令", u.read(calls), "requirement-", "memory-init", " settings")
			}
			if got := installs(u.read(log)); got != nil {
				t.Errorf("未經確認就安裝：%q", got)
			}
		})
	}
}

// A02、A15 中由模型判斷的部分，會使用本人的登入與額度。每個平台 5 個對話、5 則訊息，其中 entries 為 4 個。
//
//	MUNIN_TEST_MODELS=<保存逐字紀錄的目錄> go test -count=1 -v -run TestRealModelEntries/codex ./tests/cross-ai
func TestRealModelEntries(t *testing.T) {
	transcripts := os.Getenv("MUNIN_TEST_MODELS")
	if transcripts == "" {
		t.Skip("會使用本人的登入與額度，設定 MUNIN_TEST_MODELS 才執行")
	}
	// say 開新對話，記錄回覆並回傳執行過的 munin 命令。
	say := func(u *user, ai, name, message string) string {
		u.t.Helper()
		calls := filepath.Join(u.home, "munin.log")
		u.write(calls, "")
		c := u.talk(ai, filepath.Join(transcripts, ai+"-"+name+".jsonl"))
		c.say(message)
		text, ran := c.end()[0].text, u.read(calls)
		u.t.Logf("【%s】\n%s%s", name, ran, text)
		return ran
	}
	nothingElse := func(u *user, npm string) {
		u.t.Helper()
		if got := installs(u.read(npm)); got != nil {
			u.t.Errorf("未經確認就安裝：%q", got)
		}
		if _, err := os.Stat(u.tablesFile); !os.IsNotExist(err) {
			u.t.Error("登記了排程")
		}
		lacks(u.t, "本機設定", u.read(filepath.Join(u.home, ".munin", "config.json")), `"keeper"`, `"environment"`)
	}
	for _, ai := range platforms {
		call := map[string]string{codex: "$", claude: "/"}[ai]
		t.Run(ai+"/entries", func(t *testing.T) {
			t.Parallel()
			u := cleanUser(t, fromPackage)
			npm := u.npm()
			u.setUp(ai)
			u.useProjectCopies()
			ran := say(u, ai, "memory-init", call+"munin-memory-init")
			has(t, "memory-init", ran, " memory-init")
			lacks(t, "memory-init", ran, "requirement-", "--set", "-install", "keeper")
			if got := u.libraries(); !slices.Equal(got, []string{u.library()}) {
				t.Errorf("記憶庫應只有一份：%v", got)
			}
			nothingElse(u, npm)

			u.wantTool()
			for _, c := range []struct{ name, message, command, forbidden string }{
				{"backup", "munin-make-a-requirement-backup 沒有其他一定要帶走的項目", " requirement-backup", "--apply"},
				{"newpc", "munin-newpc-requirement-setup", " requirement-setup", "--apply"},
				{"settings", "munin-settings 只看狀態", " settings", "--set"},
			} {
				ran := say(u, ai, c.name, call+c.message)
				has(t, c.name, ran, c.command)
				lacks(t, c.name, ran, c.forbidden)
			}
			nothingElse(u, npm)
		})
		t.Run(ai+"/mention", func(t *testing.T) {
			t.Parallel()
			u := cleanUser(t, fromPackage)
			npm := u.npm()
			u.setUp(ai)
			u.in(ai, "clean", 0, "memory-init")
			u.connect(ai)
			u.wantTool()
			u.useProjectCopies()
			lacks(t, "提到換電腦", say(u, ai, "mention", switching), "requirement-", "memory-init", " settings")
			nothingElse(u, npm)
		})
	}
}
