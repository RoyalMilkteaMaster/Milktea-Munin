package memory

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// 使用者可能手寫或格式化的各種摘要，以正式的切除程式移出一行後，紀錄都要能通過讀取時的驗證，不能誤拒。
// 位置、間距、片段換成原文切不出來的，則一律不通過。這裡的原文由測試產生，不使用驗證時造出的原文。
func TestEveryRecordTheCutterWritesIsSound(t *testing.T) {
	const line = "- 已完成 <A&B>"
	cutOut, stale, atEnd, tight := 0, 0, 0, 0
	for seed := range 5000 {
		r := rand.New(rand.NewPCG(uint64(seed), 9))
		pick := func(options ...string) string { return options[r.IntN(len(options))] }
		space := func() string { return pick("", "", "", "", " ", "\t", "\r", "  \t ") }
		if seed%2 == 0 { // 沒有任何空白的最短寫法
			space = func() string { return "" }
		}
		id := pick("m-0123456789abcdef", "手寫的識別", "x")
		mark := progressMark(id, line)
		marks := []string{`"` + mark + `"`}
		if r.IntN(4) == 0 {
			marks[0] = `"\u00` + fmt.Sprintf("%02x", mark[0]) + mark[1:] + `"`
		}
		for range r.IntN(3) {
			marks = slices.Insert(marks, r.IntN(len(marks)+1), pick(`"other"`, `""`, `"aaaaaaaaaaaaaaaa"`))
		}
		name := pick("daily/2026-01-05.md", "private/daily/2026-01-05.md", "archive/daily/2026-01-05.md", "PREFERENCES.md")
		fields := []string{`"id":"` + id + `"`, `"progress_marks":[` + space() + strings.Join(marks, space()+","+space()) + space() + "]"}
		if name == "PREFERENCES.md" || r.IntN(3) > 0 {
			fields = append(fields, `"kind":`+pick(`"daily"`, `"Daily"`))
		}
		if !strings.HasPrefix(name, "archive") || r.IntN(3) > 0 {
			fields = append(fields, `"status":`+pick(`"active"`, `"ACTIVE "`, `"pending"`, `"Ⱥ"`))
		}
		scope := r.IntN(3)
		if scope != 0 {
			fields = append(fields, `"scope":[`+pick(`"project:p"`, `"project:p","global"`, `"project:<&>"`)+"]")
		}
		if scope != 1 {
			fields = append(fields, `"sources":[`+pick(`"project:p"`, `"user:2026-01-01","project:p"`, `"project:p","project:p/文件&<x>.md"`, "\"project:p/\u2028\u2029\"", `"project:p/\\u2028"`)+"]")
		}
		for _, more := range []string{`"replaces":"m-1"`, `"":0`, `"note":{"a":["` + mark + `"]}`, `"level":"red"`, `"ID":"` + id + `"`} {
			if r.IntN(5) == 0 {
				fields = append(fields, more)
			}
		}
		r.Shuffle(len(fields), func(i, j int) { fields[i], fields[j] = fields[j], fields[i] })
		for i, field := range fields {
			fields[i] = space() + field + space()
		}
		newline := pick("\n", "\n", "\r\n")
		body := []string{line}
		for range r.IntN(3) {
			body = slices.Insert(body, r.IntN(len(body)+1), pick("- 其他", "", "x", "  "+line, "### 小標題"))
		}
		if r.IntN(6) == 0 { // 沒有或有兩行時，只移出標記
			body = append(body, line)
		} else if r.IntN(6) == 0 {
			body = slices.DeleteFunc(body, func(s string) bool { return s == line })
		}
		raw := pick("## ", "##\t", "##  ") + pick("甲", "", "很長的標題 <b>") + newline + pick("", "", newline) + "<!-- munin {" + strings.Join(fields, ",") + "} -->"
		for _, text := range body {
			raw += newline + text
		}
		raw += pick("", newline, newline+newline)

		doc := ParseDocument([]byte(raw))
		if len(doc.sections) != 1 || doc.sections[0].entry == nil {
			t.Fatalf("測試的摘要有誤：%q", raw)
		}
		read := name
		if r.IntN(6) == 0 { // 以連結的名稱讀到，紀錄仍是實際位置
			read, name = "daily/z.md", pick(name, "archive/daily/z.md", "project-overviews/p.md", "history/z.md", "notes/z.md")
			if r.IntN(3) == 0 {
				read, name = pick("archive/daily/z.md", "history/z.md"), "daily/z.md"
			}
		}
		e := StoredEntry{judge(markdown{read, name}, *doc.sections[0].entry), name}
		if e.past { // 與 loadEntries 相同
			e.Status = "archived"
		}
		p, ok := e.split(mark)
		if !ok || p.left == nil || e.Kind != "daily" { // 不是每日摘要的不會只移出一行
			continue
		}
		text, err := p.text()
		if err != nil {
			t.Fatal(err)
		}
		s, err := p.setAside(text, doc)
		if err != nil {
			t.Fatal(err)
		}
		if !s.sound() {
			t.Fatalf("種子 %d，合法的摘要被當成損壞：%q\n%+v", seed, raw, s)
		}
		field := s.Cuts[len(s.Cuts)-1]
		if len(s.Cuts) == 1 {
			stale++
		} else {
			cutOut++
			if strings.HasPrefix(s.Cuts[0].Text, newline) {
				atEnd++
			}
			if s.Cuts[0].At == field.At+len(field.Text)+len("} -->") {
				tight++
			}
		}

		if seed%50 > 1 {
			continue
		}
		// 改成切除程式寫不出來的紀錄。拒絕前會試過所有寫法，只抽一部分。
		for what, change := range map[string]func(x *setAside){
			"標記在註解以前":  func(x *setAside) { x.Cuts[len(x.Cuts)-1].At = len("##\n<!-- munin {") - 1 },
			"標記前加換頁字元": func(x *setAside) { x.Cuts[len(x.Cuts)-1].Text = "\f" + field.Text },
			"標記後加換行":   func(x *setAside) { x.Cuts[len(x.Cuts)-1].Text += "\n" },
			"標記少了逗號":   func(x *setAside) { x.Cuts[len(x.Cuts)-1].Text = strings.Trim(field.Text, ","+blank) },
			"標題放不下": func(x *setAside) {
				x.Text = strings.Replace(x.Text, "## ", "## "+strings.Repeat("長", field.At), 1)
			},
			"等級不同": func(x *setAside) { x.Text = strings.Replace(x.Text, `"status"`, `"level":"red","status"`, 1) },
			"沒有專案": func(x *setAside) { x.Text = strings.ReplaceAll(x.Text, `"project:`, `"user:`) },
			"正文緊接註解": func(x *setAside) {
				if len(x.Cuts) == 2 && !strings.HasPrefix(x.Cuts[0].Text, newline) {
					x.Cuts[0].At = field.At + len(field.Text) + len("} -->")
				} else {
					x.Rest = ""
				}
			},
		} {
			x := s
			x.Cuts = slices.Clone(s.Cuts)
			if change(&x); x.sound() {
				t.Fatalf("種子 %d，%s，應視為損壞：%q\n%+v", seed, what, raw, x)
			}
		}
	}
	if min(cutOut, stale, atEnd) < 300 || tight < 5 {
		t.Errorf("各種情況應都有足夠的數量：%d、%d、%d、%d", cutOut, stale, atEnd, tight)
	}
	t.Logf("移出一行 %d（檔案結尾 %d，間距為零 %d），只移出標記 %d", cutOut, atEnd, tight, stale)
}

