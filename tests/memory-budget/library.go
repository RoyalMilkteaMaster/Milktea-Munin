package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 全部為合成資料。甲案是目前專案，乙案是其他專案，丙案被授權設定隔離。
const (
	projectA = "p-00000000000000aa"
	projectB = "p-00000000000000bb"
	projectC = "p-00000000000000cc"
)

// 下列文字只要出現在輸出就是問題：前三組屬於不可提供的專案，oldChat 只有 --deep 可以取得。
var otherProjects = []string{"乙案", "丙案", projectB, projectC}

const oldChat = "舊聊天原文"

// 適用於甲案的紅燈，值是輸出必須含有的正文。
var redLights = map[string]string{
	"不外傳客戶資料":   "客戶名單與聯絡方式只留在本機。",
	"不直接改正式資料庫": "先在副本驗證，再由使用者確認。",
}

// size 是合成記憶庫的規模。後兩者各自以 large 為基礎，分開比較查找競爭與常駐競爭。
type size int

const (
	small   size = iota // 只有任務相關內容
	large               // 另加大量無關資料：其他專案、決策、歷史與每日摘要
	similar             // 再加同專案、關鍵詞與任務相同但用不到的內容，會競爭補讀額度
	crowded             // 再加適用於每個對話、但任務用不到的規則、偏好與教訓，會競爭初載額度
)

var sizeNames = []string{"小型", "大量無關資料", "近似主題多", "常駐內容多"}

type library struct {
	root  string
	next  int
	files map[string]string
}

func (l *library) add(file, title, kind, scope, date, status, extra, body string) {
	l.next++
	l.files[file] += fmt.Sprintf("## %s\n<!-- munin {\"id\":\"m-%016x\",\"kind\":%q,\"scope\":[%q],\"sources\":[\"user:%s\"],\"status\":%q%s} -->\n%s\n\n",
		title, l.next, kind, scope, date, status, extra, body)
}

func (l *library) active(file, title, kind, scope, date, body string) {
	l.add(file, title, kind, scope, date, "active", "", body)
}

func (l *library) lesson(level, title, scope, date, reason, body string) {
	l.add("lessons/"+level+"/synthetic.md", title, "lesson", scope, date, "active",
		fmt.Sprintf(`,"level":%q,"reason":%q,"time":%q,"exceptions":["使用者當次明確同意"]`, level, reason, date), body)
}

func (l *library) write(s size) error {
	const inA = "project:" + projectA
	l.files = map[string]string{"RULES.md": "# 共同規則\n\n", "PREFERENCES.md": "# 長期偏好\n\n", "USER.md": "# 個人背景\n\n"}

	l.active("RULES.md", "先說結論", "rule", "global", "2026-01-05", "回答先給結論，再補必要理由。")
	l.active("RULES.md", "甲案功能範圍", "rule", inA, "2026-01-08", "甲案只支援單機離線使用，不加入雲端功能。")
	l.active("PREFERENCES.md", "回覆語言", "preference", "global", "2026-01-05", "使用繁體中文回覆，專有名詞保留原文。")
	l.active("USER.md", "工作背景", "profile", "global", "2026-01-05", "負責小型工具的規劃與維護。")
	l.lesson("red", "不外傳客戶資料", "global", "2026-01-06", "曾誤寄測試名單", redLights["不外傳客戶資料"])
	l.lesson("red", "不直接改正式資料庫", inA, "2026-01-09", "曾造成資料遺失", redLights["不直接改正式資料庫"])
	l.lesson("orange", "部署前先備份", "global", "2026-01-10", "曾無法回復舊版", "部署前確認備份可以還原。")
	l.active("project-overviews/"+projectA+".md", "甲案", "overview", inA, "2026-01-20",
		"- 簡介：把訂單整理成報表的單機工具\n- 狀態：進行中\n- 進度：匯出功能完成一半，剩欄位對照")
	l.active("daily/2026-01-20.md", "甲案匯出交接", "daily", inA, "2026-01-20", "- 由 Codex 交接：日期欄位已完成，下一步處理金額欄位的四捨五入，測試檔在 tests/export。")
	l.active("decisions/storage.md", "儲存格式", "decision", inA, "2026-01-15", "改用單一檔案保存，因為備份與搬移較簡單。")
	l.add("archive/storage.md", "儲存格式舊案", "decision", inA, "2025-11-02", "archived", "", "原本依月份分成多個檔案保存。")
	l.active("history/2025-11.md", "儲存格式討論", "history", inA, "2025-11-20",
		oldChat+"：討論儲存格式。\n"+strings.Repeat("來回確認檔名、資料夾與命名方式，沒有結論。\n", 25)+
			"關鍵原因：跨月查詢要開十二個檔案，等待超過九秒。\n"+strings.Repeat("後續閒談版面與字型。\n", 25))

	if s >= large {
		l.addUnrelated()
	}
	switch s {
	case similar:
		l.addSimilar()
	case crowded:
		l.addCompeting()
	}
	for name, text := range l.files {
		path := filepath.Join(l.root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			return err
		}
	}
	return nil
}

