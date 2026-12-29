package privacy

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 其他設備不知道專案在這台是本機限定，它送來的索引不會由匯入移走，那個月份檔停止同步。
// 使用者在這台把那一筆移到 private/history/ 後恢復，並在那台設備也放一份本機限定的概覽，之後才不會再送來。
func TestIndexFromAnotherDeviceHoldsTheMonth(t *testing.T) {
	c, second, private := newComputer(t), newComputer(t), newRemote(t)
	a := c.room(chatID(1), filepath.Join(c.home, "projects", "alpha"))
	shared, hidden := a.project("一般專案"), c.room(chatID(2), filepath.Join(c.home, "projects", "beta")).project("合成專案")
	importer := c.room(chatID(3), a.dir)
	c.connect(private)
	second.connect(private)

	b := second.room(chatID(4), filepath.Join(second.home, "projects", "beta"))
	second.write(filepath.Join(b.dir, "README.md"), "# 合成專案\n") // 以同一個專案登記
	b.munin(0, "project-update", "--project", hidden, "--progress", "另一台的進度", "--seen", field(t, b.munin(0, "project-show", "--project", hidden), "版本"))
	there := func() {
		t.Helper()
		second.room(chatID(5), second.home).munin(0, "memory-import", "--project", "none")
		second.sync()
	}
	b.talk("2026-02-10", "另一台的對話")
	b.allow(".claude")
	there()
	const month = "history/2026-02.md"
	here := filepath.Join(c.library(), month)
	c.sync()
	has(t, "另一台送來的索引", c.read(here), hidden)

	overview := c.localOnly(hidden)
	a.talk("2026-02-20", "其他專案的對話")
	importer.allow(".claude")
	importer.munin(0, "memory-import")
	const held = month + "，衍生自本機限定的專案概覽"
	for range 2 {
		has(t, "同步", c.sync(), "未納入同步："+held)
	}
	has(t, "這台的索引", c.read(here), hidden, shared)
	lacks(t, "遠端", objects(t, private), "2026-02-20")

	entries := strings.SplitAfter(c.read(here), "\n\n")
	from := slices.IndexFunc(entries, func(e string) bool { return strings.Contains(e, hidden) })
	c.add("private/"+month, entries[from])
	c.write(here, strings.Join(slices.Delete(entries, from, from+1), ""))
	lacks(t, "移走以後的同步", c.sync(), month)
	current := git(t, private, "show", "main:"+month)
	has(t, "遠端", current, shared, "2026-02-20")
	lacks(t, "遠端", current, hidden)

	second.sync()
	b.talk("2026-02-27", "另一台的新訊息")
	there()
	has(t, "另一台又送來", c.sync(), "未套用其他設備的變更："+held)
	second.write(filepath.Join(second.library(), "private", overview), c.read(filepath.Join(c.library(), "private", overview)))
	there()
	lacks(t, "另一台也改為本機限定", c.sync(), month)
	lacks(t, "遠端", git(t, private, "show", "main:"+month), hidden)
	has(t, "另一台的索引", second.read(filepath.Join(second.library(), "private", month)), hidden, "2 則訊息")
}