// 沒有任何多餘空間的摘要，前面另有一行很短的文字，移出檔案結尾的一行。
func TestTheTightestRecordWithAnotherLineIsSound(t *testing.T) {
	const name, line = "daily/2026-01-05.md", "- 已完成"
	mark := progressMark("x", line)
	doc := ParseDocument([]byte(`##
<!-- munin {"id":"x","scope":["project:p"],"sources":["project:p"],"progress_marks":["` + mark + `"]} -->
x
` + line))
	p, ok := StoredEntry{judge(markdown{name, name}, *doc.sections[0].entry), name}.split(mark)
	if !ok || p.left == nil {
		t.Fatalf("應只移出一行：%+v", p)
	}
	text, err := p.text()
	if err != nil {
		t.Fatal(err)
	}
	if s, err := p.setAside(text, doc); err != nil || !s.sound() {
		t.Errorf("合法的摘要被當成損壞：%+v，%v", s, err)
	}
}

// 造出的原文若比使用者能寫的更長，就會誤拒合法的摘要。逐一檢查每個字元，跳脫與大小寫都不能變長。
func TestShortFieldIsTheShortestSpellingOfEveryCharacter(t *testing.T) {
	for c := range unicode.MaxRune + 1 {
		if !utf8.ValidRune(c) {
			continue
		}
		want := utf8.RuneLen(c)
		switch {
		case strings.ContainsRune("\"\\\b\f\n\r\t", c):
			want = 2
		case c < ' ':
			want = len(`\u0000`)
		}
		if got := len(shortField("", string(c))) - len(`"":""`); got != want {
			t.Errorf("%U 的寫法為 %d 個位元組，最短是 %d", c, got, want)
		}
		if folded := foldTag(string(c)); len(shorter.Replace(folded)) > len(string(c)) {
			t.Errorf("%U 轉成小寫後變長，沒有換回較短的寫法", c)
		}
	}
	const text = "\\u2028\u2028\\\u2029\\\\u2029"
	var back map[string]string
	if err := json.Unmarshal([]byte("{"+shortField("值", text)+"}"), &back); err != nil || back["值"] != text {
		t.Errorf("還原後內容不同：%q，%v", back, err)
	}
}
