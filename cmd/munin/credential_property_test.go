package main

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/cryptotest"
	"unicode"

	"milktea-munin/memory"
)

// 這份檔案以生成的樣本驗證 docs/memory-write.md 的涵蓋聲明，不列舉個別寫法。
// 前半是固定格式的包裝，後半是 PEM 起始標記之後的內容。

const pemBegin = "-----BEGIN" // 起始標記，之後的內容都是尾段

// credentialParts 是各種開頭，以及單獨就符合條件的值與差一點就不符合的值。新增固定格式時要一併加入。
// 拆開字面值的原因同 fixedCredentials。
var credentialParts = []struct{ prefixes, values, short []string }{
	{[]string{"sk-", "sk-proj-", "sk-lf-", "sk-ant-admin-", "sk-ant-api03-"},
		[]string{"abcdefghijkl", "a1b2c3d4e5f6", "bdca4512-eca1-4235-9112-bacde9754921", "aB3dE5f_gH7jK9m-nP2qR4", "aBcDeFgH_iJkLm-NoPqRs", "-a1b2c3d4e5f", "_a1b2c3d4e5f", "a1b2c3d4e5f-", "ant-abcdef12", "_lf-a1b2c3d4"},
		[]string{"abcdefghijk", "a1b2c3d4e5f", "learn-v2", "123"}},
	{[]string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "xoxa-", "xoxb-", "xoxe-", "xoxp-", "xoxr-", "xoxs-"},
		[]string{"abcdefghijklmnop", "ab-cd_abcdefghijklmnop", "_abcdefghijklmnop-"}, []string{"abcdefghijklmno", "rotation-schedule"}},
	{[]string{"glpat-"}, []string{"abcdefghijklmnop", "aB3dE5f_gH7jK9m-nP2q", "-bcdefgh_ijk-lmnop3Q"}, []string{"abcdefghijklmno", "rotation-schedule"}},
	{[]string{"npm_", "hf_", "AKIA"}, []string{"abcdefghijklmnop"}, []string{"abcdefghijklmno", "config_userconfig"}},
	{[]string{"AIza"}, []string{"abcdefghijkl", "-bcdefghijk_", "a_b-c_d-e_f-"}, []string{"abcdefghijk"}},
	{[]string{"eyJ"}, []string{"hbGciOiJIUzI1NiJ9.e30.x", "-_abcdefgh."}, []string{"abcdefghi.", "abcdefghijkl"}},
	{[]string{"Bearer"}, []string{"abc123", "abcdefghijklmnop", "/abcdefghijklmno", "值1"}, []string{"abcdefghijklmno", "說明"}},
}

// wrapLengths 是包裝序列至少要涵蓋的長度。
var wrapLengths = []int{0, 1, 2, 3, 8, 32, 256}

// wrapper 產生包裝序列，字元是 Unicode P、S 類別全體與空白，任意混合與順序。一半的字元取自常見的標記，組合才容易出現。
type wrapper struct {
	*rand.Rand
	all, common []rune
}

func newWrapper(t *testing.T) wrapper {
	w := wrapper{rand.New(rand.NewSource(13)), nil, []rune("_-*~` \t\n_-*~`【】()/.,:=>#'\"＿－（ \n")}
	for _, table := range []*unicode.RangeTable{unicode.P, unicode.S, unicode.White_Space} {
		for _, r := range table.R16 {
			for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
				w.all = append(w.all, c)
			}
		}
		for _, r := range table.R32 {
			for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
				w.all = append(w.all, c)
			}
		}
	}
	if len(w.all) < 8000 {
		t.Fatalf("沒有列出全部字元：%d", len(w.all))
	}
	return w
}

// wrap 產生指定長度的序列，without 是不能出現的字元。
func (w wrapper) wrap(length int, without string) string {
	text := make([]rune, 0, length)
	for len(text) < length {
		from := w.all
		if w.Intn(2) == 0 {
			from = w.common
		}
		if c := from[w.Intn(len(from))]; !strings.ContainsRune(without, c) {
			text = append(text, c)
		}
	}
	return string(text)
}

var listItem = regexp.MustCompile(`\n[^\S\n]*[-－][^\S\n][^\n]*$`)

// bearerName 表示 Bearer 與後面的字詞之間是文件明列的例外：沒有分隔、只隔一個連接名稱的標點，或後面是獨立的清單項目。
func bearerName(gap string) bool {
	runes := []rune(gap)
	single := len(runes) == 1 && (strings.ContainsRune("/.,;?#&@、。／．，；？＃＆＠", runes[0]) || unicode.In(runes[0], unicode.Pc, unicode.Pd))
	return gap == "" || single || listItem.MatchString(strings.Map(func(c rune) rune {
		if c != '\n' && unicode.IsSpace(c) {
			return ' '
		}
		return c
	}, gap))
}

func refused(text string) bool {
	var secret *memory.SecretError
	return errors.As(memory.CheckSecret(text, true), &secret)
}

// B22：開頭之前、開頭與值之間、值之後可以各自插入任何標點、符號與空白，長度與順序不限，都不影響判斷。
func TestWrappingNeverHidesACredential(t *testing.T) {
	const alone = 400 // 每個值單獨試的字元數，跨開頭接續輪替
	next := 0
	for _, part := range credentialParts {
		for _, prefix := range part.prefixes {
			from := next
			next += alone * len(part.values)
			t.Run(prefix, func(t *testing.T) {
				t.Parallel()
				w := newWrapper(t)
				failed := 0
				check := func(left, gap, value, right string) {
					t.Helper()
					if prefix == "Bearer" && bearerName(gap) || failed > 20 {
						return
					}
					text := left + prefix + gap + value + right
					if !memory.HasFixedCredential(text) || !refused(text) {
						failed++
						t.Errorf("沒有認出：%q + %q + %q + %q + %q", left, prefix, gap, value, right)
					} else if masked := memory.MaskSecrets("說明\n名稱：" + text); strings.Contains(masked, value) || !strings.HasPrefix(masked, "說明\n名稱：") {
						failed++
						t.Errorf("輸出沒有遮蔽：%q + %q + %q + %q + %q：%q", left, prefix, gap, value, right, masked)
					}
				}
				for _, value := range part.values {
					bare := ""
					if prefix == "Bearer" {
						bare = " "
					}
					if !memory.HasFixedCredential(prefix + bare + value) {
						t.Fatalf("%q 單獨時就不符合條件", prefix+bare+value)
					}
					for _, l := range wrapLengths {
						for _, g := range wrapLengths {
							for _, r := range wrapLengths {
								check(w.wrap(l, ""), w.wrap(g, ""), value, w.wrap(r, ""))
							}
						}
					}
					for range 200 {
						check(w.wrap(w.Intn(64), ""), w.wrap(w.Intn(64), ""), value, w.wrap(w.Intn(64), ""))
					}
					for range alone {
						c := string(w.all[from%len(w.all)])
						from++
						check(c, "", value, "")
						check("", c, value, "")
						check("", "", value, c)
					}
				}
			})
		}
	}
	w := newWrapper(t)
	if next < len(w.all) {
		t.Errorf("只輪到 %d 個字元，共 %d 個", next, len(w.all))
	}
	// 完整格式外側的包裝不影響 PEM 與含帳號密碼的網址。
	for _, whole := range []string{pemBegin + " PRIVATE KEY-----", "https://u:pw@example.invalid/x", "https:/u:@example.invalid"} {
		for _, l := range wrapLengths {
			for _, r := range wrapLengths {
				if text := w.wrap(l, "") + whole + w.wrap(r, ""); !memory.HasFixedCredential(text) || !refused(text) {
					t.Errorf("沒有認出：%q", text)
				}
			}
		}
	}
}

