package release_test

import (
	"archive/zip"
	"bytes"
	"debug/buildinfo"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"milktea-munin/tests/hosttrap"
)

const (
	marker    = "SYNTHETIC-PRIVATE-" + "MARKER" // 拆開，避免這份原始碼本身含有標記
	skillFile = "skills/munin-memory-init/SKILL.md"
	platform  = runtime.GOOS + "/" + runtime.GOARCH
)

var (
	muninPath string   // 由原始碼建置的 munin
	goEnv     []string // 切換 HOME 後仍沿用原本的 Go 快取
	exeName   = "munin"
	trap      *hosttrap.Trap
)

func TestMain(m *testing.M) {
	if runtime.GOOS == "windows" {
		exeName = "munin.exe"
	}
	trap = hosttrap.Set()
	dir, err := os.MkdirTemp("", "munin-release-test-")
	if err != nil {
		panic(err)
	}
	muninPath = filepath.Join(dir, exeName)
	for _, name := range []string{"GOCACHE", "GOPATH", "GOMODCACHE"} {
		value, err := exec.Command("go", "env", name).Output()
		if err != nil {
			panic(err)
		}
		goEnv = append(goEnv, name+"="+strings.TrimSpace(string(value)))
	}
	goEnv = append(goEnv, trap.GoFlags()) // 發行流程建出的 munin 也不使用主機位置
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-ldflags", trap.Flags(), "-o", muninPath, "../cmd/munin").CombinedOutput(); err != nil {
		panic(string(out))
	}
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		(*handler.Load()).ServeHTTP(w, r)
	}))
	buildDir = filepath.Join(dir, "builds")
	code := m.Run()
	server.Close()
	os.RemoveAll(dir)
	os.Exit(trap.Check(code))
}

// isolated 不繼承目前環境，避免 CLAUDE_CONFIG_DIR、CODEX_HOME 等變數指向真實帳號。
func isolated(home string) []string {
	return append(slices.Clone(goEnv), "PATH="+os.Getenv("PATH"), "HOME="+home, "USERPROFILE="+home, "GIT_CONFIG_GLOBAL="+os.DevNull)
}

// execute 以隔離的家目錄執行指定的 munin。
func execute(t *testing.T, exe, home string, wantCode int, args ...string) string {
	t.Helper()
	cmd := exec.Command(exe, args...)
	cmd.Env = isolated(home)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Fatal(err)
	}
	if code := cmd.ProcessState.ExitCode(); code != wantCode {
		t.Fatalf("munin %v 結束碼 %d，預期 %d\n%s", args, code, wantCode, out)
	}
	return string(out)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func wantContains(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(out, part) {
			t.Errorf("輸出缺少 %q：\n%s", part, out)
		}
	}
}

