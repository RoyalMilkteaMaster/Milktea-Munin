package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
)

// fixedCredentials 是兩個模組都須認得的固定格式。拆開字面值，發行檢查才不會把這份測試判為含憑證。
var fixedCredentials = []string{
	"-----BEGIN " + "OPENSSH PRIVATE KEY-----", "-----BEGIN PGP MESSAGE-----",
	"ghp_abcdefghijklmnop", "gho_abcdefghijklmnop", "github_pat_abcdefghijklmnop", "glpat-abcdefghijklmnop",
	"xoxb-abcdefghijklmnop", "xoxe-abcdefghijklmnop", "sk-abcdefghijkl", "npm_abcdefghijklmnop", "hf_abcdefghijklmnop",
	"AKIA" + "ABCDEFGHIJKLMNOP", "AIzaabcdefghijklmnop", "eyJhbGciOiJIUzI1NiJ9.e30.x",
	"https://u:pw@example.invalid/x", "https://u:@example.invalid/x", "https:/u:pw@example.invalid/x", "Bearer abc123", "Ｂearer\u200b abc123",
	// 前段之後才是長字串，或值含「-」「_」而沒有連續 16 個英數字。
	"sk-" + "a1b2c3d4e5f60718293a4b5c6d7e8f90", "sk-proj-" + "abcdefghijklmnop", "sk-proj-" + "aB3dE5f_gH7jK9m-nP2qR4s_tU6vW8x",
	"sk-ant-api03-" + "Zx9Cv8Bn7Mq-aS6dF5gH4j_kL3qW2eR1t", "sk-or-v1-" + "0a1b2c3d4e5f60718293a4b5c6d7e8f9", "sk-aB3dE5f_gH7jK9m-nP2qR4",
	"sk-lf-" + "0a1b2c3d-4e5f-4a7b-8c9d-0e1f2a3b4c5d", "glpat-" + "aB3dE5f_gH7jK9m-nP2q", "glpat-" + "abcdefgh_ijk-lmnop3Q", "glpat-" + "aQ-bcdefgh_ijklmnopq", "AIza" + "SyaB3dE5f_gH7jK9m-nP2qR4s_tU6vW8xY0",
	"sk-lf-" + "bdca4512-eca1-4235-9112-bacde9754921", "sk-lf-" + "bdcaefab-ecab-cdef-abcd-bacdefabcdef", "sk-aBcDeFgH_iJkLm-NoPqRs", // 夾雜處不同、沒有數字
	"ghs_1234567_" + "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9", "github_pat_" + "11ABCDEFG0abcdefghijkl_mnopqrstuvwxyz", "xoxb-" + "123456789012-1234567890123-aB3dE5fgH7jK9mnP2qR4sTuV",
}

// ordinaryNames 與固定格式的開頭相同，但後面是一般字詞，都須放行。拆開字面值的原因同上。
var ordinaryNames = []string{
	"npm_config_cache", "npm_config_userconfig", "HF_HUB_ENABLE_HF_TRANSFER", "hf_home", "glpat-", "sk-learn", "https://example.invalid/a@b", "task-management-overview",
	"sk-learn-tutorials", "sk-web-app", "sk-learn-visualization", "sk-visualization-tools", "sk-Learn-Web-App", "sk-learn_model_zoo",
	"sk-proj-" + "management-dashboard", "sk-MyWebApp-notes", "sk-learn-API-docs", "SK-123", "sk-v2", "sk-learn-v2",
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

func checkFixed(t *testing.T, text string, want bool) {
	t.Helper()
	if got := memory.HasFixedCredential(text); got != want {
		t.Errorf("%q 判定為 %v，預期 %v", text, got, want)
	}
}

// B22：Markdown 或標點包住時仍認得出來，一般名稱也不因此被拒。
func TestWrappedCredentialsAreRecognized(t *testing.T) {
	pairs := [][2]string{
		{"_", "_"}, {"__", "__"}, {"*", "*"}, {"**", "**"}, {"***", "***"}, {"**_", "_**"}, {"~~", "~~"}, {"`", "`"}, {`\_`, `\_`},
		{"(", ")"}, {"[", "]"}, {"<", ">"}, {`"`, `"`}, {"'", "'"}, {"「", "」"}, {"『", "』"}, {"“", "”"}, {"（", "）"}, {"＿", "＿"},
	}
	for _, wrap := range append([][2]string{
		{"```\n", "\n```"}, {"{", "}"}, {":", ":"}, {"：", "。"}, {"=", ";"}, {"name_", ""}, {"_", ""}, {"", "_"}, {"-", "-"}, {"/", "/"}, {"|", "|"}, {"#", "#"}, {",", ","}, {"值", "值"},
	}, pairs...) {
		for _, text := range fixedCredentials {
			checkFixed(t, wrap[0]+text+wrap[1], true)
		}
		for _, text := range ordinaryNames {
			checkFixed(t, wrap[0]+text+wrap[1], false)
		}
	}
	for _, wrap := range pairs { // Bearer 與值可以分別包住
		for _, value := range []string{"abc123", "abcdefghijklmnop"} {
			checkFixed(t, wrap[0]+"Bearer"+wrap[1]+" "+value, true)
			checkFixed(t, "Bearer "+wrap[0]+value+wrap[1], true)
		}
	}
	// 連在字詞後面的不是開頭。
	for _, text := range []string{"task-2024-planning-notes", "xghp_abcdefghijklmnop", "9npm_abcdefghijklmnop", "Bearer\n- 2 次", "bearer 的說明"} {
		checkFixed(t, text, false)
	}
	newMemory(t)
	for _, text := range []string{"_sk-lf-" + "bdca4512-eca1-4235-9112-bacde9754921_", "__ghp_abcdefghijklmnop__", "**Bearer** abc123"} {
		wantLacks(t, remember(t, exitUsage, preference("例", text, "--not-secret")...), text)
	}
	if got, want := memory.MaskSecrets("說明\n名稱：_sk-"+"a1b2c3d4e5f6_"), "說明\n名稱："+memory.Hidden; got != want {
		t.Errorf("遮蔽結果為 %q，預期 %q", got, want)
	}
}

// B22：任何 Unicode 開合標點與其他標點，不論整體或分別包住開頭與值，都不影響判斷。
func TestAnyPunctuationAroundCredentialsIsIgnored(t *testing.T) {
	split := [][2]string{ // 開頭與值。拆開字面值的原因同 fixedCredentials
		{"Bearer", "abc123"}, {"Bearer", "abcdefghijklmnop"}, {"eyJ", "hbGciOiJIUzI1NiJ9.e30.x"}, {"AKIA", "ABCDEFGHIJKLMNOP"}, {"AIza", "abcdefghijklmnop"},
		{"sk-", "abcdefghijkl"}, {"sk-proj-", "abcdefghijklmnop"}, {"sk-lf-", "bdca4512-eca1-4235-9112-bacde9754921"}, {"sk-ant-api03-", "Zx9Cv8Bn7Mq-aS6dF5gH4j_kL3qW2eR1t"},
		{"glpat-", "abcdefghijklmnop"}, {"glpat-", "aB3dE5f_gH7jK9m-nP2q"}, {"npm_", "abcdefghijklmnop"}, {"hf_", "abcdefghijklmnop"},
	}
	for _, prefix := range []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "xoxa-", "xoxb-", "xoxe-", "xoxp-", "xoxr-", "xoxs-"} {
		split = append(split, [2]string{prefix, "abcdefghijklmnop"})
	}
	each := func(table *unicode.RangeTable, visit func(string)) {
		for _, r := range table.R16 {
			for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
				visit(string(c))
			}
		}
		for _, r := range table.R32 {
			for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
				visit(string(c))
			}
		}
	}
	var opens, closes, marks []string
	for _, table := range []*unicode.RangeTable{unicode.Ps, unicode.Pi} {
		each(table, func(c string) { opens = append(opens, c) })
	}
	for _, table := range []*unicode.RangeTable{unicode.Pe, unicode.Pf} {
		each(table, func(c string) { closes = append(closes, c) })
	}
	for _, table := range []*unicode.RangeTable{unicode.P, unicode.Sc, unicode.Sk, unicode.Sm} {
		each(table, func(c string) { marks = append(marks, c) })
	}
	if len(opens) < 80 || len(closes) < 80 || len(marks) < 1500 {
		t.Fatalf("沒有列出全部標點：%d、%d、%d", len(opens), len(closes), len(marks))
	}
	// 連接名稱或並列用的標點，只隔一個時不算包住。
	joins := func(c string) bool {
		return strings.ContainsAny(c, "/.,;?#&@、。／．，；？＃＆＠") || unicode.In([]rune(c)[0], unicode.Pc, unicode.Pd)
	}
	check := func(before, after string, brackets bool) {
		for _, text := range fixedCredentials {
			if !brackets && strings.Contains(text, ":") && strings.ContainsAny(before, "/@＠／") {
				continue // 網址本身的符號
			}
			checkFixed(t, before+text+after, true)
		}
		for _, s := range split {
			for _, gap := range []string{"", " ", "\n"} {
				checkFixed(t, before+s[0]+after+gap+before+s[1]+after, true)
				if s[0] == "Bearer" && gap == "" && joins(after) || s[0] != "Bearer" && gap != "" {
					continue // 連接名稱的標點，或只有一邊包住而隔著空白
				}
				checkFixed(t, before+s[0]+after+gap+s[1], true)
				if s[0] != "Bearer" || gap != "" || !joins(before) {
					checkFixed(t, s[0]+gap+before+s[1]+after, true)
				}
			}
		}
	}
	// 不需要成對：每個開頭標點配上固定的結尾，每個結尾標點配上固定的開頭。標示詞與值也可以分別包住。
	labelled := func(text string) {
		var refused *memory.SecretError
		if !errors.As(memory.CheckSecret(text, true), &refused) {
			t.Errorf("%q 沒有拒絕", text)
		}
	}
	for _, c := range opens {
		check(c, "】", true)
		labelled(c + "密碼】：" + c + "hunter】")
	}
	for _, c := range closes {
		check("【", c, true)
		labelled("【密碼" + c + "：【hunter" + c)
	}
	for _, c := range marks {
		check(c, c, false)
	}
	for _, c := range slices.Concat(opens, closes) {
		for _, text := range ordinaryNames {
			checkFixed(t, c+text+c, false)
		}
	}
	// 只隔一個標點而沒有包住的是名稱。
	for _, text := range []string{"Bearer/OAuth2", "Bearer、OAuth2", "bearer_v2", "bearer-v2", "bearer.v2", "【Bearer】的說明第 2 版", "（Bearer）", "docs/bearer.md#v2", "https://example.invalid/bearer?v=2", "`sk-` 與 `pk-`", "`sk-`、`sk-learn-v2`", "【sk-】【learn-v2】", "【npm_】【config】"} {
		checkFixed(t, text, false)
	}

	for _, text := range []string{
		"`sk-`、`sk-abcdefghijkl`", "`sk-` `sk-abcdefghijkl`", "sk-lf-】【sk-abcdefghijkl】", // 前一個開頭沒有值時，後面的仍要判斷
		"【sk-】【proj-abcdefghijkl】", "sk-ant-api03-abcdefgh-ijkl", "sk-_abcdefgh1jk", "Bearer : abc123", "【Bearer】 is abc123",
	} {
		checkFixed(t, text, true)
	}

	library := newMemory(t)
	before := snapshot(t, library)
	for _, text := range []string{"【Bearer】 【abc123】", "【Bearer】abc123", "【ghp_】 【abcdefghijklmnop】", "〖Bearer〗〖abc123〗", "⟦Bearer⟧ ⟦abc123⟧", "【ghp_】【abcdefghijklmnop】", "【sk-lf-】【bdca4512-eca1-4235-9112-bacde9754921】"} {
		wantLacks(t, remember(t, exitUsage, preference("例", text, "--not-secret")...), text)
		if got := memory.MaskSecrets("名稱：" + text); got != "名稱："+memory.Hidden {
			t.Errorf("%q 遮蔽為 %q", text, got)
		}
	}
	wantSame(t, before, snapshot(t, library))
	t.Chdir(newProject(t, t.TempDir(), "甲"))
	munin(t, exitUsage, "project-update", "--summary", "【Bearer】 【abc123】")
	wantSame(t, before, snapshot(t, library))
	write(t, filepath.Join(library, "PREFERENCES.md"), "## 手動加入\n【Bearer】 【abc123】\n") // 既有內容也不供應
	wantLacks(t, munin(t, exitOK, "memory-search", "手動加入"), "abc123")
}

