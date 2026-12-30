package memory

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// 歷史對話的主題只留在這台電腦。同步的索引使用固定的標題，不含取自對話的文字，深入搜尋時才由增量紀錄加上主題。
// 是否同步主題由使用者決定，目前依「不同步」實作，與這個決定有關的程式都在這個檔案：
// 建立索引時的標題由 genericTitle 產生，搜尋時的主題由 indexTopics 加上。

// indexMark 是條目註解中的欄位，值為 currentIndex 時表示標題不是程式由對話取得的。其他值與沒有這個欄位的匯入索引
// 都是舊版，標題可能取自對話。
const indexMark = "index"

var currentIndex = json.RawMessage("2")

func isCurrentIndex(e Entry) bool { return bytes.Equal(e.extra[indexMark], currentIndex) }

// topicBasis 是保存主題時，其中一份副本的情境。平台與帳號取自目前授權的來源，不另外保存。
type topicBasis struct {
	Auth        string `json:"auth"` // 來源與授權範圍的摘要，改變後須重新匯入才能提供主題
	Project     string `json:"project,omitempty"`
	Environment string `json:"environment,omitempty"`
	Dir         string `json:"dir,omitempty"`
	Ephemeral   string `json:"ephemeral,omitempty"`
}

func authOf(src ImportSource) string {
	return shortHash(src.Format, src.Path, src.Account, src.ImportRange.String())
}

func chatHash(conversation string) string {
	sum := sha256.Sum256([]byte(conversation))
	return hex.EncodeToString(sum[:])
}

// topicOf 只取去敏後的內容：沒有任何遮蔽時的平台標題，或第一處遮蔽之前的使用者訊息開頭。含本機路徑或疑似憑證時為空字串。
func (s *importScan) topicOf(item sourceItem) string {
	text := safeTitle(item.title)
	for _, m := range item.messages {
		if text == "" && m.user && !m.own && !m.after && visible(m.text) {
			text = m.text
		}
	}
	text, _, _ = strings.Cut(strings.Trim(text, blank), "\n")
	home, _ := os.UserHomeDir()
	if strings.Contains(text, Hidden) || // 截短可能只留下路徑的前半段，因此先核對
		slices.ContainsFunc(append([]string{home, s.dataRoot}, item.dirs...), func(dir string) bool { return dir != "" && strings.Contains(text, dir) }) {
		return ""
	}
	if runes := []rune(text); len(runes) > maxTitle {
		text = string(runes[:maxTitle]) + "…"
	}
	return strings.TrimSpace(text)
}

// chatsOf 是索引描述的對話。使用者合併過的索引可能有多個。
func chatsOf(e Entry) (chats []string) {
	for _, source := range e.Sources {
		if isChat(source) && !slices.Contains(chats, source) {
			chats = append(chats, source)
		}
	}
	return chats
}

// isImportedIndex 表示條目是匯入建立的歷史索引，讀取時套用這台電腦的範圍與主題。
func isImportedIndex(e Entry) bool { return e.Kind == "history" && len(chatsOf(e)) > 0 }

var titleDay = regexp.MustCompile(`^(?: \d{4}-\d{2}-\d{2})?$`)

// isGenericTitle 認出只有來源名稱與日期的標題。它不含對話的內容，但使用者也可能寫成相同的格式。
func isGenericTitle(title string) bool {
	for _, f := range importFormats {
		if rest, ok := strings.CutPrefix(title, f.name); ok && f.chats && titleDay.MatchString(rest) {
			return true
		}
	}
	return false
}

// genericTitle 由索引的來源與期間欄位組成，欄位被改寫時使用平台的預設名稱。
func genericTitle(e Entry) string {
	field := func(label string) string {
		_, rest, _ := strings.Cut("\n"+e.Body, "\n- "+label+"：")
		value, _, _ := strings.Cut(rest, "\n")
		return value
	}
	name := field("來源")
	if name == "" || !isGenericTitle(name) {
		tag, _, _ := strings.Cut(append(chatsOf(e), "")[0], chatTag+":")
		name = map[string]string{"claude": "Claude Code 對話", "codex": "Codex 對話", "chatgpt": "ChatGPT 匯出檔"}[tag]
	}
	first, _, _ := strings.Cut(field("期間"), " 至 ")
	return strings.TrimSpace(name + " " + datePattern.FindString(first))
}

// indexTopics 在讀取歷史索引時套用只留在這台電腦的範圍與主題，結果只供顯示，不寫回檔案。
type indexTopics struct {
	runtimeRoot string
	loaded      bool
	strict      bool // 封存與遺忘使用：紀錄中的限制不受來源設定影響。紀錄讀不到時命令已由 checkLocalLimits 停止
	damaged     bool // 紀錄無法讀取，只提供固定的標題
	record      importRecord
	sources     map[string]ImportSource // 依 authOf
	accounts    map[string]string
	marks       exclusions       // 有標記的對話不加上主題
	projects    map[string]place // 工作目錄現在的狀態
}

