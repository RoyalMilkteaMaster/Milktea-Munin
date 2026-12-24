package memory

import (
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// 遺忘以前確認紀錄能重建出原本的檔案。命令正常執行時一定相符，因此直接檢查移出後的檔案不符時會拒絕。
func TestForgetRefusesWhatItCannotRebuild(t *testing.T) {
	const text = "手寫\n\n## 甲\n<!-- munin {\"id\":\"m-1\",\"kind\":\"preference\",\"scope\":[\"global\"],\"sources\":[],\"status\":\"active\"} -->\n正文\n\n## 乙\n後面的內容\n"
	for name, c := range map[string]struct {
		change func(f *forgotten, docs map[string]*Document)
		ok     bool
	}{
		"相符":         {func(*forgotten, map[string]*Document) {}, true},
		"移出後的檔案不同":   {func(_ *forgotten, docs map[string]*Document) { docs["a.md"] = ParseDocument([]byte("手寫\n")) }, false},
		"位置不同":       {func(f *forgotten, _ map[string]*Document) { f.Items[0].At-- }, false},
		"內容少一個換行":    {func(f *forgotten, _ map[string]*Document) { f.Items[0].Text = f.Items[0].Text[:len(f.Items[0].Text)-1] }, false},
		"紀錄讀取時會視為損壞": {func(f *forgotten, _ map[string]*Document) { f.ID = "m-2" }, false},
	} {
		doc := ParseDocument([]byte(text))
		item, err := takeOut(StoredEntry{doc.Entries()[0], "a.md"}, doc)
		if err != nil {
			t.Fatal(err)
		}
		f, docs := forgotten{ID: "m-1", At: time.Unix(0, 0).UTC(), Items: []setAside{item}}, map[string]*Document{"a.md": doc}
		c.change(&f, docs)
		if err := f.check(docs, map[string]string{"a.md": text}); (err == nil) != c.ok {
			t.Errorf("%s：應通過 %v，實際 %v", name, c.ok, err)
		}
	}
}

// 手寫的空白、欄位順序、跳脫、換行與標題寫法都不影響：能移出的一筆，保存的紀錄讀取時都不會視為損壞，也放得回原處。
func TestEveryRemovedEntryIsReadable(t *testing.T) {
	munins, users := 0, 0
	for seed := range 2000 {
		r := rand.New(rand.NewPCG(uint64(seed), 9))
		pick := func(options ...string) string { return options[r.IntN(len(options))] }
		changed := func(options ...string) string { // 一半的種子不含使用者的改動
			if seed%2 == 0 {
				return options[0]
			}
			return pick(options...)
		}
		space := func() string { return pick("", "", "", " ", "\t", "\r", "  \t ") }
		newline := pick("\n", "\n", "\r\n")
		e := Entry{ID: pick("m-0123456789abcdef", "手寫的識別"), Kind: "daily", Status: "active", Title: "甲 <b>", Body: "- 已完成 <A&B>", Scope: []string{"project:<&>"}}
		e.Sources = e.Scope
		text := func(v any) string { data, _ := json.Marshal(v); return string(data) }
		fields := []string{`"id":` + text(e.ID), pick(`"kind":"daily"`, `"KIND":"Daily"`), pick(`"status":"active"`, `"status":"\u0061ctive"`), pick(`"scope":["project:<&>"]`, `"scope":["project:\u003c&>"]`), `"sources":["project:<&>"]`, `"progress_sum":"` + changed(e.sum(), "0123456789abcdef") + `"`}
		for _, more := range []string{`"replaces":"m-1"`, `"":0`, `"note":{"a":["} -"]}`, `"level":"red"`, `"ID":"m-0123456789abcdef"`} {
			if seed%2 > 0 && r.IntN(8) == 0 {
				fields = append(fields, more)
			}
		}
		r.Shuffle(len(fields), func(i, j int) { fields[i], fields[j] = fields[j], fields[i] })
		for i, field := range fields {
			fields[i] = space() + field + space()
		}
		before, after := pick("", "手寫"+newline, "手寫"+newline+newline), pick("", "## 後面"+newline+"內容")
		raw := changed("## ", "##\t", "##  ") + e.Title + changed("", " ", "　") + newline + pick("", newline) + "<!-- munin {" + strings.Join(fields, ",") + "} -->" + newline + e.Body + changed("", "  ", newline+"- 其他") + newline + pick("", newline)

		doc := ParseDocument([]byte(before + raw + after))
		name := pick("daily/2026-01-05.md", "private/daily/2026-01-05.md", "archive/daily/2026-01-05.md")
		x := StoredEntry{judge(markdown{name, name}, doc.Entries()[0]), name}
		if _, err := x.markdown(); err != nil { // 遺忘以前就拒絕
			continue
		}
		item, err := takeOut(x, doc)
		if err != nil {
			t.Fatalf("種子 %d：%v", seed, err)
		}
		f := forgotten{ID: x.ID, At: time.Unix(0, 0).UTC(), Items: []setAside{item}}
		if err := f.check(map[string]*Document{name: doc}, map[string]string{name: before + raw + after}); err != nil {
			t.Fatalf("種子 %d 不應拒絕：%v\n%q", seed, err, before+raw+after)
		}
		if x.automatic() {
			munins++
		} else {
			users++
		}
	}
	if munins < 500 || users < 500 {
		t.Errorf("樣本不足：屬於 Munin %d 筆，屬於使用者 %d 筆", munins, users)
	}
}