// 路徑整理會把網址的「//」變成「/」，因此含帳號密碼的網址不論有幾個斜線都算。冒號後面沒有「帳號:密碼@」的一般寫法不算。
func TestURLCredentialsWithAnyNumberOfSlashes(t *testing.T) {
	for _, text := range []string{
		"https:/u:pw@example.invalid/x", "https://u:pw@example.invalid/x", "https:///u:pw@example.invalid/x", "https://////u:pw@example.invalid",
		"https:/u:@example.invalid/x", "postgres:/u:pw@db", "/srv/https:/u:pw@example.invalid/x", "位置：https:/u:pw@example.invalid", "https：／u：pw＠example.invalid",
	} {
		checkFixed(t, text, true)
	}
	for _, text := range []string{
		"C:/Users/name/a.txt", `C:\Users\name`, "C:/data:/data", "D:/a:b", "/usr/bin:/opt/bin:/srv/bin", "12:30", "2026-01-02T09:00:00", "key: value", "key:/value", "key:/a:b",
		"https:/example.invalid/x", "https://example.invalid:8080/x", "https:/example.invalid/a@b", "https:/u@example.invalid/x",
		"git@example.invalid:/srv/a.git", "git@example.invalid:team/a.git", "12:30 聯絡 a@example.invalid", "C:/a:b 聯絡 a@example.invalid",
	} {
		checkFixed(t, text, false)
	}
}