func (t *indexTopics) load() {
	if t.loaded {
		return
	}
	t.loaded, t.sources, t.accounts, t.projects = true, map[string]ImportSource{}, map[string]string{}, map[string]place{}
	record, err := loadImportRecord(t.runtimeRoot)
	if t.strict && err == nil {
		t.record = record
	}
	config, configErr := readConfig(t.runtimeRoot)
	sources, sourcesErr := importSources(config)
	if err != nil || configErr != nil || sourcesErr != nil {
		t.damaged = true
		return
	}
	t.record = record
	for _, src := range sources {
		t.sources[authOf(src)] = src
	}
}

// scope 加上這台電腦已知的限制。由同步取得較寬的舊索引時，不必等到下一次匯入就能生效。
func (t *indexTopics) scope(e Entry) []string {
	if !isImportedIndex(e) {
		return e.Scope
	}
	t.load()
	var tags []string
	for _, id := range chatsOf(e) {
		tags = append(tags, t.record[id].Scope...)
	}
	return withTags(e.Scope, tags)
}

// named 是 texts 提到的對話在這台電腦已知的限制，供讀不懂的復原紀錄使用，寧可多不可少。texts 是 textsIn 的結果。
func (t *indexTopics) named(texts []string) (tags []string) {
	t.load()
	for _, text := range texts {
		for id, item := range t.record {
			if strings.Contains(text, id) {
				tags = append(tags, item.Scope...)
			}
		}
	}
	return tags
}

// title 是匯入的索引可以顯示與比對的標題，只由 serve 呼叫。使用者的標題可能引用對話，因此對話有未提供的內容時不顯示。
// 主題須由目前的授權與限制重新核對，與讀取原文使用同一個檢查。
func (t *indexTopics) title(e Entry, a *Access) string {
	chats := chatsOf(e)
	t.load()
	if generic := isGenericTitle(e.Title); !generic {
		hidden := !isCurrentIndex(e) || t.damaged || slices.ContainsFunc(chats, func(id string) bool {
			item, recorded := t.record[id]
			return recorded && !item.Open
		})
		if !hidden && e.Title != "" {
			return e.Title
		}
		e.Title = genericTitle(e)
	}
	title, mark := e.Title, "："
	for _, id := range chats {
		item := t.record[id]
		if item.Topic == "" || t.marks.has(id) || !t.allowed(id, item, a) {
			continue
		}
		// 加上主題的標題沒有經過 ParseDocument，因此以相同的規則判斷。須連同先前的主題與正文一起看，各自正常的文字接起來可能是另一個專案的識別。
		// 隔離專案的識別已知，因此另以 names 核對：拆開或截短後少了 project: 或橫線時，misread 認不出來。
		// 正文原本就可能提到某個隔離專案，因此逐一比較接上前後，多出任何一個就略過。
		next := title + mark + item.Topic
		whole, before := next+"\n"+e.Body, a.settings.named(title+"\n"+e.Body)
		formed := slices.ContainsFunc(a.settings.named(whole), func(id string) bool { return !slices.Contains(before, id) })
		if !misread(whole, e.Scope) && !a.settings.names(next) && !formed {
			title, mark = next, "、"
		}
	}
	return title
}

func (t *indexTopics) allowed(id string, item importedItem, a *Access) bool {
	var o itemOrigin
	for _, b := range item.Basis {
		if _, ok := t.sources[b.Auth]; !ok {
			return false
		}
		o.add(t.contexts(b, itemAI(id), a))
	}
	return a.chatLevel(item.Chat) >= ReadOnly && len(o.contexts) > 0 && o.allowed(a, Read) == nil
}

// contexts 是 b 的情境。來源已撤回時不知道帳號。
func (t *indexTopics) contexts(b topicBasis, ai string, a *Access) []Context {
	if src, ok := t.sources[b.Auth]; ok {
		if _, ok := t.accounts[b.Auth]; !ok {
			t.accounts[b.Auth] = sourceAccount(t.runtimeRoot, src)
		}
	}
	var at func(dir string) place
	if a.limitsProjects() {
		at = func(dir string) place {
			if _, ok := t.projects[dir]; !ok {
				t.projects[dir] = a.placeOf(dir)
			}
			return t.projects[dir]
		}
	}
	return b.contexts(ai, t.accounts[b.Auth], at)
}