// B22：寫入命令一律拒絕，任何參數都不能放行。手動寫進檔案的內容讀取時也不顯示。
func TestWrappedValuesAreRefusedByCommands(t *testing.T) { // 測試名稱會成為專案的路徑，不能含標示詞
	w := newWrapper(t)
	f := newReadFixture(t)
	before := snapshot(t, f.home)
	for _, part := range credentialParts {
		for _, prefix := range part.prefixes {
			for _, more := range [][]string{{"--not-secret"}, {"--confirm"}, {"--private"}, {"--not-secret", "--confirm", "--private"}} {
				value := part.values[w.Intn(len(part.values))]
				gap := w.wrap(1+w.Intn(12), "#") // 二級標題會把內容切成不同條目
				if prefix == "Bearer" && bearerName(gap) {
					gap = " " + gap + "："
				}
				text := w.wrap(w.Intn(12), "#") + prefix + gap + value + w.wrap(w.Intn(12), "#")
				out := remember(t, exitUsage, preference("例", "說明"+text+"結束", more...)...)
				wantContains(t, out, "任何參數都不能放行")
				wantLacks(t, out, value)
				wantSame(t, before, snapshot(t, f.home))

				path := filepath.Join(f.library, "preferences", "x.md")
				write(t, path, item(0x60, "手動條目", "preference", `"global"`, "active", "", "說明"+text)+item(0x61, "手動候選", "preference", `"global"`, "pending", "", "說明"+text)+"## 手動筆記\n說明"+text+"\n")
				for _, args := range [][]string{{"memory-read"}, {"memory-check", "手動"}, {"memory-search", "手動"}, {"memory-search", "--deep", "--budget", "4000", "手動"}, {"memory-pending"}} {
					if out := munin(t, exitOK, args...); strings.Contains(out, value) {
						t.Errorf("%v 顯示 %q：\n%s", args, text, out)
					}
				}
				os.Remove(path)
				os.Remove(filepath.Dir(path))
			}
		}
	}
}

// B24：起始標記在其他固定格式的裡面、緊鄰的前面或後面時，之後的內容同樣不顯示，不論由哪個出口輸出。
func TestPEMInsideOtherFormatsStillHidesTheRest(t *testing.T) {
	const tail = "\nSYNTHETICTAIL\n後文 SYNTHETICTAIL"
	t.Setenv("MUNIN_EPHEMERAL", "0")
	newMemory(t)
	samples := []string{"https://u:pw@example.invalid/x", "https:/u:@example.invalid", "password=hunter", "密碼：「甲乙」", pemBegin + " PRIVATE KEY-----"}
	for _, part := range credentialParts {
		for _, prefix := range part.prefixes {
			samples = append(samples, prefix+" "+part.values[0], prefix+part.values[0])
		}
	}
	for i, sample := range samples {
		var texts []string
		for at := range sample + "x" {
			texts = append(texts, "前文\n--"+sample[:at]+pemBegin+sample[at:]+tail)
		}
		for _, text := range texts {
			if out := memory.MaskSecrets(text); strings.Contains(out, "SYNTHETICTAIL") || !strings.HasPrefix(out, "前文\n") {
				t.Errorf("%q 顯示為 %q", text, out)
			}
		}
		if i >= 6 { // 出口只有一個，各命令只試標示詞與網址
			continue
		}
		for name := range commands {
			if !maskSecrets(name) {
				continue
			}
			for _, text := range texts {
				text = strings.TrimPrefix(text, "前文\n")
				for _, args := range [][]string{{name, text}, {name, "後文", text}, {text}} {
					var out bytes.Buffer
					if code := run(args, &out, &out); code == exitOK || strings.Contains(out.String(), "SYNTHETICTAIL") {
						t.Fatalf("%q 結束碼 %d：\n%s", args, code, out.String())
					}
				}
			}
		}
	}
}

// B22 的對照組：一般名稱與未達門檻的值不因包裝而被拒。緊鄰的「-」「_」可能是值的一部分，會計入長度，因此這裡不使用。
// 只有 Markdown 的「_」前後數量相同時不計入。
func TestWrappingNeverRefusesOrdinaryNames(t *testing.T) {
	w := newWrapper(t)
	check := func(text string) {
		t.Helper()
		if memory.HasFixedCredential(text) || !strings.Contains(text, "Bearer") && refused(text) { // Bearer 也是標示詞，指定值時另有規則
			t.Errorf("誤拒 %q", text)
		}
	}
	for _, mark := range []string{"", "*", "**", "***", "_", "__", "___", "**_", "~~", "`", "``", "```\n", "> ", "- ", "# "} {
		end := []rune(mark)
		slices.Reverse(end)
		for _, name := range slices.Concat(ordinaryNames, []string{
			"SK-123", "sk-learn-v2", "sk-learn-tutorials", "task-2024-planning-notes", "Bearer/OAuth2", "bearer_v2", "github_pat_rotation_schedule", "npm_config_userconfig",
			"https://example.invalid:8080/x", "C:/Users/name/a.txt", "Bearer 的說明", "Bearer\n- 2 次", "Bearer\n- abcdefghijklmnop",
		}) {
			check(mark + name + strings.TrimRight(string(end), " "))
		}
	}
	for _, part := range credentialParts {
		for _, prefix := range part.prefixes {
			for _, value := range part.short {
				without := "-_－＿@＠" // 「@」會組成含帳號密碼的網址
				switch prefix {     // 這些也是值可以使用的字元
				case "eyJ":
					without += ".．"
				case "Bearer":
					without += "._~+/=．～＋／＝"
				}
				length := func() int { return wrapLengths[w.Intn(len(wrapLengths))] }
				for range 100 {
					check(w.wrap(length(), without) + prefix + w.wrap(length(), without) + value + w.wrap(length(), without))
				}
			}
		}
	}
	// 兩組會產生相同字串時的界線，見 docs/memory-write.md。
	for text, want := range map[string]bool{
		"_sk-" + "a1b2c3d4e5f_": false, "__sk-MyWebApp-notes__": false, // 前後數量相同，是 Markdown
		"_sk-" + "a1b2c3d4e5f__": true, "_sk-" + "a1b2c3d4e5__": true, "sk-" + "a1b2c3d4e5f_": true, "-sk-" + "a1b2c3d4e5f-": true, // 計入長度
		"Bearer/abc123": false, "Bearer //abc123": true, "Bearer / abc123": true, "Bearer - abc123": true, "Bearer\n-abc123": true,
		"Bearer\n- abc123": false, "Bearer\n  - 【abc123】": false, "Bearer：\n- abc123": true, "Bearer ->\n- abc123": true,
		"ghp_\nabcdefghijklmnop": true, "ghp_ abcdefghijklmnop": true, "ghp_說明 abcdefghijklmnop": false,
	} {
		checkFixed(t, text, want)
	}
}

// maskedPlace 是一個檔案從開頭到第一個起始標記為止的內容，之後都是尾段。
type maskedPlace struct{ file, front string }

