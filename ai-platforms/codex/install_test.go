package codex

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	wanted = "munin-settings"
	about  = "description: 合成\n"
	folder = "folder" // Codex 改用資料夾名稱
)

// invalid 不是有效的 YAML，但 Codex 會自行修補後載入。
const invalid = "description: 用途: 說明\n"

func header(body string) string { return "---\n" + body + "---\n內文\n" }

// codex 是實際的 Codex 顯示的名稱，空字串表示不載入。
// stricter 表示 Codex 不載入，但修正後就會重複，因此仍然提示。
var skillFiles = []struct {
	about, text, codex string
	stricter           bool
}{
	{about: "一般", text: header("name: munin-settings\n" + about), codex: wanted},
	{about: "雙引號鍵", text: header("\"name\": munin-settings\n" + about), codex: wanted},
	{about: "單引號鍵", text: header("'name': munin-settings\n" + about), codex: wanted},
	{about: "鍵含跳脫字元", text: header("\"n\\x61me\": munin-settings\n" + about), codex: wanted},
	{about: "明示鍵", text: header("? name\n: munin-settings\n" + about), codex: wanted},
	{about: "鍵後有空格", text: header("name : munin-settings\n" + about), codex: wanted},
	{about: "雙引號值", text: header("name: \"munin-settings\"\n" + about), codex: wanted},
	{about: "單引號值", text: header("name: 'munin-settings'\n" + about), codex: wanted},
	{about: "值含跳脫字元", text: header("name: \"munin\\x2dsettings\"\n" + about), codex: wanted},
	{about: "值含 Unicode 跳脫字元", text: header("name: \"munin\\u002dsettings\"\n" + about), codex: wanted},
	{about: "摺疊區塊", text: header("name: >-\n  munin-settings\n" + about), codex: wanted},
	{about: "區塊符號後有註解", text: header("name: >- # 註解\n  munin-settings\n" + about), codex: wanted},
	{about: "保留換行的區塊", text: header("name: |\n  munin-settings\n" + about), codex: wanted},
	{about: "指定縮排的區塊", text: header("name: >2-\n  munin-settings\n" + about), codex: wanted},
	{about: "值在下一行", text: header("name:\n  munin-settings\n" + about), codex: wanted},
	{about: "註解", text: header("# 說明: 註解\nname: munin-settings # 註解\n" + about), codex: wanted},
	{about: "流式對映", text: header("{name: munin-settings, description: 合成}\n"), codex: wanted},
	{about: "多行流式對映", text: header("{\n \"name\": \"munin-settings\",\n description: 合成 }\n"), codex: wanted},
	{about: "整體縮排", text: header("  name: munin-settings\n  " + about), codex: wanted},
	{about: "標籤", text: header("!!str name: !!str munin-settings\n" + about), codex: wanted},
	{about: "錨點", text: header("name: &x munin-settings\n" + about), codex: wanted},
	{about: "錨點與別名", text: header("x: &a munin-settings\nname: *a\n" + about), codex: wanted},
	{about: "別名作為鍵", text: header("x: &a name\n*a : munin-settings\n" + about), codex: wanted},
	{about: "多餘空白", text: header("name: \"  munin-settings\u00a0 \"\n" + about), codex: wanted},
	{about: "CRLF", text: strings.ReplaceAll(header("\"name\": munin-settings\n"+about), "\n", "\r\n"), codex: wanted},
	{about: "分隔線有空白", text: " --- \nname: munin-settings\n" + about + "---\u00a0", codex: wanted},

	{about: "修補：一般", text: header("name: munin-settings\n" + invalid), codex: wanted},
	{about: "修補：雙引號鍵", text: header(invalid + "\"name\": munin-settings\n"), codex: wanted},
	{about: "修補：跳脫字元", text: header("name: \"munin\\x2dsettings\"\n" + invalid), codex: wanted},
	{about: "修補：區塊", text: header("name: >-\n  munin-settings\n" + invalid), codex: wanted},
	{about: "修補：別名", text: header("x: &a \"munin\\x2dsettings\"\nname: *a\n" + invalid), codex: wanted},
	{about: "修補：明示鍵", text: header("? \"n\\x61me\"\n: munin-settings\n" + invalid), codex: wanted},
	{about: "修補：多行流式對映", text: header("{\n\"name\": \"munin\\x2dsettings\",\n" + invalid + "}\n"), codex: wanted},
	{about: "修補：註解含冒號", text: header("name: munin-settings # 註: 解\n" + invalid), codex: wanted},
	{about: "修補：巢狀欄位", text: header("name: munin-settings\nmetadata:\n  short-description: 用途: 說明\n" + about), codex: wanted},
	{about: "修補：其他欄位", text: header("name: munin-settings\nargument-hint: [a] [b]\n" + about), codex: wanted},
	{about: "修補：保留字元", text: header("name: munin-settings\ndescription: @合成\n"), codex: wanted},
	{about: "修補：CRLF", text: strings.ReplaceAll(header("name: munin-settings\n"+invalid), "\n", "\r\n"), codex: wanted},

	{about: "名稱含冒號", text: header("name: munin-settings: x\n" + about), codex: "munin-settings: x"},
	{about: "多行文字", text: header("name: munin-settings\n  x\n" + about), codex: "munin-settings x"},
	{about: "數字", text: header("name: 1_000\n" + about), codex: "1_000"},
	{about: "名稱是對映", text: header("name: {munin-settings: x}\n" + about), codex: "{munin-settings: x}"},
	{about: "沒有名稱", text: header(about), codex: folder},
	{about: "沒有名稱且需修補", text: header(invalid), codex: folder},
	{about: "名稱為 null", text: header("name: ~\n" + about), codex: folder},
	{about: "名稱寫成 null", text: header("name: null\n" + about), codex: folder},
	{about: "名稱為空", text: header("name: \" \"\n" + about), codex: folder},
	{about: "大小寫不同的鍵", text: header("Name: munin-settings\n" + about), codex: folder},
	{about: "巢狀的 name", text: header("metadata:\n  name: munin-settings\n" + about), codex: folder},
	{about: "合併鍵", text: header("b: &b {name: munin-settings}\n<<: *b\n" + about), codex: folder},
	{about: "內文的 name", text: header(about) + "name: munin-settings\n", codex: folder},

	{about: "BOM", text: "\ufeff" + header("name: munin-settings\n"+about)},
	{about: "沒有結尾分隔線", text: "---\nname: munin-settings\n" + about},
	{about: "分隔線後有註解", text: "--- # x\nname: munin-settings\n" + about + "---\n"},
	{about: "名稱是清單", text: header("name: [munin-settings]\n" + about)},
	{about: "不是對映", text: header("- name: munin-settings\n")},
	{about: "空白", text: header("\n")},
	{about: "無法解析且與入口無關", text: header("name: other\ndescription: \"合成\n")},
	{about: "無法解析", text: header("name: munin-settings\ndescription: \"合成\n"), stricter: true},
	{about: "無法解析且含跳脫字元", text: header("name: \"munin\\x2dsettings\"\ndescription: \"合成\n"), stricter: true},
	{about: "沒有說明", text: header("name: munin-settings\n"), stricter: true},
	{about: "重複的名稱", text: header("name: other\nname: munin-settings\n" + about), stricter: true},
	{about: "多份文件", text: header("name: munin-settings\n" + about + "...\nname: other\n"), stricter: true},
}