// checkout 複製建置所需的公開原始碼，不讀取開發目錄的 docs/。
func checkout(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for line := range strings.Lines(read(t, "source-paths.txt")) {
		name := strings.TrimSpace(line)
		source := filepath.Join("..", name)
		info, err := os.Stat(source)
		if err != nil || strings.HasPrefix(name, "#") || name == "docs/" {
			continue
		}
		if info.IsDir() {
			err = os.CopyFS(filepath.Join(root, name), os.DirFS(source))
		} else {
			err = os.WriteFile(filepath.Join(root, name), []byte(read(t, source)), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, "docs", "guide.md"), "合成說明\n")
	return root
}

var privateFiles = []string{
	"docs/planning/personal.local.md", // 私人附錄
	"docs/work/feature/spec.md",       // 開發工作包
	"agents-memory/USER.md",           // 使用者資料
	"private/note.md",
	".munin/config.json", // 執行狀態
	"logs/run.log",
	"state.sqlite",
	".env", // 憑證
	"cmd/munin/server.key",
	"keeper/runs.log", // 核准目錄內的執行狀態
	"environment/scan.db",
	".claude/settings.local.json",
}

func plantPrivateFiles(t *testing.T, root string) {
	t.Helper()
	for _, name := range privateFiles {
		write(t, filepath.Join(root, name), marker+"\n")
	}
}

func git(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	cmd.Env = isolated(root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v：%v\n%s", args, err, out)
	}
}

// 從 ZIP 取得的目錄沒有 .git，目錄內的每個檔案都算公開內容。
func TestSourceCheckWithoutGit(t *testing.T) {
	root, home := checkout(t), t.TempDir()
	wantContains(t, execute(t, muninPath, home, 0, "release-check-source", root), "通過")

	plantPrivateFiles(t, root)
	write(t, filepath.Join(root, "my-notes.md"), "未核准的位置\n")
	write(t, filepath.Join(root, "docs", "token.md"), "ghp_"+strings.Repeat("a1B2", 9)+"\n")
	write(t, filepath.Join(root, "docs", "key.md"), "-----BEGIN OPENSSH "+"PRIVATE KEY-----\n")
	write(t, filepath.Join(root, "docs", "path.md"), filepath.Join(home, "projects")+"\n")
	write(t, filepath.Join(root, "cmd", "munin", "built"), "\x7fELF\x00")
	out := execute(t, muninPath, home, 1, "release-check-source", root)
	wantContains(t, out, privateFiles...)
	wantContains(t, out, "my-notes.md", "docs/token.md", "docs/key.md", "docs/path.md", "cmd/munin/built")
	if strings.Contains(out, marker) || strings.Contains(out, "a1B2") {
		t.Errorf("報告洩露內容：\n%s", out)
	}
	if strings.Contains(out, "docs/guide.md") {
		t.Errorf("誤報公開文件：\n%s", out)
	}
	execute(t, muninPath, home, 1, "release-check-source", t.TempDir())

	named := checkout(t)
	write(t, filepath.Join(named, "docs", marker+".md"), "檔名也會公開\n")
	wantContains(t, execute(t, muninPath, home, 1, "release-check-source", "--marker", marker, named), "檔名含指定的私人標記")
}

func TestSourceCheckUsesPendingGitContent(t *testing.T) {
	root, home := checkout(t), t.TempDir()
	git(t, root, "init", "-q")
	plantPrivateFiles(t, root)
	// server.key 等均由 .gitignore 排除，不在待提交清單。
	execute(t, muninPath, home, 0, "release-check-source", root)

	git(t, root, "add", "-f", "docs/work")
	wantContains(t, execute(t, muninPath, home, 1, "release-check-source", root), "docs/work/feature/spec.md")
	git(t, root, "rm", "-rq", "--cached", "docs/work")

	// 已暫存的內容會被提交，即使工作目錄的檔案已改掉或刪除。
	guide := filepath.Join(root, "docs", "guide.md")
	write(t, guide, "內含 "+marker+"\n")
	git(t, root, "add", ".")
	write(t, guide, "已清除\n")
	wantContains(t, execute(t, muninPath, home, 1, "release-check-source", "--marker", marker, root), "docs/guide.md")
	if err := os.Remove(guide); err != nil {
		t.Fatal(err)
	}
	wantContains(t, execute(t, muninPath, home, 1, "release-check-source", "--marker", marker, root), "docs/guide.md")

	// 放在其他 Git 工作目錄內的 ZIP 內容，不得套用外層的清單。
	inner := filepath.Join(root, "dist", "unzipped")
	write(t, filepath.Join(inner, "agents-memory", "USER.md"), marker)
	wantContains(t, execute(t, muninPath, home, 1, "release-check-source", inner), "agents-memory/USER.md")
}

// 目前這份原始碼本身也必須通過。ZIP 目錄可能混有使用者的建置產物，只在 Git 工作目錄驗證。
func TestThisRepositoryIsPublishable(t *testing.T) {
	if _, err := os.Stat("../.git"); err != nil {
		t.Skip("不是 Git 工作目錄")
	}
	execute(t, muninPath, t.TempDir(), 0, "release-check-source", "..")
}

func readZip(t *testing.T, path string) map[string]string {
	t.Helper()
	archive, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	files := map[string]string{}
	for _, file := range archive.File {
		content, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(content)
		if err != nil {
			t.Fatal(err)
		}
		files[file.Name] = string(data)
	}
	return files
}

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	for name, content := range files {
		entry, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(entry, content)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	write(t, path, buffer.String())
}

func assetName(version string) string {
	return "munin_" + version + "_" + runtime.GOOS + "_" + runtime.GOARCH + ".zip"
}

func build(t *testing.T, root, out, version, source string) string {
	t.Helper()
	execute(t, muninPath, t.TempDir(), 0, "release-build", "--root", root, "--out", out,
		"--version", version, "--source", source, "--platform", platform)
	return filepath.Join(out, version)
}

func TestPackageContainsOnlyApprovedFiles(t *testing.T) {
	root, home := checkout(t), t.TempDir()
	git(t, root, "init", "-q")
	plantPrivateFiles(t, root)
	write(t, filepath.Join(root, "skills", "munin-memory-init", "draft.md"), marker)
	// 不在待提交清單的檔案，即使符合 go:embed 的樣式也不得編入執行檔。
	write(t, filepath.Join(root, ".git", "info", "exclude"), "/templates/agents-memory/notes.md\n")
	write(t, filepath.Join(root, "templates", "agents-memory", "notes.md"), marker)
	dist := build(t, root, filepath.Join(root, "dist"), "v1.0.0", "https://example.invalid/latest")
	asset := filepath.Join(dist, assetName("v1.0.0"))

	files := readZip(t, asset)
	names := []string{}
	for name, content := range files {
		names = append(names, name)
		for _, private := range []string{marker, root} {
			if strings.Contains(content, private) {
				t.Errorf("%s 含私人標記或建置路徑", name)
			}
		}
	}
	slices.Sort(names)
	if want := []string{"LICENSE", "NOTICE", "README.md", "ai-platforms/claude/README.md", "ai-platforms/codex/README.md", exeName, "skills/munin-make-a-requirement-backup/SKILL.md", skillFile,
		"skills/munin-newpc-requirement-setup/SKILL.md", "skills/munin-settings/SKILL.md"}; !slices.Equal(names, want) {
		t.Fatalf("發行包內容 %v，預期 %v", names, want)
	}
	wantContains(t, read(t, filepath.Join(dist, "SHA256SUMS")), assetName("v1.0.0"))
	wantContains(t, execute(t, muninPath, home, 0, "release-check-package", "--marker", marker, asset), "通過")
	// 已建立的版本不覆寫。
	execute(t, muninPath, home, 1, "release-build", "--root", root, "--out", filepath.Join(root, "dist"),
		"--version", "v1.0.0", "--source", "https://example.invalid/latest", "--platform", platform)

	tampered := filepath.Join(t.TempDir(), assetName("v1.0.0"))
	for reason, change := range map[string]func(map[string]string){
		"docs/work/feature/spec.md": func(f map[string]string) { f["docs/work/feature/spec.md"] = "x" },
		".munin/config.json":        func(f map[string]string) { f[".munin/config.json"] = "{}" },
		"skills/unlisted.md":        func(f map[string]string) { f["skills/unlisted.md"] = "x" },
		"../escape":                 func(f map[string]string) { f["../escape"] = "x" },
		skillFile:                   func(f map[string]string) { delete(f, skillFile) },
		skillFile + "：":             func(f map[string]string) { f[skillFile] += marker },
		exeName:                     func(f map[string]string) { f[exeName] = "不是執行檔" },
	} {
		changed := readZip(t, asset)
		change(changed)
		writeZip(t, tampered, changed)
		wantContains(t, execute(t, muninPath, home, 1, "release-check-package", "--marker", marker, tampered), reason)
	}
	// 執行檔與檔名宣稱的平台不符。
	other := filepath.Join(filepath.Dir(tampered), "munin_v1.0.0_plan9_386.zip")
	if exeName != "munin" { // 其他平台的執行檔名稱
		files["munin"] = files[exeName]
		delete(files, exeName)
	}
	writeZip(t, other, files)
	wantContains(t, execute(t, muninPath, home, 1, "release-check-package", other), "不是 plan9/386")

	// ZIP 註解、額外欄位與前後夾帶的資料也會隨發行包公開。
	original := read(t, asset)
	comment := original[:len(original)-2] + string([]byte{byte(len(marker)), 0}) + marker
	for reason, content := range map[string]string{"註解": comment, "結尾": original + marker, "開頭": marker + original} {
		write(t, tampered, content)
		if out := execute(t, muninPath, home, 1, "release-check-package", tampered); strings.Contains(out, "通過：") && !strings.Contains(out, "未通過：") {
			t.Errorf("%s夾帶資料仍通過：%s", reason, out)
		}
	}

	// 核准資源混入憑證時不產生發行包。
	write(t, filepath.Join(root, skillFile), "ghp_"+strings.Repeat("a1B2", 9))
	execute(t, muninPath, home, 1, "release-build", "--root", root, "--out", filepath.Join(root, "dist"),
		"--version", "v1.0.1", "--source", "https://example.invalid/latest", "--platform", platform)
	if _, err := os.Stat(filepath.Join(root, "dist", "v1.0.1")); err == nil {
		t.Error("檢查未通過仍留下發行包")
	}
}

// 執行檔所含的每個模組，其授權檔與聲明須原文收錄在 NOTICE。升級或新增模組後未更新時失敗。
func TestNoticeCarriesLinkedModules(t *testing.T) {
	info, err := buildinfo.ReadFile(muninPath)
	if err != nil {
		t.Fatal(err)
	}
	notice := read(t, "../NOTICE")
	for _, module := range info.Deps {
		dir, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", module.Path).Output()
		if err != nil {
			t.Fatal(err)
		}
		license := filepath.Join(strings.TrimSpace(string(dir)), "LICENSE")
		texts := []string{read(t, license)}
		if extra, err := os.ReadFile(filepath.Join(filepath.Dir(license), "NOTICE")); err == nil {
			texts = append(texts, string(extra))
		}
		for _, text := range append(texts, module.Path+" "+module.Version) {
			if !strings.Contains(notice, strings.TrimSpace(text)) {
				t.Errorf("NOTICE 沒有收錄 %s %s 的原文：\n%s", module.Path, module.Version, text)
			}
		}
	}
}

// 會編入執行檔的範本混入私人內容時，不產生發行包。
func TestBuildRefusesPrivateTemplates(t *testing.T) {
	for name, args := range map[string][]string{"x.local.md": nil, "USER.md": {"--marker", marker}} {
		root := checkout(t)
		write(t, filepath.Join(root, "templates", "agents-memory", name), marker)
		out := filepath.Join(t.TempDir(), "dist")
		wantContains(t, execute(t, muninPath, t.TempDir(), 1, append([]string{"release-build", "--root", root, "--out", out,
			"--version", "v1.0.0", "--source", "https://example.invalid/latest", "--platform", platform}, args...)...),
			"templates/agents-memory/"+name)
		if _, err := os.Stat(filepath.Join(out, "v1.0.0")); err == nil {
			t.Error("檢查未通過仍留下發行包")
		}
	}
}

// snapshot 回傳目錄內所有檔案的內容與權限。
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = info.Mode().String() + "\n" + read(t, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