// maskedPlaces 列出標記所在的各種位置，都接在 f 既有的內容後面，除非另外註明。
func maskedPlaces(t *testing.T, f readFixture) map[string]maskedPlace {
	read := func(file string) string {
		data, err := os.ReadFile(filepath.Join(f.library, filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	after := func(file, text string) maskedPlace {
		old, _ := os.ReadFile(filepath.Join(f.library, filepath.FromSlash(file)))
		if len(old) > 0 {
			text = strings.TrimRight(string(old), "\n") + "\n\n" + text
		}
		return maskedPlace{file, text}
	}
	until := func(file, find string) maskedPlace { // 標記放在 find 的後面
		before, _, ok := strings.Cut(read(file), find)
		if !ok {
			t.Fatalf("%s 沒有 %q", file, find)
		}
		return maskedPlace{file, before + find}
	}
	entry := func(kind, status, extra, body string) string {
		return strings.TrimRight(item(0x50, "密件", kind, `"global"`, status, extra, body), "\n")
	}
	overview := "project-overviews/" + f.idA + ".md"
	const daily = "daily/2026-01-05.md"
	places := map[string]maskedPlace{
		"正文的同一行":   after("PREFERENCES.md", entry("preference", "active", "", "密件的說明 ")),
		"正文的下一行":   after("decisions/x.md", entry("decision", "active", "", "密件的說明\n")),
		"紅燈的正文":    after("lessons/red/x.md", entry("lesson", "active", `,"level":"red","reason":"原因","time":"2026-01-06"`, "密件的說明 ")),
		"候選的正文":    after("PREFERENCES.md", entry("preference", "pending", "", "密件的說明 ")),
		"標題":       after("PREFERENCES.md", "## 密件 "),
		"認得的欄位":    after("preferences/x.md", "## 密件\n<!-- munin {\"id\":\"m-0000000000000050\",\"kind\":\"preference\",\"scope\":[\"global\"],\"status\":\"active\",\"reason\":\""),
		"不認得的欄位":   after("PREFERENCES.md", "## 密件\n<!-- munin {\"note\":\""),
		"手寫段落":     after("notes.md", "## 筆記\n密件的說明 "),
		"手寫段落的標題":  after("RULES.md", "## "),
		"檔案標題":     {"lessons/orange/x.md", "# 密件 "},
		"檔案第一行":    {"preferences/y.md", ""},
		"程式碼區塊":    after("PREFERENCES.md", "## 筆記\n```\n"),
		"本機限定":     after("private/notes.md", "## 筆記\n"),
		"封存":       after("archive/x.md", "## 筆記\n"),
		"概覽的第一行":   {overview, ""},
		"概覽的標題":    until(overview, "## 甲"),
		"概覽的簡介":    until(overview, "- 簡介："),
		"概覽之後":     after(overview, "## 筆記\n"),
		"當日摘要的第一行": {daily, ""},
		"當日摘要的進度":  until(daily, "- 甲進度\n"),
		"其他專案的進度":  until(daily, "- 乙進度\n"),
		"當日摘要之後":   after(daily, "## 筆記\n"),
	}
	for name, p := range places {
		p.front += pemBegin
		places[name] = p
	}
	return places
}

// maskedTails 產生起始標記之後的內容：沒有內容、同一行的文字、會影響每一種判斷的條目，以及固定種子的隨機組合。
// 適用範圍只用全域、甲專案或不指定，三者對甲專案的對話都有權得知檔案位置。
func maskedTails(f readFixture, random int) []string {
	inA := `"project:` + f.idA + `"`
	pieces := []string{
		" PRIVATE KEY-----", " SAMECANARY", "\n", "\nU1lOVEhF\n", "\n-----END PRIVATE KEY-----\n", "\n## 壞掉\n<!-- munin {\"id\": -->\n", "\n```\n", "\n## 登入\n手寫的內容\n", "\r\n",
		"\",\"status\":\"archived\"} -->\nSAMECANARY\n", "\n<!-- munin {\"id\":\"m-0000000000000041\",\"kind\":\"preference\",\"scope\":[\"global\"],\"status\":\"active\"} -->\n新值\n",
		"\n\n" + item(0x40, "登入", "preference", `"global"`, "active", "", "舊值"),
		"\n\n" + item(0x41, "登入", "preference", `"global"`, "active", "", "新值 SAMECANARY"),
		"\n\n" + item(0x41, "新標題", "preference", `"global"`, "active", "", "新值"),
		"\n\n" + item(0x41, "登入", "preference", `"global"`, "pending", `,"replaces":"m-0000000000000040"`, "新值"),
		"\n\n" + item(0x41, "獨立候選", "preference", `"global"`, "active", "", "現值"),
		"\n\n" + lesson(0x41, "red", "登入", `"global"`, "新值 SAMECANARY"),
		"\n\n" + item(0x41, "甲", "overview", inA, "active", "", "- 簡介：SAMECANARY"),
		"\n\n" + item(0x41, "丙", "overview", `"project:p-00000000000000cc"`, "active", "", "- 簡介：丙"),
		"\n\n" + item(0x41, "甲", "daily", inA, "active", "", "- 新進度\n- SAMECANARY"),
	}
	w := rand.New(rand.NewSource(13))
	tails := []string{"", " PRIVATE KEY----- SAMECANARY 登入 新值\n- 新進度\n- SAMECANARY\n", pieces[9], pieces[10], strings.Join(pieces[11:], "")}
	for range random {
		text := ""
		for range 1 + w.Intn(6) {
			text += pieces[w.Intn(len(pieces))]
		}
		tails = append(tails, text)
	}
	return tails
}

// restore 讓 root 的內容回到 snapshot 當時的狀態，只處理一般檔案。
func restore(t *testing.T, root string, files map[string]string) {
	t.Helper()
	now := snapshot(t, root)
	for name, content := range files {
		if old, ok := now[name]; !strings.HasSuffix(name, "/") && (!ok || old != content) {
			write(t, filepath.Join(root, filepath.FromSlash(name)), content)
		}
	}
	for name := range now {
		if _, ok := files[name]; !ok {
			os.RemoveAll(filepath.Join(root, filepath.FromSlash(name)))
		}
	}
}

// changes 列出兩次之間新增、刪除與改變的檔案，內容不正規化。
func changes(before, after map[string]string) string {
	var out strings.Builder
	for _, name := range names(after) {
		if old, ok := before[name]; !ok || old != after[name] {
			fmt.Fprintf(&out, "%s\n%s\n", name, after[name])
		}
	}
	for _, name := range names(before) {
		if _, ok := after[name]; !ok {
			fmt.Fprintf(&out, "刪除 %s\n", name)
		}
	}
	return out.String()
}

// B12：第一個起始標記之後的內容改變時，結束碼、輸出與檔案變更都不變。標記的每一種位置都執行所有讀取與寫入命令。
// 隨機來源固定，因此新識別與版本也相同，不需要正規化。
func TestMaskedTailNeverChangesAnything(t *testing.T) {
	onDay(t, "2026-01-05")
	t.Setenv("MUNIN_EPHEMERAL", "0")
	f := newReadFixture(t)
	other := newProject(t, filepath.Join(f.home, "丙"), "丙")
	const visible, masked = "m-0000000000000040", "m-0000000000000041"
	version := func(text, id string) string {
		for _, e := range memory.ParseDocument([]byte(text)).Entries() {
			if e.ID == id {
				return e.Version()
			}
		}
		return "0"
	}
	current := item(0x40, "登入", "preference", `"global"`, "active", "", "舊值")
	proposals := []string{
		item(0x42, "登入", "preference", `"global"`, "pending", `,"replaces":"`+visible+`"`, "新值"),
		item(0x43, "獨立候選", "preference", `"global"`, "pending", "", "候選"),
		item(0x44, "登入", "preference", `"global"`, "pending", `,"replaces":"`+masked+`"`, "候選"),
		item(0x45, "獨立決策", "decision", `"global"`, "pending", "", "候選"),
	}
	f.add(t, "PREFERENCES.md", current+strings.Join(proposals, ""))
	munin(t, exitOK, "memory-pending")
	base := snapshot(t, f.home)

	seenVisible, seenMasked := version(current, visible), strings.Repeat("0", 64)
	decide := func(i int, more ...string) []string {
		e := memory.ParseDocument([]byte(proposals[i])).Entries()[0]
		return append([]string{"memory-pending", "--id", e.ID, "--seen", e.Version()}, more...)
	}
	correct := func(more ...string) []string {
		return append([]string{"memory-write", "--basis", "requested", "--id", visible, "--seen", seenVisible}, more...)
	}
	commands := func(p maskedPlace) [][]string {
		secret := version(p.front, "m-0000000000000050")
		overview := string(base["agents-memory/project-overviews/"+f.idA+".md"])
		if strings.HasPrefix(p.file, "project-overviews/") {
			overview = p.front
		}
		seen := "0"
		if entries := memory.ParseDocument([]byte(overview)).Entries(); len(entries) > 0 {
			seen = entries[0].Version()
		}
		update := func(more ...string) []string { return append([]string{"project-update", "--seen", seen}, more...) }
		return [][]string{
			{"memory-read"}, {"memory-check", "登入"}, {"memory-search", "SAMECANARY"}, {"memory-search", "登入"}, {"memory-search", "密件"}, {"memory-search", "--deep", "--budget", "4000", "新值"},
			{"memory-read", "--domain", "x"}, {"memory-search", "--known", seenVisible, "登入"}, {"memory-search", "--continue", secret[:1] + strings.Repeat("0", 7) + ":0"},
			{"memory-pending"}, {"memory-pending", "--id", masked, "--seen", seenMasked}, {"project-show"}, {"project-show", "--project", f.idA}, {"project-show", "--dir", other},
			append([]string{"memory-write"}, preference("登入", "新值")...), append([]string{"memory-write"}, preference("全新", "內容", "--private")...),
			append([]string{"memory-write"}, preference("SAMECANARY", "內容", "--confirm")...),
			{"memory-write", "--basis", "inferred", "--kind", "preference", "--scope", "global", "--title", "新標題", "--body", "新值"},
			{"memory-write", "--basis", "requested", "--kind", "daily", "--scope", "project:" + f.idA, "--title", "甲", "--body", "- 新進度"},
			{"memory-write", "--basis", "requested", "--kind", "decision", "--scope", "domain:x", "--title", "密件", "--body", "內容"},
			correct("--body", "新值"), correct("--body", "舊值"), correct("--title", "新標題"), {"memory-write", "--basis", "requested", "--id", visible, "--seen", "0", "--body", "新值"},
			{"memory-write", "--basis", "requested", "--id", masked, "--seen", seenMasked, "--body", "其他"},
			{"memory-write", "--basis", "requested", "--confirm", "--id", "m-0000000000000050", "--seen", secret, "--body", "其他"},
			decide(0, "--current", seenVisible, "--accept"), decide(0, "--discard"), decide(1, "--accept"), decide(1, "--discard"), decide(2, "--accept"), decide(3, "--accept"),
			{"memory-pending", "--id", masked, "--seen", seenMasked, "--discard"}, {"memory-pending", "--id", "m-0000000000000050", "--seen", secret, "--discard"}, {"memory-pending", "--id", "m-0000000000000050", "--seen", secret, "--accept"},
			update(), update("--summary", "新簡介"), update("--progress", "甲進度"), update("--progress", "新進度"), update("--progress", "SAMECANARY"), {"project-update", "--progress", "新進度"},
			{"project-update", "--new", "--summary", "新簡介"}, update("--new", "--progress", "新進度"), {"project-update", "--dir", other, "--progress", "新進度"}, update("--dir", other, "--project", f.idA, "--progress", "新進度"),
		}
	}
	full := func(p maskedPlace) string { return filepath.Join(f.library, filepath.FromSlash(p.file)) }
	for name, p := range maskedPlaces(t, f) {
		t.Run(name, func(t *testing.T) {
			tails := maskedTails(f, 4)
			if name == "其他專案的進度" { // 標記所在的範圍不屬於甲專案，各尾段都加上甲可以得知位置的一筆
				for i := range tails {
					tails[i] += "\n\n" + item(0x98, "無關", "daily", `"global"`, "active", "", "內容")
				}
			}
			for _, args := range commands(p) {
				first := ""
				for i, tail := range tails {
					restore(t, f.home, base)
					write(t, full(p), p.front+tail)
					before := snapshot(t, f.home)
					cryptotest.SetGlobalRandom(t, 13)
					var out bytes.Buffer
					code := run(args, &out, &out)
					after := snapshot(t, f.home)
					key := "agents-memory/" + p.file
					if kept, ok := strings.CutSuffix(after[key], pemBegin+tail); !ok || strings.Contains(kept, pemBegin) {
						t.Fatalf("%v 沒有原樣保留標記與之後的內容：\n%q\n----\n%q", args, p.front+tail, after[key])
					} else {
						before[key], after[key] = strings.TrimSuffix(p.front, pemBegin), kept
					}
					if code != exitOK && !strings.Contains(out.String(), "已另存為待確認") { // 需要確認時，只有輸出說明另存的候選可以寫入
						wantSame(t, before, after)
					}
					if text := out.String(); strings.Contains(text, "SAMECANARY") && !slices.Contains(args, "SAMECANARY") {
						t.Errorf("%v 輸出標記之後的內容：\n%s", args, text)
					}
					result := fmt.Sprintf("結束碼 %d\n%s----\n%s", code, out.String(), changes(before, after))
					if i == 0 {
						first = result
					} else if result != first {
						t.Errorf("%v 的結果因標記之後的內容而不同：%q\n%s\n====\n%s", args, tail, first, result)
						break
					}
				}
			}
		})
	}
}

// B12：同一項操作在內容可見時需要版本、確認或被拒絕的，遮蔽後也不能成功。
// 遮蔽的方式是把標記放在同一份內容的前面、標題或註解，檔案的其他部分不變。
func TestMaskingNeverWeakensAnOperation(t *testing.T) {
	const visible, masked = "m-0000000000000040", "m-0000000000000041"
	const begin = pemBegin + " PRIVATE KEY-----"
	masks := map[string]func(string) string{
		"可見":    func(text string) string { return text },
		"前面的內容": func(text string) string { return "## 金鑰\n" + begin + "\n\n" + text },
		"檔案第一行": func(text string) string { return begin + "\n" + text },
		"標題":    func(text string) string { return strings.Replace(text, "\n<!--", " "+begin+"\n<!--", 1) },
		"欄位":    func(text string) string { return strings.Replace(text, `"sources"`, `"note":"`+begin+`","sources"`, 1) },
	}
	entryVersion := func(text string) string { return memory.ParseDocument([]byte(text)).Entries()[0].Version() }
	pref := func(id int, title, status, extra, body string) string {
		return item(id, title, "preference", `"global"`, status, extra, body)
	}
	current, old := pref(0x40, "登入", "active", "", "舊值"), pref(0x41, "登入", "active", "", "被遮蔽")
	overview := func(f readFixture) string {
		data, _ := os.ReadFile(filepath.Join(f.library, "project-overviews", f.idA+".md"))
		return string(data)
	}
	move := func(to string, keep bool) func(t *testing.T, f readFixture) (string, string) { // 甲的概覽在另一個檔案
		return func(t *testing.T, f readFixture) (string, string) {
			text := overview(f)
			if !keep {
				os.Remove(filepath.Join(f.library, "project-overviews", f.idA+".md"))
			}
			return to, text
		}
	}
	same := func(f readFixture) (string, string) { return "project-overviews/" + f.idA + ".md", overview(f) }
	inPlace := func(_ *testing.T, f readFixture) (string, string) { return same(f) }
	put := func(file, text string, others ...string) func(t *testing.T, f readFixture) (string, string) {
		return func(t *testing.T, f readFixture) (string, string) {
			for i := 0; i < len(others); i += 2 {
				f.add(t, others[i], others[i+1])
			}
			return file, text
		}
	}
	args := func(list ...string) func(readFixture) []string {
		return func(readFixture) []string { return list }
	}
	decide := func(text string, more ...string) func(readFixture) []string {
		id := regexp.MustCompile(`m-[0-9a-f]{16}`).FindString(text)
		return args(append([]string{"memory-pending", "--id", id, "--seen", entryVersion(text)}, more...)...)
	}
	otherDir := func(f readFixture) string {
		dir := filepath.Join(f.home, "丙")
		if _, err := os.Stat(dir); err != nil {
			newProject(t, dir, "丙")
		}
		return dir
	}
	replacing := pref(0x42, "登入", "pending", `,"replaces":"`+masked+`"`, "候選")
	proposal := pref(0x42, "登入", "pending", "", "候選")
	hidden := pref(0x41, "登入", "pending", "", "被遮蔽的候選")
	for name, c := range map[string]struct {
		setup func(t *testing.T, f readFixture) (file, text string) // 要遮蔽的檔案與內容
		args  func(readFixture) []string
	}{
		"更正：沒有版本":        {put("preferences/old.md", old), args("memory-write", "--basis", "requested", "--id", masked, "--body", "其他")},
		"更正：版本不符":        {put("preferences/old.md", old), args("memory-write", "--basis", "requested", "--id", masked, "--seen", strings.Repeat("0", 64), "--body", "其他")},
		"更正：改成同主題的標題":    {put("preferences/old.md", pref(0x41, "新標題", "active", "", "被遮蔽"), "PREFERENCES.md", current), args("memory-write", "--basis", "requested", "--id", visible, "--seen", entryVersion(current), "--title", "新標題")},
		"更正：本機限定的同主題":    {put("private/notes.md", pref(0x41, "新標題", "active", "", "被遮蔽"), "PREFERENCES.md", current), args("memory-write", "--basis", "requested", "--id", visible, "--seen", entryVersion(current), "--title", "新標題")},
		"更正：待確認的內容":      {put("preferences/old.md", hidden), args("memory-write", "--basis", "requested", "--id", masked, "--seen", entryVersion(hidden), "--body", "其他")},
		"採用：指定的現值，沒有版本":  {put("preferences/old.md", old, "PREFERENCES.md", replacing), decide(replacing, "--accept")},
		"採用：同主題的現值，沒有版本": {put("preferences/old.md", old, "PREFERENCES.md", proposal), decide(proposal, "--accept")},
		"採用：種類不明的位置有現值":  {put("notes.md", old, "PREFERENCES.md", proposal), decide(proposal, "--accept")},
		"採用：同一檔案有現值":     {put("PREFERENCES.md", old, "preferences/x.md", proposal), decide(proposal, "--accept")},
		"採用：候選的版本不符":     {put("PREFERENCES.md", hidden), args("memory-pending", "--id", masked, "--seen", "0", "--accept")},
		"捨棄：候選的版本不符":     {put("PREFERENCES.md", hidden), args("memory-pending", "--id", masked, "--seen", "0", "--discard")},
		"捨棄：不是候選":        {put("PREFERENCES.md", old), args("memory-pending", "--id", masked, "--seen", entryVersion(old), "--discard")},
		"專案：沒有版本":        {inPlace, args("project-update", "--summary", "新簡介")},
		"專案：版本不符":        {inPlace, args("project-update", "--seen", strings.Repeat("0", 64), "--summary", "新簡介")},
		"專案：重跑 --new":    {inPlace, args("project-update", "--new", "--summary", "甲簡介")},
		"專案：--new 而版本不符": {inPlace, args("project-update", "--new", "--seen", strings.Repeat("0", 64), "--progress", "新進度")},
		"專案：由另一個目錄指定": {inPlace, func(f readFixture) []string {
			return []string{"project-update", "--dir", otherDir(f), "--project", f.idA, "--summary", "新簡介"}
		}},
		"專案：同名而沒有對照": {func(t *testing.T, f readFixture) (string, string) {
			gone := newProject(t, filepath.Join(f.home, "舊", "丙"), "丙")
			id := idIn(t, munin(t, exitOK, "project-update", "--dir", gone))
			os.RemoveAll(gone)
			file := "project-overviews/" + id + ".md"
			data, _ := os.ReadFile(filepath.Join(f.library, filepath.FromSlash(file)))
			return file, string(data)
		}, func(f readFixture) []string {
			return []string{"project-update", "--dir", otherDir(f), "--summary", "新簡介"}
		}},
		"專案：同名的概覽在另一份之後": {
			put("project-overviews/copy.md", item(0x41, "丙", "overview", `"project:p-00000000000000cc"`, "active", "", "- 簡介：被遮蔽"),
				"project-overviews/copy.md", item(0x60, "其他", "overview", `"project:p-00000000000000dd"`, "active", "", "- 簡介：其他")),
			func(f readFixture) []string {
				return []string{"project-update", "--dir", otherDir(f), "--summary", "新簡介"}
			}},
		"專案：標準檔案的第二筆概覽同名": {func(_ *testing.T, f readFixture) (string, string) {
			return "project-overviews/" + f.idA + ".md", item(0x41, "丙", "overview", `"project:`+f.idA+`"`, "active", "", "- 簡介：被遮蔽")
		}, func(f readFixture) []string {
			return []string{"project-update", "--dir", otherDir(f), "--summary", "新簡介"}
		}},
		"專案：Git 紀錄符合另一個專案檔案的第二筆概覽": {func(t *testing.T, f readFixture) (string, string) {
			dir := newRepo(t, filepath.Join(f.home, "丁"), "丁", "https://git.example.invalid/team/d.git")
			id := idIn(t, munin(t, exitOK, "project-update", "--dir", dir))
			gitIn(t, f.home, "clone", "-q", dir, "複本")
			gitIn(t, filepath.Join(f.home, "複本"), "remote", "set-url", "origin", "https://git.example.invalid/team/d.git")
			data, _ := os.ReadFile(filepath.Join(f.library, "project-overviews", id+".md"))
			return "project-overviews/" + f.idA + ".md", strings.ReplaceAll(string(data), id, "p-00000000000000cc")
		}, func(f readFixture) []string {
			return []string{"project-update", "--dir", filepath.Join(f.home, "複本"), "--seen", seen(t, filepath.Join(f.home, "丁")), "--summary", "新簡介"}
		}},
		"專案：檔名是另一個專案的識別，同名的概覽在後面": {
			put("project-overviews/p-00000000000000dd.md", item(0x41, "丙", "overview", `"project:p-00000000000000cc"`, "active", "", "- 簡介：被遮蔽"),
				"project-overviews/p-00000000000000dd.md", item(0x60, "其他", "overview", `"project:p-00000000000000ee"`, "active", "", "- 簡介：其他")),
			func(f readFixture) []string {
				return []string{"project-update", "--dir", otherDir(f), "--summary", "新簡介"}
			}},
		"專案：Git 紀錄符合兩個專案": {func(t *testing.T, f readFixture) (string, string) {
			dir := newRepo(t, filepath.Join(f.home, "丁"), "丁", "https://git.example.invalid/team/d.git")
			id := idIn(t, munin(t, exitOK, "project-update", "--dir", dir))
			gitIn(t, f.home, "clone", "-q", dir, "複本")
			gitIn(t, filepath.Join(f.home, "複本"), "remote", "set-url", "origin", "https://git.example.invalid/team/d.git")
			data, _ := os.ReadFile(filepath.Join(f.library, "project-overviews", id+".md"))
			return "project-overviews/p-00000000000000cc.md", strings.ReplaceAll(string(data), id, "p-00000000000000cc")
		}, func(f readFixture) []string {
			return []string{"project-update", "--dir", filepath.Join(f.home, "複本"), "--seen", seen(t, filepath.Join(f.home, "丁")), "--summary", "新簡介"}
		}},
		"專案：路徑換成另一個遠端": {func(t *testing.T, f readFixture) (string, string) {
			dir := newRepo(t, filepath.Join(f.home, "丁"), "丁", "https://git.example.invalid/team/d.git")
			id := idIn(t, munin(t, exitOK, "project-update", "--dir", dir))
			gitIn(t, dir, "remote", "set-url", "origin", "https://git.example.invalid/team/e.git")
			file := "project-overviews/" + id + ".md"
			data, _ := os.ReadFile(filepath.Join(f.library, filepath.FromSlash(file)))
			return file, string(data)
		}, func(f readFixture) []string {
			return []string{"project-update", "--dir", filepath.Join(f.home, "丁"), "--summary", "新簡介"}
		}},
		"專案：另一份本機限定的概覽":     {move("private/project-overviews/copy.md", true), args("project-update", "--seen", "SEEN", "--progress", "新進度")},
		"專案：其他位置的本機限定概覽":    {move("private/notes.md", true), args("project-update", "--seen", "SEEN", "--progress", "新進度")},
		"專案：封存的本機限定概覽":      {move("private/archive/x.md", true), args("project-update", "--seen", "SEEN", "--progress", "新進度")},
		"專案：同一目錄的第二份概覽":     {move("project-overviews/copy.md", true), args("project-update", "--seen", "SEEN", "--progress", "新進度")},
		"專案：概覽在其他專案的檔案":     {move("project-overviews/p-00000000000000cc.md", false), args("project-update", "--summary", "新簡介")},
		"專案：概覽在其他位置":        {move("notes.md", false), args("project-update", "--summary", "新簡介")},
		"專案：概覽在特定種類的位置":     {move("preferences/x.md", false), args("project-update", "--summary", "新簡介")},
		"專案：概覽已封存":          {move("archive/x.md", false), args("project-update", "--summary", "新簡介")},
		"專案：概覽在其他位置並 --new": {move("private/notes.md", false), args("project-update", "--new", "--summary", "新簡介")},
	} {
		t.Run(name, func(t *testing.T) {
			onDay(t, "2026-01-05")
			t.Setenv("MUNIN_EPHEMERAL", "0")
			f := newReadFixture(t)
			version := seen(t, f.a)
			file, text := c.setup(t, f)
			list := c.args(f)
			for i := range list {
				list[i] = strings.Replace(list[i], "SEEN", version, 1)
			}
			path := filepath.Join(f.library, filepath.FromSlash(file))
			old, _ := os.ReadFile(path)
			if strings.HasPrefix(text, string(old)) { // 遮蔽的就是既有的檔案
				old = nil
			}
			base := snapshot(t, f.home)
			for how, mask := range masks {
				restore(t, f.home, base)
				write(t, path, string(old)+mask(text))
				before := snapshot(t, f.home)
				var out bytes.Buffer
				code := run(list, &out, &out)
				if code == exitOK {
					t.Errorf("%s：%v 成功了：\n%s", how, list, out.String())
				}
				if how == "可見" {
					continue
				}
				wantContains(t, out.String(), "PEM 的起始標記")
				wantLacks(t, out.String(), "被遮蔽", "--accept")
				wantSame(t, before, snapshot(t, f.home))
			}
		})
	}

	// 獨立新增不是既有資源的操作，另有一筆同識別的內容時也無從得知，都照常執行並列出檔案。
	// 位置有自己的種類或屬於其他專案時，不影響甲的概覽，其他記憶才寫得進去。
	for name, c := range map[string]struct {
		file, text string
		args       func(readFixture) []string
		listed     bool
	}{
		"新增同主題":        {"preferences/old.md", old, args(append([]string{"memory-write"}, preference("登入", "新值")...)...), true},
		"識別重複":         {"preferences/old.md", pref(0x40, "登入", "active", "", "被遮蔽"), args("memory-write", "--basis", "requested", "--id", visible, "--seen", entryVersion(current), "--body", "新值"), true},
		"採用另一個種類的候選":   {"decisions/old.md", old, decide(proposal, "--accept"), true},
		"採用另一種保存範圍的候選": {"private/notes.md", old, decide(proposal, "--accept"), true},
		"捨棄候選":         {"preferences/old.md", old, decide(proposal, "--discard"), false},
		"更新專案":         {"private/lessons/red/x.md", old, args("project-update", "--seen", "SEEN", "--progress", "新進度"), false},
		"其他專案的概覽檔案":    {"private/project-overviews/p-00000000000000cc.md", old, args("project-update", "--seen", "SEEN", "--progress", "新進度"), false},
		"拆成另一個專案":      {"preferences/old.md", old, args("project-update", "--new", "--seen", "SEEN", "--progress", "新進度"), false},
	} {
		t.Run("照常執行/"+name, func(t *testing.T) {
			f := newReadFixture(t)
			version := seen(t, f.a)
			extra := current
			if strings.Contains(name, "候選") {
				extra = proposal
			}
			if name != "新增同主題" { // 可見的同主題內容另有保護
				f.add(t, "PREFERENCES.md", extra)
			}
			content := masks["前面的內容"](c.text)
			f.add(t, c.file, content)
			list := c.args(f)
			for i := range list {
				list[i] = strings.Replace(list[i], "SEEN", version, 1)
			}
			out := munin(t, exitOK, list...)
			if c.listed {
				wantContains(t, out, filepath.FromSlash(c.file), "PEM 的起始標記")
			}
			if got := snapshot(t, f.library)[c.file]; got != content {
				t.Errorf("被遮蔽的檔案改變：\n%s", got)
			}
		})
	}
}

// B23：專案操作 × 概覽可能的位置 × 標記位置 × 有無版本。遮蔽後不能比內容可見時寬鬆：被拒絕，或與可見時的檔案變更完全相同。
// 已知是哪個專案時，標記之後可能有它的概覽就一律拒絕，即使可見時成功。其他位置，以及在沒有登記的位置另建專案，完全不受影響。
func TestMaskingNeverWeakensProjectOperations(t *testing.T) {
	const begin = pemBegin + " PRIVATE KEY-----"
	onDay(t, "2026-01-05")
	t.Setenv("MUNIN_EPHEMERAL", "0")
	f := newReadFixture(t)
	away := t.TempDir() // 不在 snapshot 的範圍內，比較才會快
	repo, clone := filepath.Join(away, "原處", "丁"), filepath.Join(away, "另處", "丁")
	newRepo(t, repo, "丁", "https://git.example.invalid/team/d.git")
	idD := idIn(t, munin(t, exitOK, "project-update", "--dir", repo, "--summary", "丁簡介"))
	gitIn(t, away, "clone", "-q", repo, clone)
	gitIn(t, clone, "remote", "set-url", "origin", "https://git.example.invalid/team/d.git")
	base := snapshot(t, f.home)

	marks := map[string]func(string) string{
		"第一行":     func(text string) string { return begin + "\n" + text },
		"前面的手寫段落": func(text string) string { return strings.Replace(text, "說明\n", begin+"\n", 1) },
		"概覽的標題":   func(text string) string { return strings.Replace(text, "\n<!--", " "+begin+"\n<!--", 1) },
		"概覽的正文":   func(text string) string { return strings.Replace(text, "## 後記\n", begin+"\n## 後記\n", 1) },
		"後面的手寫段落": func(text string) string { return strings.Replace(text, "## 後記\n", "## 後記\n"+begin+"\n", 1) },
	}
	elsewhere := []string{"copy.md", "p-copy.md", "p-00000000000000c.md", "p-00000000000000CC.md", "sub/copy.md", "sub/p-00000000000000cc.md"} // 都不是標準位置的完整識別
	failed := 0
	for _, p := range []struct{ id, dir, unknown string }{ // unknown 沒有登記，但名稱或 Git 紀錄相同
		{f.idA, f.a, newProject(t, filepath.Join(away, "甲"), "甲")}, {idD, repo, clone},
	} {
		own := "project-overviews/" + p.id + ".md"
		overview := base["agents-memory/"+own]
		text := "## 前言\n說明\n\n" + strings.TrimRight(overview, "\n") + "\n\n## 後記\n說明\n"
		version := memory.ParseDocument([]byte(overview)).Entries()[0].Version()
		var commands [][]string
		for _, dir := range []string{p.dir, p.unknown} {
			for _, seen := range [][]string{nil, {"--seen", version}} {
				for _, op := range [][]string{nil, {"--summary", "新簡介"}, {"--progress", "新進度"}, {"--new", "--summary", "拆分"}, {"--project", p.id, "--progress", "新進度"}} {
					if seen == nil && slices.Contains(op, "新簡介") {
						continue // 沒有版本時與進度相同
					}
					commands = append(commands, slices.Concat([]string{"project-update", "--dir", dir}, seen, op))
				}
			}
		}
		type place struct {
			file string
			keep bool // 原本的概覽也還在
		}
		places := []place{{own, false}}
		for _, at := range []string{"", "private/"} {
			for _, name := range append(slices.Clone(elsewhere), p.id+".md") {
				places = append(places, place{at + "project-overviews/" + name, false}, place{at + "project-overviews/" + name, true})
			}
			for _, name := range []string{"notes.md", "MEMORY.md", "archive/x.md"} {
				places = append(places, place{at + name, false}, place{at + name, true})
			}
			// 檔名是其他專案的識別，或位置有自己的種類時，只在找不到這個專案的概覽時才算，見「照常執行」。
			places = append(places, place{at + "project-overviews/p-00000000000000cc.md", false}, place{at + "preferences/x.md", false})
		}
		if p.id == idD { // 每次都要執行 git，只看與歸屬有關的位置
			places = []place{{own, false}, {own, true}, {"project-overviews/copy.md", false}, {"private/project-overviews/copy.md", true}, {"private/notes.md", true}, {"notes.md", true}}
		}
		for _, at := range places {
			start := func(content string) map[string]string {
				restore(t, f.home, base)
				if !at.keep {
					os.Remove(filepath.Join(f.library, filepath.FromSlash(own)))
				}
				write(t, filepath.Join(f.library, filepath.FromSlash(at.file)), content)
				return snapshot(t, f.home)
			}
			try := func(content string, list []string) (code int, out, diff string) {
				before := start(content)
				cryptotest.SetGlobalRandom(t, 13)
				var text bytes.Buffer
				code = run(list, &text, &text)
				return code, text.String(), changes(before, snapshot(t, f.home))
			}
			for _, list := range commands {
				code, _, diff := try(text, list)
				known := slices.Contains(list, p.dir) || slices.Contains(list, "--project")
				free := !known && slices.Contains(list, "--new")
				related := !at.keep || strings.Contains(at.file, "project-overviews/") || strings.HasPrefix(at.file, "private/")
				for name, mark := range marks {
					got, out, wrote := try(mark(text), list)
					switch {
					case got != exitOK && wrote != "":
						t.Errorf("被拒絕但有變更：%s，%s，%v：%s", at.file, name, list, wrote)
					case got != exitOK && code == exitOK && !strings.Contains(out, "PEM 的起始標記"):
						t.Errorf("沒有說明原因：%s，%s，%v：%s", at.file, name, list, out)
					case got == exitOK && (code != exitOK || wrote != diff), known && related && got != exitFailed, (!related || free) && got != code:
						if failed++; failed <= 40 {
							t.Errorf("%s（原概覽仍在：%v），標記在%s，%v：可見時 %d，遮蔽後 %d\n可見時的變更：%s\n遮蔽後的變更：%s", at.file, at.keep, name, list, code, got, diff, wrote)
						}
					}
				}
			}
		}
	}
	if failed > 0 {
		t.Errorf("共 %d 個組合不符合", failed)
	}
}

// B12：概覽或當日摘要的檔案含標記時一律拒絕，不論標記在哪裡，也不論進度是否有變化。
func TestProjectUpdateRefusesMaskedFiles(t *testing.T) {
	onDay(t, "2026-01-05")
	t.Setenv("MUNIN_EPHEMERAL", "0")
	f := newReadFixture(t)
	munin(t, exitOK, "project-update", "--seen", seen(t, f.a), "--progress", "第二個進度")
	version := seen(t, f.a)
	base := snapshot(t, f.home)
	for _, file := range []string{"project-overviews/" + f.idA + ".md", "daily/2026-01-05.md"} {
		text := base["agents-memory/"+file]
		for at := 0; at <= len(text); { // 標記依序放在每一行的前後
			restore(t, f.home, base)
			write(t, filepath.Join(f.library, filepath.FromSlash(file)), text[:at]+pemBegin+" PRIVATE KEY-----\n- 標記之後的進度\n"+text[at:])
			before := snapshot(t, f.home)
			for _, progress := range []string{"第二個進度", "甲進度", "標記之後的進度", "新進度"} { // 沒有變化、與標記前後重複、全新
				for _, more := range [][]string{{"--seen", version}, nil} {
					out := munin(t, exitFailed, append([]string{"project-update", "--progress", progress}, more...)...)
					wantContains(t, out, "PEM 的起始標記", "未變更", filepath.FromSlash(file))
					wantSame(t, before, snapshot(t, f.home))
				}
			}
			// 沒有給進度時不會寫入當日摘要，只看概覽。
			code := exitFailed
			if strings.HasPrefix(file, "daily/") {
				code = exitOK
			}
			munin(t, code, "project-update", "--seen", version)
			munin(t, code, "project-update", "--seen", version, "--summary", "新簡介")
			next := strings.IndexByte(text[at:], '\n')
			if next < 0 {
				break
			}
			at += next + 1
		}
	}
	// 本機限定的概覽使用本機限定的當日摘要。
	restore(t, f.home, base)
	overview := filepath.Join("project-overviews", f.idA+".md")
	write(t, filepath.Join(f.library, "private", overview), base["agents-memory/project-overviews/"+f.idA+".md"])
	os.Remove(filepath.Join(f.library, overview))
	write(t, filepath.Join(f.library, "private", "daily", "2026-01-05.md"), "## 筆記\n"+pemBegin+"\n")
	wantContains(t, munin(t, exitFailed, "project-update", "--seen", version, "--progress", "第二個進度"), filepath.Join("private", "daily"))
	// 新專案同樣不寫入，也不留下位置對照。
	before := snapshot(t, f.home)
	write(t, filepath.Join(f.library, "daily", "2026-01-05.md"), "## 筆記\n"+pemBegin+"\n")
	before["agents-memory/daily/2026-01-05.md"] = "## 筆記\n" + pemBegin + "\n"
	munin(t, exitFailed, "project-update", "--dir", f.b, "--new", "--seen", seen(t, f.b), "--progress", "開始")
	wantSame(t, before, snapshot(t, f.home))
}

// B12：所有寫入共用的位置也不能取代含標記的條目或寫到標記之後，不依賴各命令先檢查。
func TestSharedWriteKeepsTheMarker(t *testing.T) {
	f := newReadFixture(t)
	path := filepath.Join(f.library, "preferences", "x.md")
	for _, tail := range []string{"", "\n之後的內容"} {
		text := strings.TrimRight(item(0x50, "密件", "preference", `"global"`, "active", "", "說明 "+pemBegin), "\n") + tail
		write(t, path, text)
		before := snapshot(t, f.home)
		old := memory.ParseDocument([]byte(text)).Entries()[0]
		added := old
		added.ID = "m-0000000000000051"
		for seen, e := range map[string]memory.Entry{old.Version(): old, "": added} {
			e.Body = "新內容"
			if err := memory.SaveEntry(filepath.Join(f.home, ".munin"), path, seen, e); err == nil || !strings.Contains(err.Error(), "PEM 的起始標記") {
				t.Errorf("%q，%s：%v", tail, e.ID, err)
			}
			wantSame(t, before, snapshot(t, f.home))
		}
	}
}

// B12：範圍只用來核對能否告知檔案位置。標記屬於某專案時只有能讀取它的對話看得到，領域等其他範圍不影響。
func TestMaskedLocationFollowsAuthorization(t *testing.T) {
	const file = "preferences/x.md"
	list := func(t *testing.T, project string) (listed []bool) {
		for _, args := range [][]string{{"memory-read"}, {"memory-search"}, {"memory-pending"}, append([]string{"memory-write"}, preference("新的 "+project, "正文 "+project)...)} {
			args = append(args, "--project", project, "--ai", "codex") // 有隔離對象時，讀取以外的命令須指明情境
			if args[0] == "memory-search" {
				args = append(args, "沒有這個詞")
			}
			listed = append(listed, strings.Contains(slashed(munin(t, exitOK, args...)), file))
		}
		return listed
	}
	all := func(want bool) []bool { return []bool{want, want, want, want} }
	for name, c := range map[string]struct {
		scope func(f readFixture) string
		limit string // 隔離的對象
		want  func(inA bool) []bool
	}{
		"全域":     {func(readFixture) string { return `"global"` }, "project:B", func(bool) []bool { return all(true) }},
		"領域":     {func(readFixture) string { return `"domain:x"` }, "project:B", func(bool) []bool { return all(true) }},
		"AI":     {func(readFixture) string { return `"ai:claude","environment:mac"` }, "project:B", func(bool) []bool { return all(true) }},
		"隔離的 AI": {func(readFixture) string { return `"ai:claude"` }, "ai:claude", func(bool) []bool { return all(false) }},
		"隔離的乙專案": {func(f readFixture) string { return `"project:` + f.idB + `"` }, "project:B", func(bool) []bool { return all(false) }},
		"乙專案": {func(f readFixture) string { return `"project:` + f.idB + `"` }, "", func(inA bool) []bool {
			return []bool{!inA, !inA, true, true} // 讀取只列出目前專案的內容，待確認列出所有可讀的
		}},
	} {
		for place, text := range map[string]string{
			"正文": item(0x50, "密件", "preference", "SCOPE", "active", "", pemBegin),
			"標題": item(0x50, pemBegin, "preference", "SCOPE", "active", "", "正文"),
			"候選": item(0x50, "密件 "+pemBegin, "preference", "SCOPE", "pending", "", "正文"),
		} {
			t.Run(name+"/"+place, func(t *testing.T) {
				t.Setenv("MUNIN_EPHEMERAL", "0")
				f := newReadFixture(t)
				f.add(t, file, strings.Replace(text, "SCOPE", c.scope(f), 1))
				if c.limit != "" {
					memoryAccess(t, exitOK, "--limit", strings.Replace(c.limit, "B", f.idB, 1)+"=isolated")
				}
				if got := list(t, f.idA); !slices.Equal(got, c.want(true)) {
					t.Errorf("甲的對話：%v，預期 %v", got, c.want(true))
				}
				if got := munin(t, exitOK, "memory-read", "--domain", "y", "--ai", "codex", "--environment", "wsl"); strings.Contains(slashed(got), file) != c.want(true)[0] {
					t.Errorf("指定其他領域、AI 或環境時結果不同：\n%s", got)
				}
				if c.limit == "" {
					t.Chdir(f.b)
					if got := list(t, f.idB); !slices.Equal(got, c.want(false)) {
						t.Errorf("乙的對話：%v，預期 %v", got, c.want(false))
					}
				}
			})
		}
	}
}

// F16：不論標記在哪裡，每個檔案只列一項缺口，不多占讀取額度。
func TestMaskedFileIsOneGap(t *testing.T) {
	onDay(t, "2026-01-05")
	t.Setenv("MUNIN_EPHEMERAL", "0")
	f := newReadFixture(t)
	base := snapshot(t, f.home)
	places := maskedPlaces(t, f)
	for name, text := range map[string]string{ // 這些內容原本就會各列一項
		"狀態無法辨識": item(0x50, "密件", "preference", `"global"`, "unknown", "", pemBegin),
		"等級無法辨識": item(0x50, "密件", "lesson", `"global"`, "active", `,"level":"blue"`, pemBegin),
		"種類無法辨識": item(0x50, "密件", "unknown", `"global"`, "active", "", pemBegin),
		"其他領域":   item(0x50, "密件", "lesson", `"domain:unity"`, "active", `,"level":"red"`, pemBegin),
		"範圍無法辨識": item(0x50, "密件", "preference", `"global","unknown:x"`, "active", "", pemBegin),
		"註解損壞":   "## 密件\n<!-- munin {\"id\": -->\n" + pemBegin,
	} {
		places[name] = maskedPlace{"notes.md", strings.TrimRight(text, "\n")}
	}
	for name, p := range places {
		restore(t, f.home, base)
		write(t, filepath.Join(f.library, filepath.FromSlash(p.file)), p.front+" PRIVATE KEY-----\nMIIE\n")
		for _, args := range [][]string{{"memory-read"}, {"memory-read", "--domain", "web"}, {"memory-check", "密件"}, {"memory-search", "密件"}, {"memory-search", "--deep", "密件"}} {
			want := 1
			if strings.HasPrefix(p.file, "archive/") && !slices.Contains(args, "--deep") {
				want = 0
			}
			out := munin(t, exitOK, args...)
			gap := p.file
			switch name {
			case "其他專案的進度": // 無關的專案連位置也不提
				want = 0
			case "範圍無法辨識": // 不能確認有權得知位置
				gap = "另有 1 筆因專案或適用範圍無法辨識而未提供"
			}
			if strings.Count(out, gap) != want || strings.Contains(out, "紅燈限定其他領域") {
				t.Errorf("%s，%v：應列出 %d 項缺口\n%s", name, args, want, out)
			}
			// 標記在有效條目的正文時指出是哪一筆，不是有效內容的要求追溯時才指出。
			var id bool
			switch name {
			case "正文的同一行", "正文的下一行", "紅燈的正文", "等級無法辨識", "種類無法辨識":
				id = true
			case "候選的正文", "狀態無法辨識":
				id = slices.Contains(args, "--deep")
			case "其他領域":
				id = !slices.Contains(args, "web")
			}
			if id != strings.Contains(out, "標記在條目 m-0000000000000050 內") {
				t.Errorf("%s，%v：是否指出條目應為 %v\n%s", name, args, id, out)
			}
		}
	}
	// 標記所在的條目不能確認有權得知，或識別本身就是憑證時，只列出檔案。
	secret := "ghp_" + "abcdefghijklmnop"
	for _, text := range []string{
		item(0x50, "密件", "preference", `"global","unknown:x"`, "active", "", pemBegin) + item(0x51, "密件", "preference", `"global"`, "active", "", "正文"),
		strings.Replace(item(0x50, "密件", "preference", `"global"`, "active", "", pemBegin), "m-0000000000000050", secret, 1),
	} {
		restore(t, f.home, base)
		write(t, filepath.Join(f.library, "notes.md"), text)
		out := munin(t, exitOK, "memory-read")
		wantContains(t, out, "notes.md：可能有必讀的紅燈教訓未提供，有內容在私鑰等 PEM 的起始標記之後")
		wantLacks(t, out, "標記在條目", "m-00000000000000", secret)
	}
	// 多列一項時，額度不足以提供原本的偏好。
	restore(t, f.home, base)
	path := filepath.Join(f.library, "lessons", "red", "x.md")
	write(t, path, "## 貼錯\n內文\n"+pemBegin+" PRIVATE KEY-----\nMIIE\n")
	masked := munin(t, exitOK, "memory-read")
	write(t, path, pemBegin+" PRIVATE KEY-----\nMIIE\n")
	if first := munin(t, exitOK, "memory-read"); masked != first {
		t.Errorf("標記在正文時與在檔案第一行時不同：\n%s\n----\n%s", masked, first)
	}
	// 看不到本機限定的內容時，不把已被它取代的可同步內容當成現在的偏好。
	restore(t, f.home, base)
	munin(t, exitOK, append([]string{"memory-write"}, preference("縮排", "可同步的舊值")...)...)
	write(t, filepath.Join(f.library, "private", "PREFERENCES.md"), item(0x50, "縮排", "preference", `"global"`, "active", "", "本機限定的新值 "+pemBegin))
	if out := munin(t, exitOK, "memory-read"); strings.Contains(out, "舊值") || strings.Count(out, "private/PREFERENCES.md") != 1 {
		t.Errorf("提供了已被取代的內容：\n%s", out)
	}
}

// F14、F15：下一步要可行。只刪除標記那一行會讓後面的私鑰變成可以讀取，因此要求移除整段。
func TestRefusalsGiveAWorkingNextStep(t *testing.T) {
	const whole = "不要只刪除標記那一行"
	t.Setenv("MUNIN_EPHEMERAL", "0")
	f := newReadFixture(t)
	f.add(t, "PREFERENCES.md", item(0x50, "密件", "preference", `"global"`, "active", "", pemBegin))
	path := filepath.Join(f.library, "project-overviews", f.idA+".md")
	version := seen(t, f.a)
	data, _ := os.ReadFile(path)
	write(t, path, pemBegin+"\n"+string(data))
	for _, c := range []struct {
		code int
		args []string
	}{
		{exitOK, []string{"memory-read"}}, {exitOK, []string{"memory-check", "登入"}}, {exitOK, []string{"memory-search", "登入"}}, {exitOK, []string{"memory-pending"}},
		{exitOK, append([]string{"memory-write"}, preference("新的", "正文", "--private")...)}, {exitFailed, append([]string{"memory-write"}, preference("另一筆", "內容")...)},
		{exitFailed, []string{"memory-write", "--basis", "requested", "--id", "m-0000000000000050", "--seen", "0", "--body", "其他"}},
		{exitFailed, []string{"memory-pending", "--id", "m-0000000000000051", "--seen", "0", "--discard"}},
		{exitOK, []string{"project-show"}}, {exitNeedsConfirm, []string{"project-show", "--dir", newProject(t, filepath.Join(f.home, "丙"), "丙")}},
		{exitFailed, []string{"project-update", "--seen", version, "--summary", "新簡介"}},
	} {
		wantContains(t, munin(t, c.code, c.args...), whole)
	}
	// 不能採用也不能捨棄的候選不提供命令。
	f.add(t, "preferences/x.md", item(0x51, "候選", "preference", `"global"`, "pending", "", pemBegin))
	out := munin(t, exitOK, "memory-pending")
	wantContains(t, out, "preferences/x.md")
	wantLacks(t, out, "--accept", "--discard", "m-0000000000000051")
	// 移除整段後恢復正常。
	write(t, path, string(data))
	munin(t, exitOK, "project-update", "--seen", version, "--summary", "新簡介")

	newMemory(t)
	for _, part := range credentialParts { // 訊息指出實際相符的開頭，照做之後可以保存
		for _, prefix := range part.prefixes {
			out := remember(t, exitUsage, preference("例", "說明 "+prefix+" "+part.values[0], "--not-secret")...)
			start, rest := prefix, " "+part.values[0]
			if after, ok := strings.CutPrefix(prefix, "sk-"); ok { // 其餘的前段是可省略的
				start, rest = "sk-", after+rest
			}
			wantContains(t, out, "「"+start+"」", "若只是說明文字，請改寫")
			if start != "Bearer" {
				wantLacks(t, out, "「Bearer")
			}
			_, example, _ := strings.Cut(out, "例如「")
			example, _, ok := strings.Cut(example, "」")
			if !ok || !strings.HasPrefix(example, start) || memory.HasFixedCredential(example) || memory.HasFixedCredential(start+" 的 "+rest) {
				t.Errorf("建議的寫法不可行：%q\n%s", example, out)
			}
		}
	}
	for _, name := range []string{"分支 SK-123-fix-login-page", "sk- authentication 說明"} {
		out := remember(t, exitUsage, preference("例", name)...)
		wantContains(t, out, "縮短")
		wantLacks(t, out, "Bearer 與")
	}
	for _, text := range []string{pemBegin + " 與 sk- 的說明", "https://u:pw@example.invalid 與 Bearer 的說明"} { // 不是說明文字，只能移除
		out := remember(t, exitUsage, preference("例", text, "--not-secret")...)
		wantContains(t, out, "請移除後再執行")
		wantLacks(t, out, "請改寫", "「sk-」", "「Bearer」")
	}
	out = remember(t, exitUsage, preference("例", "bearer RFC6750", "--not-secret")...)
	wantContains(t, out, "「bearer 驗證方式 RFC6750」")
	wantLacks(t, out, "縮短")
	remember(t, exitOK, preference("分支", "分支 SK-123-fix")...)
	remember(t, exitOK, preference("分支名稱", "sk- 的 authentication 說明", "--not-secret")...)
	for before, after := range map[string]string{"Bearer（RFC6750）的說明": "Bearer 驗證方式 （RFC6750）的說明", "Bearer, OAuth2": "Bearer 驗證方式, OAuth2"} {
		wantContains(t, remember(t, exitUsage, preference("例", before, "--not-secret")...), "若只是說明文字，請改寫", "Bearer 驗證方式 RFC6750")
		remember(t, exitOK, preference("例"+after, after, "--not-secret")...)
	}
}