// itemAI 是來源項目的平台。
func itemAI(id string) string {
	tag, _, _ := strings.Cut(id, ":")
	if ai, chat := strings.CutSuffix(tag, chatTag); chat {
		return ai
	}
	return importFormats[tag].ai
}

// owners 是匯入紀錄記下的一個來源項目的歸屬，寫成範圍標籤，引用它的內容都受它們的限制。只看紀錄與工作目錄現在屬於哪個專案，不開啟來源。
// 帳號不明時見 Context.tags。使用者確認移除的限制不再採用。沒有這個項目的紀錄，或排除之後只剩一部分時，另採用同步先前記下的，見 brought。
func (t *indexTopics) owners(id string, a *Access) (tags []string) {
	item, recorded := t.record[id]
	tags = append(slices.Clone(item.Scope), a.chatTags(id, item.Chat)...)
	partial := item.Chat != "" && len(item.Basis) == 0
	if partial { // 讀過這個對話，排除之後沒有留下它屬於哪個帳號
		tags = append(tags, "account:")
	}
	if !recorded || partial {
		for _, tag := range a.brought(id) {
			if !slices.Contains(tags, tag) && !slices.Contains(item.Lifted, canonicalTag(tag)) {
				tags = append(tags, tag)
			}
		}
	}
	for _, b := range item.Basis {
		tags = append(tags, a.ephemeralTags(b.context("", ""))...)
		for i, c := range t.contexts(b, itemAI(id), a) {
			for _, tag := range c.tags() {
				if i > 0 || !slices.Contains(item.Lifted, canonicalTag(tag)) {
					tags = append(tags, tag)
				}
			}
		}
	}
	return tags
}

// tags 是情境中已知的對象，寫成範圍標籤。帳號不明（來源已撤回，或授權時沒有指明）不等於沒有限制，寫成沒有識別的 account:，
// limitOf 會取所有帳號中最嚴的，與讀取對話時相同。帳號的識別不含平台，因此不能只看同一個平台的。
func (c Context) tags() (tags []string) {
	owners := slices.Clone(c.owners)
	for _, d := range c.dimensions() {
		if d.kind == "account" && d.id == "" {
			tags = append(tags, "account:")
		}
		owners = append(owners, []string{d.kind + ":" + d.id})
	}
	for _, owner := range owners {
		for _, tag := range owner {
			if _, id := splitTag(tag); id != "" && id != None {
				tags = append(tags, tag)
			}
		}
	}
	return tags
}

// ephemeral 是一個對話因隨拋紀錄，或工作目錄現在是隨拋工作目錄而允許的等級。
func (t *indexTopics) ephemeral(id string, a *Access) Level {
	level, item := ReadWrite, t.record[id]
	_, hash, _ := strings.Cut(id, ":")
	chats := a.ephemeralChats()
	if _, unreadable := chats[""]; unreadable {
		return Isolated
	}
	for chat := range chats { // 項目識別是紀錄檔名的開頭，見 chatHash
		if strings.HasPrefix(chat, hash) || chat == item.Chat {
			level = min(level, a.chatLevel(chat))
		}
	}
	if slices.ContainsFunc(item.Basis, func(b topicBasis) bool { return a.isEphemeral(b.context("", "")) }) {
		level = min(level, ReadOnly, a.settings.Ephemeral)
	}
	return level
}

// limitsProjects 表示有任何專案受限。沒有時歸屬不影響結果，不必逐一辨識工作目錄。
func (a *Access) limitsProjects() bool {
	for target := range a.settings.Limits {
		if strings.HasPrefix(target, scopeProject) {
			return true
		}
	}
	return false
}

// contexts 是這份副本的情境：紀錄中的專案，以及工作目錄現在的狀態，兩者的限制都要符合。
// 目錄已不存在就無法重新辨識，只採用紀錄。at 為 nil 表示專案都沒有限制，不必辨識。
func (b topicBasis) contexts(ai, account string, at func(dir string) place) []Context {
	c := b.context(ai, account)
	if at == nil || !filepath.IsAbs(b.Dir) {
		return []Context{c}
	}
	if now := at(b.Dir); !now.missing && now != (place{project: b.Project}) {
		return []Context{c, now.in(c)}
	}
	return []Context{c}
}

// add 加上情境與其中已登記的專案。
func (o *itemOrigin) add(contexts []Context) {
	for _, c := range contexts {
		if o.contexts = append(o.contexts, c); c.Project != "" && c.Project != None {
			o.projects = append(o.projects, c.Project)
		}
	}
}

func (b topicBasis) context(ai, account string) Context {
	return Context{AI: ai, Account: account, Project: b.Project, Environment: b.Environment, Dir: b.Dir, Ephemeral: b.Ephemeral}
}
