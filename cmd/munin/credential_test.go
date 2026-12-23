package main

import (
	"errors"
	"os"
	"path/filepath"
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
	for _, text := range []string{"npm_config_cache", "npm_config_userconfig", "HF_HUB_ENABLE_HF_TRANSFER", "hf_home", "glpat-", "sk-learn", "https://example.invalid/a@b", "task-management-overview"} {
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
		for _, secret := range append([]string{"密碼：hunter", "token 是 abc123"}, fixedCredentials...) {
			t.Run(name+"/"+secret, func(t *testing.T) {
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
	for _, secret := range append([]string{"密碼：hunter", "token 是 abc123"}, fixedCredentials...) {
		t.Run(strings.TrimLeft(secret, "-"), func(t *testing.T) { // 名稱會成為暫存目錄的路徑，有起始標記時位置以後都不顯示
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
			// 另一個同名目錄的歸屬詢問會引用概覽標題。
			copyOf := newProject(t, filepath.Join(t.TempDir(), "甲 密碼：hunter"), "甲")
			out += munin(t, exitNeedsConfirm, "project-update", "--dir", f.a, "--new")
			if name == "標題" {
				question := munin(t, exitNeedsConfirm, "project-show", "--dir", copyOf)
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