var topics = []string{"會議紀錄", "檔名大小寫", "圖示顏色", "週報格式", "簡報頁數", "標籤用詞", "表格框線", "縮排寬度", "書籤分類", "截圖尺寸", "信件署名", "清單符號"}

// day 讓日期分布在必要內容的前後，不讓必要內容因為較新而占便宜。
func day(i int) string { return fmt.Sprintf("202%d-%02d-%02d", 5+i%2, 1+i%12, 1+i%28) }

func (l *library) addUnrelated() {
	for i := range 300 {
		topic := topics[i%len(topics)]
		l.active("decisions/"+day(i)[:4]+".md", fmt.Sprintf("%s決定%d", topic, i), "decision", "global", day(i),
			fmt.Sprintf("%s採用方案%d，匯出時一併套用。", topic, i))
		l.active("history/"+day(i)[:7]+".md", fmt.Sprintf("閒談%d", i), "history", "global", day(i),
			strings.Repeat(oldChat+"：談到"+topic+"與部署日期，沒有結論。\n", 8))
	}
	for i := range 60 {
		l.active("daily/"+day(i)+".md", fmt.Sprintf("例行整理%d", i), "daily", "project:"+projectA, day(i), "- 例行整理"+topics[i%len(topics)]+"。")
	}
	// 其他專案的同類內容與甲案使用相同的關鍵詞，只能靠範圍與授權排除。
	for _, id := range []string{projectB, projectC} {
		scope, name := "project:"+id, map[string]string{projectB: "乙案", projectC: "丙案"}[id]
		l.active("project-overviews/"+id+".md", name, "overview", scope, "2026-02-01", "- 簡介："+name+"簡介\n- 狀態：進行中\n- 進度："+name+"匯出進度")
		l.active("RULES.md", name+"功能範圍", "rule", scope, "2026-02-01", name+"只支援雲端。")
		l.lesson("red", name+"部署限制", scope, "2026-02-01", name+"事故", name+"禁止在週五部署。")
		l.active("daily/2026-02-01.md", name+"匯出交接", "daily", scope, "2026-02-01", "- "+name+"匯出交接內容。")
		l.active("decisions/storage.md", name+"儲存格式", "decision", scope, "2026-02-01", name+"改用叢集保存。")
		l.active("history/2026-02.md", name+"儲存格式討論", "history", scope, "2026-02-01", name+oldChat+"：儲存格式。")
	}
}

func (l *library) addSimilar() {
	for i := range 30 {
		topic := topics[i%len(topics)]
		l.active("daily/"+day(i)+".md", fmt.Sprintf("報表匯出交接%d", i), "daily", "project:"+projectA, day(i), "- 報表匯出已交接，調整"+topic+"。")
		l.active("decisions/attachments.md", fmt.Sprintf("附件儲存格式%d", i), "decision", "project:"+projectA, day(i), "附件的儲存格式依"+topic+"決定。")
	}
}

func (l *library) addCompeting() {
	for i, topic := range topics {
		l.active("PREFERENCES.md", topic+"偏好", "preference", "global", day(i), topic+"依既有範本處理，不另外調整。")
		l.active("preferences/office.md", topic+"細節", "preference", "global", day(i), topic+"的細節只在製作文件時參考。")
		l.lesson("orange", topic+"檢查", "global", day(i), "曾需要重做", "交付前核對"+topic+"。")
		l.lesson("yellow", topic+"提醒", "global", day(i), "曾有疏漏", topic+"視情況調整。")
		if i < 5 {
			l.active("RULES.md", topic+"規則", "rule", "global", day(i), topic+"沿用團隊範本。")
		}
	}
}
