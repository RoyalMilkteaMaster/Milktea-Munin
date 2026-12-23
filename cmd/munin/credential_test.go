package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"milktea-munin/memory"
)

// fixedCredentials 是兩個模組都須認得的固定格式。拆開字面值，發行檢查才不會把這份測試判為含憑證。
var fixedCredentials = []string{
	"-----BEGIN " + "OPENSSH PRIVATE KEY-----", "-----BEGIN PGP MESSAGE-----",
	"ghp_abcdefghijklmnop", "gho_abcdefghijklmnop", "github_pat_abcdefghijklmnop", "glpat-abcdefghijklmnop",
	"xoxb-abcdefghijklmnop", "xoxe-abcdefghijklmnop", "sk-abcdefghijkl", "npm_abcdefghijklmnop", "hf_abcdefghijklmnop",
	"AKIA" + "ABCDEFGHIJKLMNOP", "AIzaabcdefghijklmnop", "eyJhbGciOiJIUzI1NiJ9.e30.x",
	"https://u:pw@example.invalid/x", "https://u:@example.invalid/x", "Bearer abc123", "Ｂearer\u200b abc123",
	// 前段之後才是長字串，或值含「-」「_」而沒有連續 16 個英數字。
	"sk-" + "a1b2c3d4e5f60718293a4b5c6d7e8f90", "sk-proj-" + "abcdefghijklmnop", "sk-proj-" + "aB3dE5f_gH7jK9m-nP2qR4s_tU6vW8x",
	"sk-ant-api03-" + "Zx9Cv8Bn7Mq-aS6dF5gH4j_kL3qW2eR1t", "sk-or-v1-" + "0a1b2c3d4e5f60718293a4b5c6d7e8f9", "sk-aB3dE5f_gH7jK9m-nP2qR4",
	"sk-lf-" + "0a1b2c3d-4e5f-4a7b-8c9d-0e1f2a3b4c5d", "glpat-" + "aB3dE5f_gH7jK9m-nP2q", "glpat-" + "abcdefgh_ijk-lmnop3Q", "glpat-" + "aQ-bcdefgh_ijklmnopq", "AIza" + "SyaB3dE5f_gH7jK9m-nP2qR4s_tU6vW8xY0",
	"ghs_1234567_" + "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9", "github_pat_" + "11ABCDEFG0abcdefghijkl_mnopqrstuvwxyz", "xoxb-" + "123456789012-1234567890123-aB3dE5fgH7jK9mnP2qR4sTuV",
}

// ordinaryNames 與固定格式的開頭相同，但後面是一般字詞，都須放行。拆開字面值的原因同上。
var ordinaryNames = []string{
	"npm_config_cache", "npm_config_userconfig", "HF_HUB_ENABLE_HF_TRANSFER", "hf_home", "glpat-", "sk-learn", "https://example.invalid/a@b", "task-management-overview",
	"sk-learn-tutorials", "sk-web-app", "sk-learn-visualization", "sk-visualization-tools", "sk-Learn-Web-App", "sk-learn_model_zoo",
	"sk-proj-" + "management-dashboard", "sk-learn-2024-tutorials", "sk-learn-python3-notes", "sk-image-3d-viewer", "sk-MyWebApp-notes",
	"ghr_runner_config_file", "GHO_IMPORT_SETTINGS", "github_pat_rotation_schedule", "glpat-rotation-schedule", "xoxb-rotation-schedule",
	"akiachak-school-site", "aizawa-lab-website",
}