// B22：sk- 與已知前段之後未滿 12 字元時放行，達 12 字元才依結構判斷，偏向拒絕。
// 每一段都是未滿 16 字母的英文字詞才放行。除了兩張表，另由結構隨機產生樣本。
func TestSkKeysAreJudgedByStructure(t *testing.T) {
	check := func(text string, want bool) {
		t.Helper()
		checkFixed(t, text, want)
	}
	fronts := []string{"", "proj-", "lf-", "ant-admin-", "ant-api03-"}
	for _, name := range []string{
		"bdca4512-eca1-4235-9112-bacde9754921", "bdcaefab-ecab-cdef-abcd-bacdefabcdef", "BDCAEFAB-ECAB-CDEF-ABCD-BACDEFABCDEF", // UUID
		"learn-2024-tutorials", "learn-python3-notes", "image-3d-viewer", "or-v1-abcdef", "learn-abcd_1", "1-abcdefghij", // 含數字
		"abcdefghijklmnop", "learn-abcdefghijklmnop", "abcdefghijklmnop-learn", "learn-internationalization", // 達 16 字母
		"aBcDeFgHiJ-kLmNoP", "learn-tutorials-aBc", "ABCdefgh_IJKlmnop", // 夾雜大小寫且達 16 字元
		"abcdefghijkl", "a1b2c3d4e5f6", "visualization", // 只有一段
	} {
		for _, front := range fronts {
			check("sk-"+front+name, true)
		}
	}
	for _, name := range []string{"123", "v2", "learn-v2", "learn_v2", "a1", "a1b2c3d4e5f", "ab12-cd34-e", "aBcDeFgHiJk", "abcdefghijk", "learn", "web-app", "-", ""} { // 未滿 12 字元
		for _, front := range fronts {
			check("sk-"+front+name, false)
			check("SK-"+strings.ToUpper(front+name), false)
		}
	}
	for _, name := range []string{"learn-tutorials", "learn-visualization", "visualization-tools", "Learn-Web-App-Tutorials",
		"learn-abcdefghijklmno", "learn_model_zoo", "learn-API-docs", "management-dashboard"} {
		for _, front := range fronts[:4] { // ant-api03- 本身含數字，達 12 字元就算
			check("sk-"+front+name, false)
		}
	}
	check("sk-MyWebApp-notes", false)
	check("sk-ant-"+"bdcaefab-ecab-cdef-abcd-bacdefabcdef", true) // 值的第一段不會被當成前段而略過
	check("sk-ant-"+"a1b2c3d4e5f6a7-abcd", true)
	check("task-2024-planning-notes", false) // sk- 不在字詞開頭
	// 放行的名稱後面仍要檢查，而且只遮蔽金鑰所在的行。
	if got, want := memory.MaskSecrets("sk-v2\n名稱：sk-"+"a1b2c3d4e5f6\nsk-learn"), "sk-v2\n名稱："+memory.Hidden+"\nsk-learn"; got != want {
		t.Errorf("遮蔽結果為 %q，預期 %q", got, want)
	}
	for _, part := range []string{"aB", "ABc"} { // 夾雜處在任何位置都算，總長 16 字元起
		for size, want := range map[int]bool{15: false, 16: true} {
			for at := range size - len(part) + 1 {
				check("sk-"+strings.Repeat("-", at)+part+strings.Repeat("-", size-len(part)-at), want)
			}
		}
	}

	rnd := rand.New(rand.NewSource(10))
	pick := func(from string, n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = from[rnd.Intn(len(from))]
		}
		return string(b)
	}
	const lower, upper, digits = "abcdefghijklmnopqrstuvwxyz", "ABCDEFGHIJKLMNOPQRSTUVWXYZ", "0123456789"
	word := func() string { // 全小寫、全大寫或首字大寫
		n := 1 + rnd.Intn(15)
		return []string{pick(lower, n), pick(upper, n), pick(upper, 1) + pick(lower, n-1)}[rnd.Intn(3)]
	}
	words := func() string {
		text := word()
		for range 1 + rnd.Intn(4) {
			text += pick("-_", 1) + word()
		}
		return text
	}
	insert := func(text, part string) string {
		at := rnd.Intn(len(text) + 1)
		return text[:at] + part + text[at:]
	}
	for range 5000 {
		name := words()
		front := fronts[rnd.Intn(4)]
		check("sk-"+front+name, false)
		check("sk-"+front+insert(name, pick(digits, 1)), len(name)+1 >= 12)
		check("sk-"+name+"-"+pick(lower+upper, 16+rnd.Intn(30)), true)
		check("sk-"+name+"_"+pick(lower, 1)+pick(upper, 1)+pick(lower, 1)+pick(upper, 11), true)
		hex := []string{"abcdef", "ABCDEF", "abcdef0123456789"}[rnd.Intn(3)]
		uuid := pick(hex, 8) + "-" + pick(hex, 4) + "-" + pick(hex, 4) + "-" + pick(hex, 4) + "-" + pick(hex, 12)
		check("sk-"+uuid, true)
		check("sk-"+name+"-"+uuid, true)
		check("sk-"+pick(lower+upper+digits+"-_", 22+rnd.Intn(80)), true) // 一般隨機值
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
		"project-show": nil, "project-update": nil, "settings": nil, "claude-session-start": nil, "memory-sync": {"--confirm"},
		"keeper-status": nil, "keeper-done": nil,
		"memory-archive": nil, "memory-forget": nil, "memory-restore": nil, "memory-purge": nil, // 只接受識別、版本與代碼，不保存任何輸入
		"memory-import": nil, "memory-import-source": nil, "memory-import-apply": nil, "memory-history": nil, // 前三者的來源與代號在下面準備
	}
	last := map[string][]string{"keeper-done": {"memory-dedupe"}} // 必須放在參數之後的內容
	option := regexp.MustCompile(`(?m)^  -([a-z-]+) \S`)          // 沒有值的開關不列入
	for kind, secret := range map[string]string{
		"私鑰": "-----BEGIN " + "PRIVATE KEY-----\nU1lOVEh/VElDVEVTVA==", "標示詞": "password=U1lOVEh/VElDVEVTVA",
		"整理後消失": "-----BEGIN " + "PRIVATE KEY-----\nU1lOVEh/../VElDVEVTVA==", "整理後改變": "https://u:VElDVEVTVA@example.invalid/x",
	} {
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
				if len(options) == 0 && name != "memory-read" && name != "claude-session-start" { // 啟動 Hook 沒有帶值的參數
					t.Errorf("%s 沒有列出參數", name)
				}
				home := newUser(t)
				t.Setenv("MUNIN_EPHEMERAL", "0")
				if name != "memory-init" {
					memoryInit(t, exitOK)
				}
				if strings.HasPrefix(name, "memory-import") {
					note := filepath.Join(t.TempDir(), "note.md")
					write(t, note, "- 合成的筆記\n")
					allow(t, "document", note)
					switch name {
					case "memory-import-source":
						args = []string{"--allow", "document", "--path", note, "--confirm"}
					case "memory-import-apply":
						_, items := wantWaiting(t, 1)
						args = append([]string{"--item", items[0][0]}, asPreference("global", "例", "正文")...)
					}
				}
				var tries [][]string
				for _, m := range options {
					for _, form := range []string{"%s", "project:%s", "account:%s=read-only"} {
						tries = append(tries, append(append(slices.Clone(args), "--"+m[1], fmt.Sprintf(form, secret)), last[name]...))
					}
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
				if filepath.Clean(secret) != secret {
					continue // 工作目錄是整理過的路徑，見 TestPathsAreCheckedAsEntered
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

// B12：「..」經整理後，憑證就認不出來。所有路徑都先以收到的原值檢查，被拒時不變更任何資料。
func TestPathsAreCheckedAsEntered(t *testing.T) {
	const begin = "-----BEGIN " + "PRIVATE KEY-----\nU1lOVEh"
	for kind, secret := range map[string]string{
		"上層目錄": begin + "/../VElDVEVTVA==", "網址": "https://u:VElDVEVTVA@example.invalid/x", "單斜線的網址": "https:/u:VElDVEVTVA@example.invalid/x",
	} {
		t.Run(kind, func(t *testing.T) {
			home := newUser(t)
			t.Setenv("MUNIN_EPHEMERAL", "0")
			if strings.Contains(secret, ":") {
				hosttrap.SkipOnWindows(t, "檔名不能含冒號")
			}
			work := newProject(t, t.TempDir(), "甲")
			// 整理後的位置都存在，檢查失效時命令會成功並保存。
			write(t, filepath.Join(work, "docs", secret), "文件\n")
			if os.MkdirAll(filepath.Join(work, secret), 0o700) != nil || os.MkdirAll(filepath.Join(work, begin), 0o700) != nil {
				t.Skip("檔案系統不接受這個名稱")
			}
			refused := func(code int, args ...string) {
				t.Helper()
				before := snapshot(t, home)
				out := munin(t, code, args...)
				wantContains(t, out, "任何參數都不能放行", "它在")
				wantLacks(t, out, "U1lO", "VElD", "既有概覽或當日摘要")
				wantSame(t, before, snapshot(t, home))
			}
			t.Chdir(work)
			refused(exitUsage, "memory-init", "--data-root", secret, "--confirm")
			newMachine(t)
			t.Setenv("HOME", home)
			refused(exitFailed, "requirement-backup", "--data-root", secret, "--confirm")
			refused(exitFailed, "requirement-setup", "--data-root", secret, "--confirm")

			memoryInit(t, exitOK)
			for _, dir := range []string{secret, work + "/" + secret} {
				refused(exitUsage, "project-show", "--dir", dir)
				refused(exitUsage, "project-update", "--dir", dir)
				refused(exitUsage, "memory-access", "--ephemeral-dir", dir, "--confirm")
				refused(exitUsage, "memory-import-source", "--allow", "document", "--path", dir, "--confirm")
			}
			t.Chdir(filepath.Join(work, "docs"))
			refused(exitUsage, "project-update", "--doc", secret)
			t.Chdir(work + "/" + secret) // 環境提供的工作目錄可能沒有整理過
			for _, args := range [][]string{{"project-show"}, {"project-update"}, {"project-update", "--dir", "./"}, {"memory-access", "--ephemeral-dir", "."}} {
				refused(exitUsage, args...)
			}
		})
	}
}

// B12：每個路徑入口都檢查原值，也檢查解開連結後的位置。被拒時不變更任何資料。
func TestEveryPathInputIsFullyChecked(t *testing.T) {
	for name, path := range map[string]string{
		"整理成目前目錄": "password=VElDVEVT/..", "整理後消失": "password=VElDVEVT/../plain", "連結": "alias", "連結之內": "alias/sub", "失效的連結": "dangling", "失效的連結之內": "dangling/sub", "多層連結": "twice",
		"缺少的位置之後": "partial", "缺少的位置之後再往下": "partial/sub", "多層後才缺少": "chain/sub", "完整路徑的連結": "absolute/sub", "目標整理後消失": "detour", "與後面的部分合起來": "cut/VElDgone",
	} {
		t.Run(name, func(t *testing.T) {
			home := newUser(t)
			t.Setenv("MUNIN_EPHEMERAL", "0")
			work := newProject(t, t.TempDir(), "甲")
			for _, dir := range []string{"password=VElDVEVT/sub", "plain", "my-token"} {
				if os.MkdirAll(filepath.Join(work, dir), 0o700) != nil {
					t.Skip("檔案系統不接受這個名稱")
				}
			}
			for link, target := range map[string]string{"alias": "password=VElDVEVT", "twice": "alias", "dangling": "password=VElDgone", "benign": "plain",
				"partial": "missing/password=VElDgone", "chain": "partial", "absolute": filepath.Join(work, "missing", "password=VElDgone"), "detour": "password=VElDVEVT/../plain", "cut": "password=", "later": "missing/plain"} {
				if os.Symlink(target, filepath.Join(work, link)) != nil {
					t.Skip("無法建立符號連結")
				}
			}
			refused := func(code int, args ...string) {
				t.Helper()
				before := snapshot(t, home)
				out := munin(t, code, args...)
				wantContains(t, out, "任何參數都不能放行", "它在")
				wantLacks(t, out, "VElD")
				wantSame(t, before, snapshot(t, home))
			}
			t.Chdir(work)
			paths := []string{path, "./" + path, work + "/" + path}
			for _, path := range paths {
				refused(exitUsage, "memory-init", "--data-root", path, "--confirm")
			}
			newMachine(t)
			t.Setenv("HOME", home)
			for _, path := range paths {
				refused(exitFailed, "requirement-backup", "--data-root", path, "--confirm")
				refused(exitFailed, "requirement-setup", "--data-root", path, "--confirm")
			}
			memoryInit(t, exitOK)
			for _, path := range paths {
				refused(exitUsage, "project-show", "--dir", path)
				refused(exitUsage, "project-update", "--dir", path)
				refused(exitUsage, "memory-access", "--ephemeral-dir", path, "--ephemeral-dir", "plain", "--confirm")
				refused(exitUsage, "project-update", "--doc", path)
			}
			refused(exitUsage, "memory-import-source", "--allow", "document", "--path", work+"/"+path, "--confirm") // 只接受完整路徑
			t.Chdir(t.TempDir())                                                                                    // 文件以專案根目錄為準，與目前的工作目錄無關
			refused(exitUsage, "project-update", "--dir", work, "--doc", path)
			t.Chdir(work)

			// 沒有憑證的連結與尚未建立的位置照常使用，保存使用者指定的名稱。
			munin(t, exitOK, "memory-access", "--ephemeral-dir", "benign", "--ephemeral-dir", "my-token/new", "--ephemeral-dir", "my-token/..", "--ephemeral-dir", "later/new")
			wantContains(t, munin(t, exitOK, "memory-access", "--list"), filepath.Join(work, "benign"), filepath.Join(work, "my-token", "new"))
			write(t, filepath.Join(work, "plain", "a.md"), "文件\n")
			munin(t, exitFailed, "project-update", "--doc", "benign/a.md") // 目前的目錄已是隨拋工作目錄，只能讀取
			t.Chdir(t.TempDir())
			wantContains(t, munin(t, exitOK, "project-update", "--dir", work, "--doc", "benign/a.md"), filepath.Join("benign", "a.md"))
		})
	}

	home := newUser(t)
	work := t.TempDir()
	// 整理後才成為含帳號密碼的網址，實際位置則沒有。
	joined := filepath.Join(work, "https:")
	if os.MkdirAll(filepath.Join(joined, "plain"), 0o700) != nil || os.Symlink("plain", filepath.Join(joined, "user:synthetic@host")) != nil {
		t.Skip("檔案系統不接受這個名稱")
	}
	wantContains(t, memoryInit(t, exitUsage, "--data-root", joined+"/plain/../user:synthetic@host", "--confirm"), "它在")
	wantSame(t, map[string]string{}, snapshot(t, home))

	// 相對路徑以目前的工作目錄為準，因此工作目錄的原值也要檢查。
	begin := "-----BEGIN " + "PRIVATE KEY-----\nU1lOVEh"
	if os.MkdirAll(filepath.Join(work, begin), 0o700) != nil || os.MkdirAll(filepath.Join(work, "sub"), 0o700) != nil {
		t.Skip("檔案系統不接受這個名稱")
	}
	t.Chdir(work + "/" + begin + "/..")
	wantContains(t, memoryInit(t, exitUsage, "--data-root", "sub", "--confirm"), "它在")
	wantSame(t, map[string]string{}, snapshot(t, home))
}

// B12：無法確認連結指向哪裡時拒絕，不變更任何資料。
func TestUnconfirmableLinksAreRefused(t *testing.T) {
	home := newUser(t)
	t.Setenv("MUNIN_EPHEMERAL", "0")
	work := newProject(t, t.TempDir(), "甲")
	closed := filepath.Join(work, "closed")
	if os.MkdirAll(filepath.Join(closed, "inside"), 0o700) != nil || os.Chmod(closed, 0) != nil {
		t.Fatal("無法建立測試目錄")
	}
	t.Cleanup(func() { os.Chmod(closed, 0o700) })
	paths := []string{"loop", "loop/sub", "beyond"}
	for link, target := range map[string]string{"loop": "back", "back": "loop", "beyond": "missing/../plain", "hidden": "closed/inside"} {
		if os.Symlink(target, filepath.Join(work, link)) != nil {
			t.Skip("無法建立符號連結")
		}
	}
	if _, err := os.ReadDir(closed); err != nil { // 以系統管理員執行時仍可讀取
		paths = append(paths, "hidden", "closed/inside")
	}
	t.Chdir(work)
	refused := func(code int, args ...string) {
		t.Helper()
		before := snapshot(t, home)
		wantContains(t, munin(t, code, args...), "無法確認路徑中的連結")
		wantSame(t, before, snapshot(t, home))
	}
	for _, path := range paths {
		refused(exitFailed, "memory-init", "--data-root", path, "--confirm")
	}
	memoryInit(t, exitOK)
	for _, path := range paths {
		refused(exitUsage, "project-show", "--dir", path)
		refused(exitUsage, "project-update", "--dir", path)
		refused(exitUsage, "project-update", "--doc", path)
		refused(exitUsage, "memory-access", "--ephemeral-dir", path)
	}
}

// B12：私鑰的每一行都以「## 」開頭時會被切成不同條目。起始標記之後的內容以整個檔案判斷，都不提供。
func TestNothingAfterThePEMMarkerIsRead(t *testing.T) {
	const begin, ask = "-----BEGIN " + "PRIVATE KEY-----", "先向使用者說明"
	key := begin + "\n## U1lOVEhF\n## VElDVEVT\nVEhFVElD\n## -----END PRIVATE KEY-----\n"
	for name, start := range map[string]string{
		"手寫標題": "## " + key, "手寫正文": "## 部署\n" + key, "條目正文": lesson(50, "red", "部署", `"global"`, key),
		"全形": "## 部署\n" + strings.Replace(key, "-----BEGIN", "－－－－－ＢＥ\u200bＧＩＮ", 1), "檔案標題": "# 說明 " + key,
		"條目標題":   lesson(50, "red", "部署 "+begin, `"global"`, "U1lOVEhF"),
		"認得的欄位":  strings.Replace(lesson(50, "red", "部署", `"global"`, "U1lOVEhF"), "部署的原因", begin, 1),
		"不認得的欄位": strings.Replace(lesson(50, "red", "部署", `"global"`, "U1lOVEhF"), `"sources"`, `"note":"`+begin+`","sources"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			for _, file := range []string{"lessons/red/x.md", "RULES.md", "private/lessons/red/x.md"} {
				f := newReadFixture(t)
				f.add(t, file, "## 之前的部署\n先備份\n\n"+start+
					lesson(51, "red", "之後的部署", `"global"`, "先通知")+
					strings.Replace(lesson(52, "red", "SURBRVJST1I", `"global"`, "狀態錯誤"), `"active"`, `"actve"`, 1))
				before := snapshot(t, f.home)
				for _, args := range [][]string{{"memory-read"}, {"memory-check", "部署"}, {"memory-search", "部署"},
					{"memory-search", "U1lOVEhF"}, {"memory-search", "--deep", "VEhFVElD"}, {"memory-search", "SURBRVJST1I"}} {
					out := munin(t, exitOK, args...)
					wantContains(t, out, file+"：", ask)
					wantLacks(t, out, "SURB", "U1lO", "VElD", "VEhF", "先通知", "狀態錯誤", "m-0000000000000033", "[紅燈] 之後")
					if args[len(args)-1] == "部署" {
						wantContains(t, out, "必讀的紅燈教訓未提供")
					}
				}
				if name != "檔案標題" { // 不是二級標題，與前一段是同一筆
					wantContains(t, munin(t, exitOK, "memory-search", "之前的部署"), "之前的部署", "先備份")
				}
				wantSame(t, before, snapshot(t, f.home))
			}
		})
	}

	t.Run("專案概覽", func(t *testing.T) {
		f := newReadFixture(t)
		path := filepath.Join(f.library, "project-overviews", f.idA+".md")
		data, _ := os.ReadFile(path)
		write(t, path, "## 筆記\n"+key+string(data))
		before := snapshot(t, f.home)
		for _, out := range []string{munin(t, exitOK, "project-show", "--dir", f.a), munin(t, exitFailed, "project-update", "--dir", f.a, "--seen", seen(t, f.a), "--summary", "新簡介"), munin(t, exitOK, "memory-read")} {
			wantContains(t, out, "起始標記", f.idA)
			wantLacks(t, out, "U1lO", "甲簡介")
		}
		wantSame(t, before, snapshot(t, f.home))
	})

	// 寫入與讀取一致：不回報已保存卻讀不到，也不因改寫而讓剩下的私鑰變成可以讀取。
	t.Run("寫入", func(t *testing.T) {
		f := newReadFixture(t)
		f.add(t, "PREFERENCES.md", item(60, "登入", "preference", `"global"`, "active", "", begin+"\nU1lOVEhF"))
		target := []string{"--basis", "requested", "--id", "m-000000000000003c", "--body", "改用管理員"}
		version := func() string {
			data, _ := os.ReadFile(filepath.Join(f.library, "PREFERENCES.md"))
			entries := memory.ParseDocument(data).Entries()
			return entries[len(entries)-1].Version()
		}
		before := snapshot(t, f.home)
		wantContains(t, remember(t, exitFailed, preference("新的", "正文")...), "起始標記", "未變更", "PREFERENCES.md")
		wantSame(t, before, snapshot(t, f.home))
		last := version()
		f.add(t, "PREFERENCES.md", "## VElDVEVT\n")
		before = snapshot(t, f.home)
		wantContains(t, remember(t, exitFailed, append(target, "--seen", last)...), "起始標記", "未變更")
		wantSame(t, before, snapshot(t, f.home))

		path := filepath.Join(f.library, "PREFERENCES.md")
		data, _ := os.ReadFile(path)
		write(t, path, strings.Replace(string(data), "## VElDVEVT\n", "", 1))
		before = snapshot(t, f.home)
		wantContains(t, remember(t, exitFailed, append(target, "--seen", version())...), "起始標記", "未變更") // 後面有沒有其他內容，結果都相同
		wantSame(t, before, snapshot(t, f.home))

		write(t, path, item(60, "登入", "preference", `"global"`, "active", "", "舊值")) // 使用者移除整段後恢復正常
		remember(t, exitOK, append(target, "--seen", version())...)
		remember(t, exitOK, preference("新的", "正文")...)
		wantContains(t, munin(t, exitOK, "memory-search", "登入"), "改用管理員")
		wantContains(t, munin(t, exitOK, "memory-search", "新的"), "正文")
	})
}

// B12：起始標記之後的內容不能經由任何寫入路徑帶到別處，也不能因標記被移除而變成可以讀取。
// 命令由程式列舉，新增的命令沒有列入時測試失敗。
func TestMaskedContentIsNeverReused(t *testing.T) {
	const begin, secret = "-----BEGIN " + "PRIVATE KEY-----", "U1lOVEhFVElD"
	const visible, masked = "m-0000000000000040", "m-0000000000000041"
	today := now().Format("2006-01-02")
	// 標記相對於被遮蔽條目的位置。
	places := map[string]func(entry string) string{
		"前面的內容": func(entry string) string { return "## 金鑰\n" + begin + "\n\n" + entry },
		"標題":    func(entry string) string { return strings.Replace(entry, "\n<!--", " "+begin+"\n<!--", 1) },
		"認得的欄位": func(entry string) string {
			return strings.Replace(entry, `"sources":[`, `"sources":["user:`+begin+`",`, 1)
		},
		"不認得的欄位": func(entry string) string {
			return strings.Replace(entry, `"sources"`, `"note":"`+begin+`","sources"`, 1)
		},
	}
	type fixture struct {
		readFixture
		version func(id string) string // 記憶庫中該識別的版本
	}
	fill := func(id int, status, level, extra string) string { // 每個可沿用的欄位都有片段
		if level != "" {
			extra += fmt.Sprintf(`,"level":%q,"time":"2026-01-06"`, level)
			return strings.Replace(item(id, "登入", "lesson", `"global"`, status, extra+`,"reason":"`+secret+`","exceptions":["`+secret+`"]`, secret), "user:2026-01-05", "user:"+secret, 1)
		}
		return strings.Replace(item(id, "登入", "preference", `"global"`, status, extra, secret), "user:2026-01-05", "user:"+secret, 1)
	}
	replaces := `,"replaces":"` + visible + `"`
	correct := func(more ...string) func(f fixture) []string {
		return func(f fixture) []string {
			return append([]string{"memory-write", "--basis", "requested", "--confirm", "--id", masked, "--seen", f.version(masked)}, more...)
		}
	}
	project := func(more ...string) func(f fixture) []string {
		return func(f fixture) []string {
			return append([]string{"project-update", "--dir", f.a, "--seen", seen(t, f.a)}, more...)
		}
	}
	overview := func(t *testing.T, f fixture, mask func(string) string) {
		path := filepath.Join(f.library, "project-overviews", f.idA+".md")
		data, _ := os.ReadFile(path)
		write(t, path, mask(strings.Replace(string(data), "甲簡介", secret, 1)))
	}
	type path struct {
		name  string
		setup func(t *testing.T, f fixture, mask func(string) string)
		args  func(f fixture) []string
		code  int
	}
	in := func(file, before string, entry string) func(t *testing.T, f fixture, mask func(string) string) {
		return func(t *testing.T, f fixture, mask func(string) string) { f.add(t, file, before+mask(entry)) }
	}
	current := item(0x40, "登入", "preference", `"global"`, "active", "", "舊值")
	accept := func(id, now string) func(f fixture) []string {
		return func(f fixture) []string {
			args := []string{"memory-pending", "--id", id, "--seen", f.version(id), "--accept", "--not-secret"}
			if now != "" {
				args = append(args, "--current", f.version(now))
			}
			return args
		}
	}
	stop := func(command string, more ...string) func(f fixture) []string {
		return func(f fixture) []string {
			return append([]string{command, "--confirm", "--id", masked, "--seen", f.version(masked)}, more...)
		}
	}
	paths := []path{
		{"採用後更新現值", in("PREFERENCES.md", current, fill(0x41, "pending", "", replaces)), accept(masked, visible), exitFailed},
		{"採用成為新條目", in("PREFERENCES.md", "", fill(0x41, "pending", "", "")), accept(masked, ""), exitFailed},
		{"採用到另一個檔案", func(t *testing.T, f fixture, mask func(string) string) {
			f.add(t, "lessons/red/x.md", lesson(0x40, "red", "登入", `"global"`, "舊值"))
			f.add(t, "lessons/orange/x.md", mask(fill(0x41, "pending", "orange", replaces)))
		}, accept(masked, visible), exitFailed},
		{"採用時現值被遮蔽，並搬到另一個檔案", func(t *testing.T, f fixture, mask func(string) string) {
			f.add(t, "lessons/red/x.md", mask(fill(0x41, "active", "red", "")))
			f.add(t, "lessons/orange/x.md", lesson(0x40, "orange", "登入", `"global"`, "新值"))
			path := filepath.Join(f.library, "lessons", "orange", "x.md")
			data, _ := os.ReadFile(path)
			write(t, path, strings.Replace(string(data), `"status":"active"`, `"status":"pending","replaces":"`+masked+`"`, 1))
		}, accept(visible, masked), exitFailed},
		{"捨棄", in("PREFERENCES.md", current, fill(0x41, "pending", "", replaces)), func(f fixture) []string {
			return []string{"memory-pending", "--id", masked, "--seen", f.version(masked), "--discard"}
		}, exitFailed},
		{"更正標題", in("PREFERENCES.md", "", fill(0x41, "active", "", "")), correct("--title", "新標題"), exitFailed},
		{"更正標題與正文", in("PREFERENCES.md", "", fill(0x41, "active", "", "")), correct("--title", "新標題", "--body", "新正文"), exitFailed},
		{"更正並搬到另一個檔案", in("lessons/red/x.md", "", fill(0x41, "active", "red", "")), correct("--title", "新標題", "--level", "orange"), exitFailed},
		{"更正時提到標示詞", in("PREFERENCES.md", "", strings.Replace(fill(0x41, "active", "", ""), secret, secret+" 密碼", 1)), correct("--title", "新標題"), exitFailed},
		{"更正時版本不符", in("PREFERENCES.md", "", fill(0x41, "active", "", "")), func(f fixture) []string {
			return []string{"memory-write", "--basis", "requested", "--id", masked, "--seen", "0", "--title", "新標題"}
		}, exitFailed},
		{"新增同主題的內容", in("PREFERENCES.md", "", fill(0x41, "active", "", "")), func(fixture) []string {
			return append([]string{"memory-write"}, preference("登入", "新值")...)
		}, exitFailed},
		{"另存與候選相同的內容", in("PREFERENCES.md", current, fill(0x41, "pending", "", replaces)), func(fixture) []string {
			return append([]string{"memory-write"}, preference("登入", secret, "--source", "user:"+secret)...)
		}, exitFailed},
		{"更正成與候選相同的內容", in("PREFERENCES.md", current, fill(0x41, "pending", "", replaces)), func(f fixture) []string {
			return []string{"memory-write", "--basis", "requested", "--id", visible, "--seen", f.version(visible), "--body", "新值"}
		}, exitOK},
		{"專案名稱", overview, project("--name", "新名稱"), exitFailed},
		{"專案簡介", overview, project("--summary", "新簡介"), exitFailed},
		{"專案進度", overview, project("--progress", "新進度"), exitFailed},
		{"每日摘要", func(t *testing.T, f fixture, mask func(string) string) {
			path := filepath.Join(f.library, "daily", today+".md")
			data, _ := os.ReadFile(path)
			write(t, path, mask(strings.Replace(string(data), "- 甲進度", "- "+secret, 1)))
		}, project("--progress", "新進度"), exitFailed},
		{"封存", in("PREFERENCES.md", "", fill(0x41, "active", "", "")), stop("memory-archive"), exitFailed},
		{"恢復使用", in("archive/PREFERENCES.md", "", fill(0x41, "archived", "", "")), stop("memory-archive", "--undo"), exitFailed},
		{"封存時目的檔案被遮蔽", func(t *testing.T, f fixture, mask func(string) string) {
			f.add(t, "PREFERENCES.md", current)
			f.add(t, "archive/PREFERENCES.md", mask(fill(0x41, "archived", "", "")))
		}, func(f fixture) []string {
			return []string{"memory-archive", "--id", visible, "--seen", f.version(visible)}
		}, exitFailed},
		{"遺忘", in("PREFERENCES.md", "", fill(0x41, "active", "", "")), stop("memory-forget"), exitFailed},
		{"徹底刪除", in("PREFERENCES.md", "", fill(0x41, "active", "", "")), func(fixture) []string { return []string{"memory-purge", "--id", masked} }, exitFailed},
		{"復原時原本的檔案被遮蔽", func(t *testing.T, f fixture, mask func(string) string) {
			f.add(t, "PREFERENCES.md", current)
			munin(t, exitOK, "memory-forget", "--id", visible, "--seen", f.version(visible))
			f.add(t, "PREFERENCES.md", mask(fill(0x41, "active", "", "")))
		}, func(fixture) []string { return []string{"memory-restore", "--id", visible} }, exitFailed},
	}

	covered := map[string]bool{ // 不寫入條目的命令。memory-sync 的接收見 TestReceivingLeavesMaskedFilesAlone
		"memory-init": true, "memory-access": true, "memory-read": true, "memory-check": true, "memory-search": true, "memory-policy": true, "project-show": true, "memory-sync": true,
		"settings": true, "claude-session-start": true, "keeper-status": true, "keeper-done": true,
		"memory-import-source": true, "memory-history": true,
		"memory-import": true, "memory-import-apply": true, // 會寫入，見 TestImportNeverReusesMaskedContent
	}
	start := func(t *testing.T) fixture {
		f := fixture{readFixture: newReadFixture(t)}
		f.version = func(id string) string {
			for name, text := range snapshot(t, f.library) { // 被遮蔽的條目讀不到，因此由檔案原文計算
				for _, raw := range strings.Split("\n"+text, "\n## ")[1:] {
					if strings.HasSuffix(name, ".md") && strings.Contains(raw, `"id":"`+id+`"`) {
						return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.TrimRight("## "+raw, " \t\r\n"))))
					}
				}
			}
			t.Fatalf("找不到 %s", id)
			return ""
		}
		return f
	}
	// 執行後片段仍不能讀取，被拒時沒有任何變更。
	check := func(t *testing.T, f fixture, code int, args []string) {
		t.Helper()
		if code != exitOK && !strings.Contains(strings.Join(args, " "), secret) {
			wantLacks(t, munin(t, exitOK, "memory-pending"), secret, "--accept")
		}
		before := snapshot(t, f.home)
		out := munin(t, code, args...)
		wantLacks(t, out, secret, masked, "--accept", "--not-secret", "已保存為待確認")
		if code != exitOK {
			wantContains(t, out, "起始標記", "未變更", ".md")
			wantSame(t, before, snapshot(t, f.home))
		}
		for _, read := range [][]string{{"memory-read"}, {"memory-check", "登入"}, {"memory-search", "登入"}, {"memory-search", "--deep", "登入"}, {"memory-pending"}, {"project-show", "--dir", f.a}} {
			wantLacks(t, munin(t, exitOK, read...), secret, begin, masked)
		}
	}
	for _, p := range paths {
		for place, mask := range places {
			t.Run(p.name+"/"+place, func(t *testing.T) {
				f := start(t)
				p.setup(t, f, mask)
				args := p.args(f)
				covered[args[0]] = true
				check(t, f, p.code, args)
			})
		}
	}
	for name := range commands {
		if maskSecrets(name) && !covered[name] {
			t.Errorf("%s 沒有列入檢查", name)
		}
	}

	// 有被遮蔽的內容時列出檔案，不列出識別，也不提供命令。
	t.Run("列出候選", func(t *testing.T) {
		f := start(t)
		f.add(t, "PREFERENCES.md", current+places["前面的內容"](fill(0x41, "pending", "", replaces)))
		out := munin(t, exitOK, "memory-pending")
		wantContains(t, out, "待確認：1 項", "PREFERENCES.md", "起始標記", "不能採用", "自行開啟檔案")
		wantLacks(t, out, masked, f.version(masked), "--discard", "--accept", secret)
		if named := munin(t, exitOK, "memory-pending", "--id", masked, "--seen", f.version(masked)); named != out {
			t.Errorf("指定被遮蔽的識別時結果不同：\n%s", named)
		}
	})
	// 有效內容更正成相同內容時，一般候選會自動移除，被遮蔽的候選則留給使用者處理。
	t.Run("相同內容的候選", func(t *testing.T) {
		for _, mask := range places {
			f := start(t)
			f.add(t, "PREFERENCES.md", current+mask(item(0x41, "登入", "preference", `"global"`, "pending", replaces, "新值")))
			path := filepath.Join(f.library, "PREFERENCES.md")
			data, _ := os.ReadFile(path)
			_, hidden, _ := strings.Cut(string(data), "舊值") // 現值以後的全部原文
			munin(t, exitOK, "memory-write", "--basis", "requested", "--id", visible, "--seen", f.version(visible), "--body", "新值")
			if data, _ := os.ReadFile(path); !strings.Contains(hidden, masked) || !strings.HasSuffix(string(data), "\n新值"+hidden) {
				t.Errorf("被遮蔽的原文改變：\n%s\n----\n%s", hidden, data)
			}
		}
	})
	// 標記在條目的正文時，移除標記會讓後面的內容變成可以讀取。
	for name, args := range map[string]func(f fixture) []string{
		"更正正文": func(f fixture) []string {
			return []string{"memory-write", "--basis", "requested", "--confirm", "--id", visible, "--seen", f.version(visible), "--body", "新正文"}
		},
		"更正並搬移": func(f fixture) []string {
			return []string{"memory-write", "--basis", "requested", "--confirm", "--id", visible, "--seen", f.version(visible), "--body", "新正文", "--level", "orange"}
		},
		"捨棄": func(f fixture) []string {
			return []string{"memory-pending", "--id", "m-0000000000000042", "--seen", f.version("m-0000000000000042"), "--discard"}
		},
	} {
		t.Run("移除標記/"+name, func(t *testing.T) {
			f := start(t)
			first := lesson(0x40, "red", "部署", `"global"`, begin)
			if name == "捨棄" {
				first = strings.Replace(lesson(0x42, "red", "部署", `"global"`, begin), `"active"`, `"pending"`, 1)
			}
			f.add(t, "lessons/red/x.md", first+fill(0x41, "active", "red", ""))
			check(t, f, exitFailed, args(f))
		})
	}
	// 概覽只取代其中一行，標記所在行以後的其他行不能留下。
	t.Run("移除標記/專案簡介", func(t *testing.T) {
		f := start(t)
		overview(t, f, func(entry string) string { return strings.Replace(entry, secret, begin+"\n"+secret, 1) })
		check(t, f, exitFailed, project("--summary", "新簡介")(f))
	})
	// 其他模組以 ParseDocument 讀取、SaveEntry 寫入，讀不到就無從寫入。
	t.Run("ParseDocument", func(t *testing.T) {
		for place, mask := range places {
			if got := memory.ParseDocument([]byte(current + mask(fill(0x41, "active", "", "")))).Entries(); len(got) != 1 || got[0].ID != visible {
				t.Errorf("%s：讀出被遮蔽的條目，可以寫到另一個檔案：%+v", place, got)
			}
		}
	})
}

// B12：起始標記之後的任何欄位都不輸出，也不用來組成命令。
func TestNoMaskedFieldIsShown(t *testing.T) {
	const begin, part = "-----BEGIN " + "PRIVATE KEY-----", "U1lOVEhF"
	for _, status := range []string{"active", "pending", "archived", part} {
		for _, c := range []struct{ file, kind, scope string }{
			{"PREFERENCES.md", "preference", "global"}, {"PREFERENCES.md", part, "domain:" + part}, {"lessons/red/x.md", "lesson", "global"}, {"private/RULES.md", "rule", "ai:" + part},
			{"project-overviews/p-00000000000000aa.md", "overview", "project:" + part}, {"private/project-overviews/p-00000000000000aa.md", "overview", "project:p-00000000000000aa"}, {"daily/2026-01-05.md", "daily", "project:" + part},
		} {
			t.Run(status+"/"+c.file+"/"+c.scope, func(t *testing.T) {
				library := newMemory(t)
				work := newProject(t, filepath.Join(t.TempDir(), part[:4]), "甲") // 與概覽同名才會列為可能的專案
				t.Chdir(work)
				write(t, filepath.Join(library, filepath.FromSlash(c.file)), fmt.Sprintf(
					`## %s
<!-- munin {"note":%q,"id":%q,"kind":%q,"scope":[%q],"sources":["user:%s","project:%s/x.md"],"status":%q,"level":%q,"reason":%q,"time":%q,"exceptions":[%q],"replaces":%q} -->
- %s
`, part[:4], begin, part, c.kind, c.scope, part, part, status, part, part, part, part, part, part))
				before := snapshot(t, library)
				for _, args := range [][]string{{"memory-read"}, {"memory-check", part}, {"memory-search", part}, {"memory-search", "--deep", part}, {"memory-pending"},
					{"project-show", "--project", "p-00000000000000aa"}, {"project-show"}, {"project-update", "--summary", "簡介"}, {"project-update", "--project", "p-00000000000000aa", "--summary", "簡介"},
					{"memory-write", "--basis", "requested", "--id", "m-0000000000000001", "--seen", "0", "--title", "新標題"}} {
					var out bytes.Buffer
					run(args, &out, &out)
					wantLacks(t, strings.NewReplacer(work, "<專案>", library, "<記憶庫>").Replace(out.String()), part, begin) // 暫存路徑含測試名稱
				}
				for name, text := range before { // 原文保留在原檔案
					if got := snapshot(t, library)[name]; !strings.HasPrefix(got, text) {
						t.Errorf("%s 的內容改變：\n%s", name, got)
					}
				}
			})
		}
	}
}

// B12：有內容被遮蔽的檔案只對能讀取它的對話列出位置，每個檔案一次，不妨礙其他內容。
func TestMaskedFilesAreReportedByLocation(t *testing.T) {
	const begin, ask = "-----BEGIN " + "PRIVATE KEY-----", "先向使用者說明"
	masked := func(kind, scope, status string) string { // 標記在第一筆的標題，兩筆都在標記之後
		return item(0x41, begin, kind, scope, status, "", "甲") + item(0x42, "乙", kind, scope, status, "", "乙")
	}
	f := newReadFixture(t)
	t.Setenv("MUNIN_EPHEMERAL", "0")
	f.add(t, "preferences/old.md", masked("preference", `"global"`, "active"))
	f.add(t, "preferences/b.md", masked("preference", `"project:`+f.idB+`"`, "active"))
	f.add(t, "archive/old.md", masked("preference", `"global"`, "active"))
	current := item(0x43, "登入", "preference", `"global"`, "active", "", "舊值")
	proposal := item(0x44, "登入", "preference", `"global"`, "pending", `,"replaces":"m-0000000000000043"`, "候選")
	f.add(t, "PREFERENCES.md", current+proposal)
	version := func(text string) string { return memory.ParseDocument([]byte(text)).Entries()[0].Version() }

	once := func(out string, files ...string) {
		t.Helper()
		for _, file := range []string{"preferences/old.md", "preferences/b.md", "archive/old.md"} {
			want := 0
			if slices.Contains(files, file) {
				want = 1
			}
			if got := strings.Count(slashed(out), file); got != want {
				t.Errorf("%s 列出 %d 次，預期 %d 次：\n%s", file, got, want, out)
			}
		}
	}
	once(munin(t, exitOK, "memory-read"), "preferences/old.md")
	once(munin(t, exitOK, "memory-search", "--deep", "沒有這個詞"), "preferences/old.md", "archive/old.md")
	once(munin(t, exitOK, "memory-pending"), "preferences/old.md", "preferences/b.md")
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=isolated")
	out := munin(t, exitOK, "memory-pending", "--project", "none")
	once(out, "preferences/old.md")
	wantContains(t, out, "待確認：2 項", "--id m-0000000000000044", "--accept")
	out = remember(t, exitOK, preference("新的", "正文", "--project", "none")...)
	once(out, "preferences/old.md")
	wantContains(t, out, "已保存", "自行開啟檔案移除")
	munin(t, exitOK, "memory-pending", "--id", "m-0000000000000044", "--seen", version(proposal), "--current", version(current), "--accept", "--project", "none")
	memoryAccess(t, exitOK, "--limit", "project:"+f.idB+"=read-write", "--confirm")
	wantContains(t, munin(t, exitOK, "memory-search", "登入"), "候選")

	// 概覽：已登記的位置以檔名對應，其他位置請使用者開啟檔案。
	path := filepath.Join(f.library, "project-overviews", f.idA+".md")
	data, _ := os.ReadFile(path)
	write(t, path, "## 筆記\n"+begin+"\n"+string(data))
	out = munin(t, exitOK, "project-show")
	wantContains(t, out, f.idA+".md", "起始標記")
	wantLacks(t, out, "版本：", "甲簡介")
	const elsewhere = "p-00000000000000cc" // 這台電腦沒有它的位置
	f.add(t, "project-overviews/"+elsewhere+".md", masked("overview", `"project:`+elsewhere+`"`, "active"))
	for _, dir := range []string{newProject(t, filepath.Join(f.home, "丙"), "丙"), t.TempDir()} { // 有無 Git 紀錄
		out = munin(t, exitNeedsConfirm, "project-show", "--dir", dir)
		wantContains(t, out, "自行開啟檔案移除")
		for _, id := range []string{f.idA, elsewhere} {
			if strings.Count(out, id) != 1 {
				t.Errorf("%s 沒有恰好列出一次：\n%s", id, out)
			}
		}
	}
	// 可以讀取的概覽後面還有被遮蔽的內容時，概覽照常顯示，移除整段以後才能更新。
	write(t, path, string(data)+"\n## 筆記\n"+begin+"\n## U1lO\n")
	wantContains(t, munin(t, exitOK, "project-show"), "甲簡介", "版本：")
	wantContains(t, munin(t, exitFailed, "project-update", "--seen", seen(t, f.a), "--summary", "新簡介"), "起始標記", "未變更")
	write(t, path, string(data))
	munin(t, exitOK, "project-update", "--seen", seen(t, f.a), "--summary", "新簡介")
	wantContains(t, munin(t, exitOK, "project-show"), "新簡介")

	// 沒有其他規則時，只有現在的內容會要求先確認。範圍無法辨識時只計入筆數，不指出檔案。
	library := newMemory(t)
	t.Chdir(t.TempDir())
	write(t, filepath.Join(library, "archive", "old.md"), masked("preference", `"global"`, "active"))
	wantLacks(t, munin(t, exitOK, "memory-search", "甲"), ask, "old.md")
	out = munin(t, exitOK, "memory-search", "--deep", "甲")
	wantContains(t, out, "archive/old.md")
	wantLacks(t, out, ask)
	write(t, filepath.Join(library, "rules", "b.md"), masked("rule", `"unknown:bb"`, "active"))
	out = munin(t, exitOK, "memory-search", "甲")
	wantContains(t, out, "1 筆因專案或適用範圍無法辨識", ask) // 標記之後有幾筆不影響
	wantLacks(t, out, "b.md", "unknown:bb")
}

// B12：起始標記之後的內容不參與任何判斷。每條讀取條目後做判斷的路徑都執行兩次，標記之後分別放入會影響判斷與無關的內容，
// 結束碼、輸出與寫入結果必須相同。
func TestMaskedContentNeverAffectsTheResult(t *testing.T) {
	const visible, masked = "m-0000000000000040", "m-0000000000000041"
	const begin = "-----BEGIN " + "PRIVATE KEY-----\n"
	other := item(0x99, "無關", "decision", `"domain:x"`, "archived", "", "無關的內容")
	pref := func(id int, title, scope, status, extra, body string) string {
		return item(id, title, "preference", scope, status, extra, body)
	}
	current := pref(0x40, "登入", `"global"`, "active", "", "舊值")
	replaces := `,"replaces":"` + visible + `"`
	add := func(more ...string) func(readFixture) []string {
		return func(readFixture) []string {
			return append([]string{"memory-write"}, preference("登入", "新值", more...)...)
		}
	}
	correct := func(more ...string) func(readFixture) []string {
		version := memory.ParseDocument([]byte(current)).Entries()[0].Version()
		return func(readFixture) []string {
			return append([]string{"memory-write", "--basis", "requested", "--id", visible, "--seen", version}, more...)
		}
	}
	decide := func(proposal, choice string) func(readFixture) []string {
		e := memory.ParseDocument([]byte(proposal)).Entries()[0]
		return func(readFixture) []string {
			return []string{"memory-pending", "--id", e.ID, "--seen", e.Version(), choice}
		}
	}
	args := func(list ...string) func(readFixture) []string {
		return func(readFixture) []string { return list }
	}
	update := func(more ...string) func(readFixture) []string {
		return func(f readFixture) []string {
			return append([]string{"project-update", "--dir", f.a, "--seen", seen(t, f.a)}, more...)
		}
	}
	inA := func(f readFixture) string { return `"project:` + f.idA + `"` }
	fixed := func(text string) func(readFixture) string { return func(readFixture) string { return text } }
	same := pref(0x41, "登入", `"global"`, "active", "", "新值")
	sameVersion := memory.ParseDocument([]byte(same)).Entries()[0].Version()
	currentVersion := memory.ParseDocument([]byte(current)).Entries()[0].Version()
	archived := pref(0x40, "登入", `"global"`, "archived", "", "舊值")
	archivedVersion := memory.ParseDocument([]byte(archived)).Entries()[0].Version()
	proposal := pref(0x42, "登入", `"global"`, "pending", "", "候選")
	replacing := pref(0x42, "登入", `"global"`, "pending", `,"replaces":"`+masked+`"`, "候選")

	for _, p := range []struct {
		name    string
		visible map[string]string        // 標記以前或其他檔案的內容
		file    string                   // 標記所在的檔案
		match   func(readFixture) string // 會影響判斷的內容
		args    func(readFixture) []string
		code    int
	}{
		{"新增：相同內容", nil, "preferences/old.md", fixed(same), add(), exitOK},
		{"新增：同主題的不同內容", nil, "preferences/old.md", fixed(pref(0x41, "登入", `"global"`, "active", "", "舊值")), add(), exitOK},
		{"新增：範圍較廣的相同內容", nil, "preferences/old.md", fixed(same), func(f readFixture) []string {
			return []string{"memory-write", "--basis", "requested", "--kind", "preference", "--scope", "project:" + f.idA, "--title", "登入", "--body", "新值"}
		}, exitOK},
		{"新增：正文相同而標題不同", nil, "preferences/old.md", fixed(pref(0x41, "舊標題", `"global"`, "active", "", "新值")), add(), exitOK},
		{"新增：另一個保存位置", nil, "private/preferences/old.md", fixed(pref(0x41, "登入", `"global"`, "active", "", "舊值")), add(), exitOK},
		{"新增：同名的手寫內容", nil, "PREFERENCES.md", fixed("## 登入\n手寫的內容\n"), add(), exitFailed},
		{"新增：相同的候選", map[string]string{"PREFERENCES.md": current}, "preferences/old.md", fixed(pref(0x41, "登入", `"global"`, "pending", replaces, "新值")), add(), exitNeedsConfirm},
		{"更正：改成同主題的標題", map[string]string{"PREFERENCES.md": current}, "preferences/old.md", fixed(pref(0x41, "新標題", `"global"`, "active", "", "舊值")), correct("--title", "新標題"), exitFailed},
		{"更正：相同的候選", map[string]string{"PREFERENCES.md": current}, "PREFERENCES.md", fixed(pref(0x41, "登入", `"global"`, "pending", replaces, "新值")), correct("--body", "新值"), exitOK},
		{"更正：指定識別", nil, "preferences/old.md", fixed(same), args("memory-write", "--basis", "requested", "--id", masked, "--seen", sameVersion, "--body", "其他"), exitFailed},
		{"更正：識別重複", map[string]string{"PREFERENCES.md": current}, "preferences/old.md", fixed(pref(0x40, "登入", `"global"`, "active", "", "舊值")), correct("--body", "新值"), exitOK},
		{"候選：列出同主題的現值", map[string]string{"PREFERENCES.md": proposal}, "preferences/old.md", fixed(same), args("memory-pending"), exitOK},
		{"候選：採用時的同主題現值", map[string]string{"PREFERENCES.md": proposal}, "preferences/old.md", fixed(same), decide(proposal, "--accept"), exitFailed},
		{"候選：列出指定的現值", map[string]string{"PREFERENCES.md": replacing}, "preferences/old.md", fixed(same), args("memory-pending"), exitOK},
		{"候選：採用時的指定現值", map[string]string{"PREFERENCES.md": replacing}, "preferences/old.md", fixed(same), decide(replacing, "--accept"), exitFailed},
		{"候選：捨棄", map[string]string{"PREFERENCES.md": replacing}, "preferences/old.md", fixed(same), decide(replacing, "--discard"), exitOK},
		{"候選：指定識別", nil, "preferences/old.md", fixed(pref(0x41, "登入", `"global"`, "pending", "", "新值")),
			decide(pref(0x41, "登入", `"global"`, "pending", "", "新值"), "--discard"), exitFailed},
		{"封存：其他檔案的相同內容", map[string]string{"PREFERENCES.md": current}, "preferences/old.md", fixed(same), args("memory-archive", "--id", visible, "--seen", currentVersion), exitOK},
		{"恢復使用：同主題的現值", map[string]string{"archive/PREFERENCES.md": archived}, "preferences/old.md", fixed(same), args("memory-archive", "--undo", "--id", visible, "--seen", archivedVersion), exitOK},
		{"遺忘：其他檔案的相同內容", map[string]string{"PREFERENCES.md": current}, "preferences/old.md", fixed(pref(0x41, "登入", `"global"`, "active", "", "舊值")), args("memory-forget", "--id", visible, "--seen", currentVersion), exitOK},
		{"遺忘：同一檔案的候選", map[string]string{"PREFERENCES.md": current}, "PREFERENCES.md", fixed(pref(0x41, "登入", `"global"`, "pending", replaces, "新值")), args("memory-forget", "--id", visible, "--seen", currentVersion), exitOK},
		{"徹底刪除：封存的相同內容", map[string]string{"PREFERENCES.md": current}, "archive/old.md", fixed(pref(0x41, "登入", `"global"`, "archived", "", "舊值")), args("memory-purge", "--id", visible), exitNeedsConfirm},
		{"復原：同主題的現值", map[string]string{"PREFERENCES.md": current}, "preferences/old.md", fixed(same), func(readFixture) []string {
			munin(t, exitOK, "memory-forget", "--id", visible, "--seen", currentVersion)
			return []string{"memory-restore", "--id", visible}
		}, exitOK},
		{"專案：當日摘要的條目", nil, "daily/2026-01-06.md", func(f readFixture) string {
			return item(0x41, "甲", "daily", inA(f), "active", "", "- 新進度")
		}, func(f readFixture) []string {
			onDay(t, "2026-01-06")
			return update("--progress", "新進度")(f)
		}, exitFailed},
		{"專案：辨識歸屬", nil, "project-overviews/p-00000000000000cc.md", fixed(item(0x41, "丙", "overview", `"project:p-00000000000000cc"`, "active", "", "- 簡介：丙")), func(f readFixture) []string {
			return []string{"project-show", "--dir", newProject(t, filepath.Join(f.home, "丙"), "丙")}
		}, exitNeedsConfirm},
		{"專案：登記新專案", nil, "project-overviews/p-00000000000000cc.md", fixed(item(0x41, "丙", "overview", `"project:p-00000000000000cc"`, "active", "", "- 簡介：丙")), func(f readFixture) []string {
			return []string{"project-update", "--project", "p-00000000000000cc", "--summary", "新簡介", "--dir", newProject(t, filepath.Join(f.home, "丙"), "丙")}
		}, exitFailed},
		{"專案：其他位置的概覽", nil, "private/notes.md", func(f readFixture) string {
			return item(0x41, "甲", "overview", inA(f), "active", "", "- 簡介：甲")
		}, update("--summary", "新簡介"), exitFailed},
		{"讀取：本機限定優先", map[string]string{"preferences/x.md": current}, "private/preferences/old.md", fixed(same), args("memory-read"), exitOK},
		{"讀取：查找時本機限定優先", map[string]string{"preferences/x.md": current}, "private/preferences/old.md", fixed(same), args("memory-search", "登入"), exitOK},
		{"讀取：狀態與種類", nil, "lessons/red/old.md", fixed(lesson(0x41, "yellow", "登入", `"global"`, "新值")), args("memory-read"), exitOK},
		{"讀取：操作前檢查", nil, "lessons/yellow/old.md", fixed(lesson(0x41, "red", "登入", `"global"`, "新值")), args("memory-check", "登入"), exitOK},
		{"讀取：查找關鍵詞", nil, "preferences/old.md", fixed(same), args("memory-search", "新值"), exitOK},
		{"讀取：追溯封存內容", nil, "archive/old.md", fixed(same), args("memory-search", "--deep", "新值"), exitOK},
		{"讀取：未追溯封存內容", nil, "archive/old.md", fixed(same), args("memory-search", "新值"), exitOK},
		{"讀取：續讀", nil, "preferences/old.md", fixed(same), args("memory-search", "--continue", sameVersion[:8]+":0"), exitOK},
		{"讀取：已知版本", nil, "preferences/old.md", fixed(same), args("memory-search", "--known", sameVersion, "新值"), exitOK},
	} {
		t.Run(p.name, func(t *testing.T) {
			var results []string
			for _, matching := range []bool{true, false} {
				onDay(t, "2026-01-05")
				t.Setenv("MUNIN_EPHEMERAL", "0")
				f := newReadFixture(t)
				text := other
				if matching {
					text = p.match(f)
				} else if strings.Contains(p.match(f), `"project:`) { // 範圍用於核對授權，兩次須相同
					text = strings.Replace(other, `"domain:x"`, `"`+regexp.MustCompile(`project:p-[0-9a-f]{16}`).FindString(p.match(f))+`"`, 1)
				} else {
					text = strings.Replace(other, `"domain:x"`, `"global"`, 1)
				}
				for file, content := range p.visible {
					f.add(t, file, content)
				}
				f.add(t, p.file, "## 金鑰\n"+begin+"\n"+text)
				list := p.args(f)
				results = append(results, outcome(t, f.home, text, p.code, list))
			}
			if results[0] != results[1] {
				t.Errorf("標記之後的內容影響結果：\n%s\n----\n%s", results[0], results[1])
			}
		})
	}

	// 標記在正文中間時，同一段後面的內容同樣不參與判斷。
	for name, p := range map[string]struct {
		file string
		args func(readFixture) []string
		code int
	}{
		"當日摘要的進度重複": {"daily/2026-01-05.md", update("--progress", "合成進度"), exitFailed},
		"查找關鍵詞":     {"PREFERENCES.md", args("memory-search", "合成進度"), exitOK},
		"查找手寫內容":    {"notes.md", args("memory-search", "合成進度"), exitOK},
	} {
		t.Run("正文/"+name, func(t *testing.T) {
			var results []string
			for _, text := range []string{"- 合成進度", "- 無關內容"} {
				onDay(t, "2026-01-05")
				t.Setenv("MUNIN_EPHEMERAL", "0")
				f := newReadFixture(t)
				path := filepath.Join(f.library, filepath.FromSlash(p.file))
				data, _ := os.ReadFile(path)
				before, after, _ := strings.Cut(string(data), "- 甲進度") // 摘要中甲的那一筆
				if after != "" {
					before += "- 甲進度"
				}
				write(t, path, strings.TrimRight(before, "\n")+"\n"+begin+text+"\n")
				results = append(results, outcome(t, f.home, text, p.code, p.args(f)))
			}
			if results[0] != results[1] {
				t.Errorf("標記之後的內容影響結果：\n%s\n----\n%s", results[0], results[1])
			}
		})
	}
}

// outcome 執行命令，回傳輸出與執行後的所有檔案。每次執行都不同的識別、版本與家目錄，以及 masked 都換成固定文字。
func outcome(t *testing.T, home, masked string, code int, args []string) string {
	t.Helper()
	out := munin(t, code, args...)
	files := snapshot(t, home)
	// 摘要與鑑別碼只在各自的檔案與欄位中換掉，一般文字中相同的寫法仍須比較。
	sums := map[string]*regexp.Regexp{
		".md":             regexp.MustCompile(`(?m)^(<!-- munin \{.*"progress_sum":")[0-9a-f]+"`),
		"/forgotten.json": regexp.MustCompile(`([,{]"(?:rest|mac)":")[0-9a-f]+"`), // 條目的文字在這裡是跳脫過的字串，不會符合
	}
	var lines []string
	for _, name := range names(files) {
		text := files[name]
		for suffix, sum := range sums {
			if strings.HasSuffix(name, suffix) {
				text = sum.ReplaceAllString(text, `$1*"`)
			}
		}
		lines = append(lines, name+"\n"+strings.TrimSpace(strings.ReplaceAll(text, strings.TrimSpace(masked), "<遮蔽>")))
	}
	normalize := regexp.MustCompile(`\b([mp]-)[0-9a-f]{16}\b|\b[0-9a-f]{64}\b|版本 [0-9a-f]{8}`)
	codes := regexp.MustCompile(`(範圍代碼：|--confirm )[0-9a-f]{16}`) // 只出現在命令的輸出
	for i := range lines {
		lines[i] = normalize.ReplaceAllString(strings.ReplaceAll(slashed(lines[i]), slashed(home), "<家目錄>"), "$1*")
	}
	slices.Sort(lines)
	return normalize.ReplaceAllString(codes.ReplaceAllString(strings.ReplaceAll(out, home, "<家目錄>"), "$1*"), "$1*") + "\n" + strings.Join(lines, "\n")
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
				chdir(t, f.home) // 使用中的目錄在 Windows 不能搬移
				if err := os.Rename(f.a, f.a+"-moved"); err != nil {
					t.Fatal(err)
				}
				question := munin(t, exitNeedsConfirm, "project-show", "--dir", copyOf)
				if err := os.Rename(f.a+"-moved", f.a); err != nil {
					t.Fatal(err)
				}
				chdir(t, f.a)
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
	chdir(t, f.home)
	if err := os.Rename(f.a, other); err != nil {
		t.Fatal(err)
	}
	chdir(t, other)
	version := versionID.FindString(munin(t, exitOK, "project-show", "--project", f.idA))
	before := snapshot(t, f.home)
	wantLacks(t, munin(t, exitUsage, "project-update", "--dir", other, "--project", f.idA, "--seen", version, "--progress", "新進度"), "hunter")
	wantSame(t, before, snapshot(t, f.home)) // 位置對照也沒有變更
}