// 整台電腦共用的 Skills 也會載入，測試以空白位置取代，結果不受主機已安裝的 Skills 影響。
func TestSystemSkillsAreIncluded(t *testing.T) {
	system := SystemSkills
	defer func() { SystemSkills = system }()
	home := t.TempDir()
	o := Options{Home: home, Folder: filepath.Join(home, ".codex")}
	if got := o.skills(); len(got) != 0 {
		t.Errorf("主機的 Skills 影響了測試：%v", got)
	}
	SystemSkills = t.TempDir()
	path := filepath.Join(SystemSkills, folder, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(header("name: "+wanted+"\n"+about)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := o.skills()[wanted]; !slices.Equal(got, []string{path}) {
		t.Errorf("得到 %v", got)
	}
}

func TestSkillNamesMatchCodex(t *testing.T) {
	for i, c := range skillFiles {
		got := names(folder, c.text)
		// 名稱是對映或清單時只需確定不是入口。
		if want := c.codex == wanted || c.stricter; slices.Contains(got, wanted) != want {
			t.Errorf("%d %s：得到 %q，是否視為重複應為 %v", i+1, c.about, got, want)
		}
		if c.codex == folder && !slices.Equal(got, []string{folder}) {
			t.Errorf("%d %s：得到 %q，預期為資料夾名稱", i+1, c.about, got)
		}
	}
	// 沒有名稱或無法解析時，資料夾與入口同名也要提示。
	for _, body := range []string{about, "name: null\n" + about, "name: ~\n" + about, "description: \"合成\n"} {
		if got := names(wanted, header(body)); !slices.Equal(got, []string{wanted}) {
			t.Errorf("%q：得到 %q", body, got)
		}
	}
}

// 以實際的 Codex 核對上表，不需登入或模型：MUNIN_TEST_CODEX=1 go test -run TestSkillNamesAgainstCodex ./ai-platforms/codex
func TestSkillNamesAgainstCodex(t *testing.T) {
	if os.Getenv("MUNIN_TEST_CODEX") == "" {
		t.Skip("需要 Codex CLI，設定 MUNIN_TEST_CODEX=1 才執行")
	}
	home := t.TempDir()
	for i, c := range skillFiles {
		dir := filepath.Join(home, ".agents", "skills", fmt.Sprint(i), folder)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(c.text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	project := filepath.Join(home, "project")
	for _, dir := range []string{project, filepath.Join(home, ".codex")} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("codex", "app-server")
	cmd.Dir, cmd.Env = project, []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	fmt.Fprintf(in, `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"munin-test","version":"0"}}}
{"method":"initialized"}
{"id":2,"method":"skills/list","params":{"cwds":[%q],"forceReload":true}}
`, project)
	listed := map[string]string{}
	answered := false
	for lines := bufio.NewReader(out); !answered; {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			ID     int
			Result struct {
				Data []struct{ Skills []struct{ Name, Path string } }
			}
		}
		if json.Unmarshal(line, &answer) != nil || answer.ID != 2 {
			continue
		}
		answered = true
		for _, data := range answer.Result.Data {
			for _, skill := range data.Skills {
				listed[filepath.Base(filepath.Dir(filepath.Dir(skill.Path)))] = skill.Name
			}
		}
	}
	for i, c := range skillFiles {
		if got := listed[fmt.Sprint(i)]; got != c.codex {
			t.Errorf("%d %s：Codex 顯示 %q，表中為 %q", i+1, c.about, got, c.codex)
		}
	}
}