// 固定格式的憑證只有一份清單，記憶與可攜需求的結果須一致。
func TestFixedCredentialsAreTheSameEverywhere(t *testing.T) {
	apply := func(t *testing.T, code int, text string) string {
		m := newMachine(t, apt("ripgrep", "14.1.0"))
		return m.apply(code, `items: [{id: apt:ripgrep, purpose: '`+text+"', category: required}]")
	}
	for _, text := range fixedCredentials {
		t.Run(text, func(t *testing.T) {
			out := apply(t, exitFailed, text)
			wantContains(t, out, "疑似含憑證")
			wantLacks(t, out, text)
			newMemory(t)
			out = remember(t, exitUsage, preference("例", text, "--not-secret")...)
			wantContains(t, out, "固定格式")
			wantLacks(t, out, text)
		})
	}
	for _, text := range ordinaryNames {
		t.Run(text, func(t *testing.T) {
			apply(t, exitOK, text)
			newMemory(t)
			remember(t, exitOK, preference("例", text)...)
		})
	}
}

// 手動寫進檔案的明確憑證不供應給 AI，改列缺口。只提到標示詞的一般說明照常供應。
func TestReadingWithholdsExplicitCredentials(t *testing.T) {
	const ask = "先向使用者說明"
	commands := map[string][]string{
		"memory-read":   {"memory-read"},
		"memory-check":  {"memory-check", "部署"},
		"memory-search": {"memory-search", "--budget", "2000", "部署"},
	}
	for name, args := range commands {
		for i, secret := range append([]string{"密碼：hunter", "token 是 abc123"}, fixedCredentials...) {
			t.Run(fmt.Sprintf("%s/%d", name, i), func(t *testing.T) { // 名稱會成為專案的路徑，不能含憑證
				t.Log(secret)
				f := newReadFixture(t)
				f.add(t, "lessons/red/data.md", lesson(50, "red", "部署紅燈", `"global"`, "正文甲 "+secret))
				before := snapshot(t, f.library)
				out := munin(t, exitOK, args...)
				wantContains(t, out, "紅燈", "lessons/red/data.md", "m-0000000000000032", "移除", ask)
				wantLacks(t, out, secret, "正文甲", "部署紅燈")
				if name != "memory-search" { // 同一檔案的其他紅燈照常提供
					wantContains(t, out, "先在副本驗證。")
				}
				wantSame(t, before, snapshot(t, f.library))
			})
		}
	}

	t.Run("各欄位與手寫內容", func(t *testing.T) {
		const secret = "ghp_abcdefghijklmnop"
		for name, text := range map[string]string{
			"標題": lesson(50, "red", "部署 "+secret, `"global"`, "正文"),
			"原因": strings.Replace(lesson(50, "red", "部署", `"global"`, "正文"), "部署的原因", secret, 1),
			"例外": strings.Replace(lesson(50, "red", "部署", `"global"`, "正文"), "部署的例外", secret, 1),
			"來源": strings.Replace(lesson(50, "red", "部署", `"global"`, "正文"), "user:2026-01-05", "user:"+secret, 1),
			"範圍": lesson(50, "red", "部署", `"domain:`+secret+`"`, "正文"),
			"識別": strings.Replace(lesson(50, "red", "部署", `"global"`, "正文"), "m-0000000000000032", secret, 1),
			"狀態": strings.Replace(lesson(50, "red", "部署 "+secret, `"global"`, "正文"), `"active"`, `"actve"`, 1),
			"手寫": "## 部署\n" + secret + "\n",
			"續行": "## 部署\n密碼：\nhunter\n",
		} {
			for _, args := range commands {
				t.Run(name+"/"+args[0], func(t *testing.T) {
					f := newReadFixture(t)
					f.add(t, "lessons/red/x.md", text)
					out := munin(t, exitOK, args...)
					wantLacks(t, out, secret, "hunter")
					if name != "狀態" || args[0] != "memory-search" {
						wantContains(t, out, "lessons/red/x.md", ask)
					}
				})
			}
		}
	})

	t.Run("檔名含憑證", func(t *testing.T) {
		const secret = "ghp_abcdefghijklmnop"
		f := newReadFixture(t)
		f.add(t, "lessons/red/"+secret+".md", lesson(50, "red", "部署", `"global"`, "正文"))
		write(t, filepath.Join(f.library, "lessons", "red", "glpat-abcdefghijklmnop.md"), "## 壞掉\n<!-- munin {\"id\": -->\n")
		for _, args := range commands {
			out := munin(t, exitOK, args...)
			wantContains(t, out, "檔名疑似含憑證", ask)
			wantLacks(t, out, secret, "glpat-")
		}
	})

	t.Run("隔離時仍指出檔案", func(t *testing.T) {
		f := newReadFixture(t)
		f.add(t, "lessons/red/x.md", lesson(50, "red", "部署", `"global"`, "密碼：hunter"))
		f.add(t, "lessons/red/b.md", lesson(51, "red", "別案", `"project:`+f.idB+`"`, "密碼：other"))
		memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
		out := munin(t, exitOK, "memory-read")
		wantContains(t, out, "lessons/red/x.md")
		wantLacks(t, out, "b.md", "hunter", "other")
	})

	t.Run("續讀與深度查找", func(t *testing.T) {
		f := newReadFixture(t)
		old := item(50, "部署紀錄", "decision", `"global"`, "archived", "", "密碼：hunter")
		f.add(t, "archive/x.md", old)
		version := memory.ParseDocument([]byte(old)).Entries()[0].Version()[:8]
		for _, args := range [][]string{{"--deep", "部署紀錄"}, {"--deep", "--continue", version + ":0"}} {
			out := munin(t, exitOK, append([]string{"memory-search"}, args...)...)
			wantContains(t, out, "archive/x.md", "移除")
			wantLacks(t, out, "hunter", "部署紀錄")
		}
	})

	t.Run("封存、待確認與歷史內容沒有要求追溯時只計入筆數", func(t *testing.T) {
		for name, text := range map[string]string{
			"archive/x.md":     lesson(50, "red", "部署紀錄", `"global"`, "密碼：hunter"),
			"history/x.md":     lesson(50, "red", "部署紀錄", `"global"`, "密碼：hunter"),
			"lessons/red/x.md": strings.Replace(lesson(50, "red", "部署紀錄", `"global"`, "密碼：hunter"), `"active"`, `"archived"`, 1),
			"lessons/red/y.md": strings.Replace(lesson(50, "red", "部署紀錄", `"global"`, "密碼：hunter"), `"active"`, `"pending"`, 1),
			"archive/z.md":     lesson(50, "red", "部署紀錄", `"projct:p-x"`, "正文"), // 適用範圍無法辨識
		} {
			f := newReadFixture(t)
			f.add(t, name, text)
			out := munin(t, exitOK, "memory-search", "部署紀錄")
			wantContains(t, out, "1 筆在封存、待確認或歷史索引中相符", "沒有找到相符的有效記憶")
			wantLacks(t, out, "缺口", name, "m-0000000000000032", "必讀", ask, "hunter")
			out = munin(t, exitOK, "memory-search", "--deep", "部署紀錄") // 追溯時說明缺口，但不是現在的必要規則
			wantContains(t, out, "缺口", "未提供", "除上列缺口外")
			wantLacks(t, out, "必讀", ask, "hunter")
		}
	})

	t.Run("有缺口時不說沒有適用的規則", func(t *testing.T) {
		newMemory(t)
		library := os.Getenv("HOME") + "/agents-memory"
		write(t, library+"/lessons/red/x.md", lesson(50, "red", "部署", `"global"`, "密碼：hunter"))
		os.Remove(library + "/PREFERENCES.md")
		for _, args := range commands {
			out := munin(t, exitOK, args...)
			wantContains(t, out, "必讀的紅燈教訓未提供", ask, "除上列缺口外，沒有")
			wantLacks(t, out, "\n沒有適用", "\n沒有找到")
		}
	})

	t.Run("本機限定的內容未提供時不以可同步的舊值代替", func(t *testing.T) {
		f := newReadFixture(t)
		f.add(t, "PREFERENCES.md", item(50, "縮排", "preference", `"global"`, "active", "", "可同步值"))
		f.add(t, "private/PREFERENCES.md", item(51, "縮排", "preference", `"global"`, "active", "", "密碼：hunter"))
		out := munin(t, exitOK, "memory-read")
		wantContains(t, out, "private/PREFERENCES.md", "移除")
		wantLacks(t, out, "可同步值", "hunter", ask) // 偏好不是必要規則
	})

	t.Run("待確認等級照常供應", func(t *testing.T) {
		f := newReadFixture(t)
		f.add(t, "lessons/red/data.md", lesson(50, "red", "部署紅燈", `"global"`, "密碼存在管理員，Token 用量與 hotkey: Ctrl+K 的說明，先確認 Cookie 是否過期"))
		for _, args := range commands {
			out := munin(t, exitOK, args...)
			wantContains(t, out, "部署紅燈", "密碼存在管理員", "hotkey: Ctrl+K")
			wantLacks(t, out, "移除", ask)
		}
	})

	t.Run("範本不受影響", func(t *testing.T) {
		newMemory(t)
		if out := munin(t, exitOK, "memory-read"); strings.Contains(out, "缺口") && strings.Contains(out, "憑證") {
			t.Errorf("範本被當成憑證：\n%s", out)
		}
	})
}

// 一律拒絕的內容在共用寫入處擋下。各路徑都不能寫入任何檔案，包含本機設定。
func TestNoWritePathStoresExplicitCredentials(t *testing.T) {
	for i, secret := range append([]string{"密碼：hunter", "token 是 abc123"}, fixedCredentials...) {
		t.Run(fmt.Sprint(i), func(t *testing.T) { // 名稱會成為專案的路徑，不能含憑證
			t.Log(secret)
			f := newReadFixture(t)
			other := newProject(t, filepath.Join(f.home, "丙"), "丙")
			private := newProject(t, filepath.Join(f.home, "丁"), "丁")
			id := idIn(t, munin(t, exitOK, "project-update", "--dir", private, "--progress", "開始"))
			overview := filepath.Join(f.library, "private", "project-overviews", id+".md")
			if err := os.MkdirAll(filepath.Dir(overview), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(f.library, "project-overviews", id+".md"), overview); err != nil {
				t.Fatal(err)
			}
			seenA, seenPrivate := seen(t, f.a), seen(t, private)
			before := snapshot(t, f.home)
			refused := func(out string) {
				t.Helper()
				wantContains(t, out, "任何參數都不能放行")
				wantLacks(t, out, secret, "hunter")
				wantSame(t, before, snapshot(t, f.home))
			}

			for _, field := range []string{"--name", "--summary", "--progress"} {
				refused(munin(t, exitUsage, "project-update", "--dir", other, field, secret))
				refused(munin(t, exitUsage, "project-update", "--dir", f.a, "--seen", seenA, field, secret))
				refused(munin(t, exitUsage, "project-update", "--dir", private, "--seen", seenPrivate, field, secret))
			}
			refused(munin(t, exitUsage, "project-update", "--dir", f.a, "--seen", seenA, "--state", "已完成", "--basis", secret))

			for _, more := range [][]string{nil, {"--private"}} {
				refused(remember(t, exitUsage, preference("例", secret, append(more, "--not-secret", "--confirm")...)...))
			}

			// 直接呼叫共用寫入處，之後新增的寫入功能也由此受到保護。
			for _, name := range []string{"a.md", "private/a.md"} {
				for field, set := range map[string]func(*memory.Entry){
					"標題": func(e *memory.Entry) { e.Title = secret },
					"正文": func(e *memory.Entry) { e.Body = secret },
					"原因": func(e *memory.Entry) { e.Reason = secret },
					"例外": func(e *memory.Entry) { e.Exceptions = []string{secret} },
					"來源": func(e *memory.Entry) { e.Sources = []string{secret} },
				} {
					e := memory.Entry{ID: "m-0000000000000001", Title: "例", Body: "正文", Kind: "rule", Scope: []string{"global"}, Status: "active"}
					set(&e)
					err := memory.SaveEntry(filepath.Join(f.home, ".munin"), filepath.Join(f.library, filepath.FromSlash(name)), "", e)
					var explicit *memory.SecretError
					if !errors.As(err, &explicit) {
						t.Fatalf("%s的%s：%v", name, field, err)
					}
					refused(err.Error())
					if err := memory.ParseDocument(nil).Put(e); !errors.As(err, &explicit) {
						t.Errorf("Put 未拒絕%s：%v", field, err)
					}
				}
			}
		})
	}
	// 共用寫入處不負責詢問，只提到標示詞的內容可以寫入。
	f := newReadFixture(t)
	munin(t, exitOK, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--progress", "密碼重設頁完成，Token 用量待查")
	// 建議須在這個命令可行：沒有 --not-secret，拿掉符號後即可保存。
	out := munin(t, exitUsage, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--progress", "Token：500 以內")
	wantContains(t, out, "拿掉標示詞後面的冒號")
	wantLacks(t, out, "--not-secret")
	munin(t, exitOK, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--progress", "Token 500 以內")
}

// B12：值裡的「/」會把路徑拆開，片段沒有標示就認不出來，因此衍生或保存以前要檢查完整的輸入。
// 命令與參數由程式列舉，新增的命令沒有列入時測試失敗，新增的參數自動受檢。
func TestNoInputIsDerivedOrSavedUnchecked(t *testing.T) {
	base := map[string][]string{ // 讓命令走到保存的最少參數，受檢的參數加在後面
		"memory-init": {"--confirm"}, "memory-access": {"--confirm"}, "memory-read": nil, "memory-check": nil, "memory-search": {"例"},
		"memory-write": preference("例", "正文"), "memory-pending": nil, "memory-policy": {"--strategy", "auto", "--layer", "project"},
		"project-show": nil, "project-update": nil,
	}
	option := regexp.MustCompile(`(?m)^  -([a-z-]+) \S`) // 沒有值的開關不列入
	for kind, secret := range map[string]string{"私鑰": "-----BEGIN " + "PRIVATE KEY-----\nU1lOVEh/VElDVEVTVA==", "標示詞": "password=U1lOVEh/VElDVEVTVA"} {
		// 測試名稱會成為暫存目錄的路徑，不含憑證標示詞才不會影響結果。
		t.Run(kind, func(t *testing.T) {
			for name := range commands {
				if !maskSecrets(name) {
					continue
				}
				args, listed := base[name]
				if !listed {
					t.Errorf("%s 沒有列入檢查", name)
				}
				options := option.FindAllStringSubmatch(munin(t, exitUsage, name, "-h"), -1)
				if len(options) == 0 && name != "memory-read" {
					t.Errorf("%s 沒有列出參數", name)
				}
				var tries [][]string
				for _, m := range options {
					for _, form := range []string{"%s", "project:%s", "account:%s=read-only"} {
						tries = append(tries, append(slices.Clone(args), "--"+m[1], fmt.Sprintf(form, secret)))
					}
				}
				home := newUser(t)
				t.Setenv("MUNIN_EPHEMERAL", "0")
				if name != "memory-init" {
					memoryInit(t, exitOK)
				}
				work := t.TempDir()
				if os.MkdirAll(filepath.Join(work, secret), 0o700) != nil {
					t.Skip("檔案系統不接受這個名稱")
				}
				check := func(args []string) {
					t.Helper()
					var out bytes.Buffer
					code := run(args, &out, &out)
					for path, content := range snapshot(t, home) {
						if text := path + content; strings.Contains(text, "U1lO") || strings.Contains(text, "VElD") {
							t.Fatalf("%q 結束碼 %d，憑證寫入 %s", args, code, path)
						}
					}
					if strings.Contains(out.String(), "U1lO") || strings.Contains(out.String(), "VElD") {
						t.Fatalf("%q 結束碼 %d，輸出含憑證：\n%s", args, code, out.String())
					}
				}
				t.Chdir(work)
				for _, try := range tries {
					check(append([]string{name}, try...))
				}
				t.Chdir(filepath.Join(work, secret)) // 沒有指定路徑時使用目前的工作目錄
				check(append([]string{name}, args...))
				if name == "memory-init" || name == "memory-access" {
					check(append(append([]string{name}, args...), map[string]string{"memory-init": "--data-root", "memory-access": "--ephemeral-dir"}[name], "sub"))
				}
			}
		})
	}
}

// B12：被擋下時說明原因，不變更任何資料。解析連結與工作樹後才出現的路徑也算。讀取與保存記憶不使用路徑的內容，照常執行。
func TestRefusedPathsExplainWhy(t *testing.T) {
	home := newUser(t)
	t.Setenv("MUNIN_EPHEMERAL", "0")
	memoryInit(t, exitOK)
	remember(t, exitOK, "--basis", "requested", "--kind", "rule", "--scope", "global", "--title", "部署規則", "--body", "先備份")
	secret := filepath.Join(t.TempDir(), "password=U1lOVEh", "VElDVEVTVA")
	repo := newRepo(t, secret, "甲", "https://git.example.invalid/team/a.git")
	id := idIn(t, munin(t, exitOK, "project-update", "--dir", copyDir(t, repo, filepath.Join(t.TempDir(), "甲"))))
	remember(t, exitOK, "--basis", "requested", "--kind", "rule", "--scope", "project:"+id, "--title", "部署順序", "--body", "先通知")
	links, worktree := t.TempDir(), filepath.Join(t.TempDir(), "tree")
	link, plain, named := filepath.Join(links, "link"), filepath.Join(links, "plain"), filepath.Join(links, "password=U1lOVEh")
	for link, target := range map[string]string{
		link: repo, plain: newProject(t, filepath.Join(filepath.Dir(secret), "無 Git"), "乙"), named: newProject(t, filepath.Join(links, "乙"), "乙"),
	} {
		if os.Symlink(target, link) != nil {
			t.Skip("無法建立符號連結")
		}
	}
	gitIn(t, repo, "worktree", "add", "-q", "-b", "feature", worktree)

	before := snapshot(t, home)
	for _, args := range [][]string{
		{"project-show", "--dir", repo}, {"project-show", "--dir", link}, {"project-show", "--dir", worktree},
		{"project-show", "--dir", plain}, {"project-show", "--dir", named},
		{"project-update", "--dir", repo}, {"project-update", "--dir", link}, {"project-update", "--dir", worktree, "--new", "--name", "甲"},
		{"memory-access", "--ephemeral-dir", repo}, {"memory-access", "--limit", "account:password=U1lOVEh=isolated"},
		{"memory-policy", "--strategy", "auto", "--layer", "project", "--project", "password=U1lOVEh"},
	} {
		out := munin(t, exitUsage, args...)
		wantContains(t, out, "輸入不符", "未變更", "任何參數都不能放行", "「password」")
		wantLacks(t, out, "U1lO", "VElD")
	}
	wantSame(t, before, snapshot(t, home))

	t.Chdir(repo)
	munin(t, exitUsage, "project-show")
	munin(t, exitUsage, "project-update")
	wantSame(t, before, snapshot(t, home))
	for _, args := range [][]string{{"memory-read"}, {"memory-check", "部署"}, {"memory-search", "部署"}} {
		wantContains(t, munin(t, exitOK, args...), "先備份", "先通知") // 仍認得專案，不缺少它的規則
	}
	remember(t, exitOK, preference("例", "正文")...)

	// 目錄名稱只是開頭與固定格式相同時照常使用，真正的形狀仍被拒。
	wantContains(t, munin(t, exitOK, "project-update", "--dir", newProject(t, filepath.Join(links, "sk-learn-tutorials"), "丙")), "專案：sk-learn-tutorials（")
	munin(t, exitUsage, "project-update", "--dir", newProject(t, filepath.Join(links, "sk-proj-"+"aB3dE5f_gH7jK9m-nP2qR4s_tU6vW8x"), "丁"))

	other := newUser(t)
	wantContains(t, memoryInit(t, exitUsage, "--data-root", filepath.Join(secret, "庫"), "--confirm"), "輸入不符", "未變更", "任何參數都不能放行")
	wantSame(t, map[string]string{}, snapshot(t, other))
}

// 手動寫進概覽或當日摘要的憑證，project-show 不顯示，project-update 不沿用也不留下部分變更。
func TestProjectCommandsHideHandEditedCredentials(t *testing.T) {
	f := newReadFixture(t)
	path := filepath.Join(f.library, "project-overviews", f.idA+".md")
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, edited := range map[string]string{
		"正文": strings.Replace(string(good), "甲簡介", "密碼：hunter", 1),
		"標題": strings.Replace(string(good), "## 甲", "## 甲 密碼：hunter", 1),
		"來源": strings.Replace(string(good), `"sources":[`, `"sources":["user:密碼：hunter",`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			write(t, path, edited)
			for _, args := range [][]string{{"--dir", f.a}, {"--project", f.idA}} {
				out := munin(t, exitOK, append([]string{"project-show"}, args...)...)
				wantContains(t, out, f.idA+".md", "未提供", "移除", "版本：")
				wantLacks(t, out, "hunter", "甲進度")
			}
			before := snapshot(t, f.home)
			out := munin(t, exitNeedsConfirm, "project-update", "--dir", f.a, "--progress", "新進度") // 未提供版本時列出現況
			out += munin(t, exitUsage, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--progress", "新進度")
			wantContains(t, out, "既有概覽")
			// 原位置不存在時，另一個目錄的歸屬詢問會引用概覽標題。
			copyOf := newProject(t, filepath.Join(t.TempDir(), "丙"), "丙")
			out += munin(t, exitNeedsConfirm, "project-update", "--dir", f.a, "--new")
			if name == "標題" {
				if err := os.Rename(f.a, f.a+"-moved"); err != nil {
					t.Fatal(err)
				}
				question := munin(t, exitNeedsConfirm, "project-show", "--dir", copyOf)
				if err := os.Rename(f.a+"-moved", f.a); err != nil {
					t.Fatal(err)
				}
				wantContains(t, question, f.idA)
				_, candidates, _ := strings.Cut(question, "可能是：") // 前面是使用者自己的目錄
				out += candidates
			}
			wantLacks(t, out, "hunter")
			wantSame(t, before, snapshot(t, f.home))
		})
	}
	// 以新內容取代含憑證的欄位後即可更新。
	write(t, path, strings.Replace(string(good), "甲簡介", "密碼：hunter", 1))
	wantContains(t, munin(t, exitOK, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--summary", "新簡介"), "新簡介", "甲進度")

	daily := filepath.Join(f.library, "daily", now().Format("2006-01-02")+".md")
	data, err := os.ReadFile(daily)
	if err != nil {
		t.Fatal(err)
	}
	write(t, daily, strings.Replace(string(data), "- 甲進度", "- 密碼：hunter", 1))
	other := filepath.Join(f.home, "搬移後")
	if err := os.Rename(f.a, other); err != nil {
		t.Fatal(err)
	}
	version := versionID.FindString(munin(t, exitOK, "project-show", "--project", f.idA))
	before := snapshot(t, f.home)
	wantLacks(t, munin(t, exitUsage, "project-update", "--dir", other, "--project", f.idA, "--seen", version, "--progress", "新進度"), "hunter")
	wantSame(t, before, snapshot(t, f.home)) // 位置對照也沒有變更
}
