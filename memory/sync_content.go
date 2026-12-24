package memory

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"milktea-munin/templates"
)

// 同步內容的選擇，設定鍵為 sync_content，見 docs/git-sync.md。
const (
	contentStandard    = "standard"
	contentMemoryOnly  = "memory-only"
	contentWithHistory = "with-history"
)

// syncClass 是檔案在同步時的分類，只由位置決定。
type syncClass int

const (
	classOther    syncClass = iota // 不認得的檔案，Munin 不提交也不推送，但保留使用者自己的追蹤
	classNever                     // 本機限定、執行狀態與憑證檔，一律不追蹤
	classFormal                    // 正式記憶
	classDaily                     // 工作摘要
	classHistory                   // 歷史索引與歷史內容，由內容區分
	classPortable                  // 可攜需求與核准設定
	classIgnore                    // .gitignore
)

var (
	neverFiles = regexp.MustCompile(`(?i)(^|/)(\.munin|\.git)(/|$)|\.(sqlite3?|db)(-[a-z]+)?$|\.(log|jsonl|key|pem|p12|pfx)$|(^|/)(\.env(\.[^/]*)?|\.?credentials(\.json|\.ya?ml)?|auth\.json|id_(rsa|dsa|ecdsa|ed25519)[^/]*|\.munin-write-check-[^/]*)$|^(config|device|notices|sync)\.json$`)
	// portableFiles 是 Requirement、Keeper 與一般偏好的固定位置。
	portableFiles = regexp.MustCompile(`^(settings\.json|keeper\.json|keeper-devices/d-[0-9a-f]{16}\.json|environment/common/requirements\.yaml|environment/profiles/[a-z0-9][a-z0-9_-]*\.yaml)$`)
)

// classify 的 name 相對於記憶庫，以 / 分隔。
func classify(name string) syncClass {
	switch top := strings.ToLower(topFolder(name)); {
	case !filepath.IsLocal(filepath.FromSlash(name)) || namedPrivate(name) || neverFiles.MatchString(name):
		return classNever
	case name == ".gitignore":
		return classIgnore
	case portableFiles.MatchString(name):
		return classPortable
	case top == "environment": // 其餘是這台電腦的盤點與快照
		return classNever
	case neverRead(name) || !strings.EqualFold(path.Ext(name), ".md"):
		return classOther
	case top == "daily":
		return classDaily
	case top == "history":
		return classHistory
	}
	return classFormal
}

func (c syncClass) syncable() bool { return c > classNever }

func (c syncClass) markdown() bool {
	return c == classFormal || c == classDaily || c == classHistory
}

// 歷史條目以這個註解欄位標明是經授權並篩選後的內容，沒有時視為索引。
const keyFiltered = "filtered"

// syncPolicy 是目前的設定與授權。提交、合併與推送前都以它的 verdict 決定什麼可以進 Git。
type syncPolicy struct {
	access          *Access
	storage, timing string
	content         string
	memoryEnabled   bool
	local           []string // 這台電腦的路徑

	// 本機限定的內容，供辨識衍生資料。
	private         []string        // 識別與路徑，已由 plainReference 整理
	privateIDs      map[string]bool // 條目識別
	privateFiles    map[string]bool // 相對於 private/ 的路徑
	privateText     map[string]bool // 各段正文與整個檔案的文字
	privateInfo     []fs.FileInfo   // 檔案本身，供辨識硬連結
	privateProjects map[string]bool // 概覽為本機限定的專案

	isolated map[string]*regexp.Regexp // 授權受限的條目識別與檔案，供辨識以它們為來源的條目
}

func newSyncPolicy(access *Access) *syncPolicy {
	return &syncPolicy{access: access, privateIDs: map[string]bool{}, privateFiles: map[string]bool{}, privateText: map[string]bool{}, privateProjects: map[string]bool{}, isolated: map[string]*regexp.Regexp{}}
}

// syncSettings 只取得設定，尚未讀取本機限定的內容。
func syncSettings(access *Access) (*syncPolicy, error) {
	p := newSyncPolicy(access)
	for _, setting := range []struct {
		key    string
		into   *string
		values []string // 第一個是產品預設
	}{
		{"sync_storage", &p.storage, []string{"git", "local"}},
		{"sync_timing", &p.timing, []string{"auto", "manual"}},
		{"sync_content", &p.content, []string{contentStandard, contentMemoryOnly, contentWithHistory}},
	} {
		value, err := access.LibraryPreference(setting.key, setting.values[0])
		if err != nil {
			return nil, err
		}
		if !slices.Contains(setting.values, value) {
			return nil, InvalidInput(fmt.Sprintf("%s 的設定值 %q 無效，請執行 munin settings 修正", setting.key, value)) // 不退回較寬的預設
		}
		*setting.into = value
	}
	return p, nil
}

func openSyncPolicy(runtimeRoot, dataRoot string, access *Access) (*syncPolicy, error) {
	p, err := syncSettings(access)
	if err != nil {
		return nil, err
	}
	config, err := readConfig(runtimeRoot)
	if err == nil {
		err = decodeKey(config, keyMemoryEnabled, &p.memoryEnabled)
	}
	if err != nil {
		return nil, err
	}
	locations, err := projectLocations(config)
	if err != nil {
		return nil, err
	}
	home, _ := os.UserHomeDir()
	p.local = []string{home, runtimeRoot, dataRoot, realPath(dataRoot), access.context.Dir}
	for _, l := range locations {
		p.local = append(p.local, l.Root, l.Git)
	}
	return p, p.readPrivate(dataRoot)
}

// readPrivate 蒐集本機限定的內容。任何一處讀不到，就無法判斷其他檔案是否衍生自它，因此整個同步停止。
func (p *syncPolicy) readPrivate(dataRoot string) error {
	fail := func(name string, err error) error {
		return errors.Join(fmt.Errorf("無法讀取本機限定的內容，不能確認其他檔案是否衍生自它，未提交也未推送。請使用者檢查 %s", name), err)
	}
	top, err := os.ReadDir(dataRoot)
	if err != nil {
		return err
	}
	for _, folder := range top {
		if !namedPrivate(folder.Name()) {
			continue
		}
		root := realPath(filepath.Join(dataRoot, folder.Name()))
		err := filepath.WalkDir(root, func(full string, d fs.DirEntry, err error) error {
			if err != nil {
				return fail(folder.Name()+"/", err)
			}
			rel, err := filepath.Rel(root, full)
			if err != nil || d.IsDir() {
				return err
			}
			rel = filepath.ToSlash(rel)
			p.privateFiles[rel] = true
			p.private = append(p.private, plainReference("private/"+rel))
			if !d.Type().IsRegular() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return fail(folder.Name()+"/"+rel, err)
			}
			p.privateInfo = append(p.privateInfo, info)
			// shortcut: 每次讀入 private/ 的全部檔案，放入大型檔案而變慢時改為先比對大小。
			data, err := os.ReadFile(full)
			if err != nil {
				return fail(folder.Name()+"/"+rel, err)
			}
			p.privateText[plainText(string(data))] = true
			return nil
		})
		if err != nil {
			return err
		}
	}

	files, unreadable, blocked := markdownFiles(dataRoot)
	for _, name := range append(unreadable, blocked...) {
		if namedPrivate(name) {
			return fail(name, nil)
		}
	}
	for _, f := range files {
		if !namedPrivate(f.name) && !namedPrivate(f.real) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dataRoot, filepath.FromSlash(f.name)))
		if err != nil {
			return fail(f.name, err)
		}
		if !utf8.Valid(data) {
			return fail(f.name, errors.New("不是 UTF-8 文字"))
		}
		doc := parseSections(string(data)) // 起始標記之後的內容也是本機限定，只用來擋下，不輸出
		if strayComments(doc, string(data)) != nil {
			return fail(f.name, errors.New("條目註解無法解析"))
		}
		for _, s := range doc.sections {
			p.privateText[sectionText(s)] = true
			e := placeOf(f)
			if s.entry != nil {
				e = judge(f, *s.entry)
				p.privateIDs[e.ID] = true
				p.private = append(p.private, plainReference(e.ID))
			}
			if id := projectOf(e); e.Kind == "overview" && id != "" {
				p.privateProjects[id] = true
			}
		}
	}
	p.private = slices.DeleteFunc(p.private, func(ref string) bool { return ref == "" })
	return p.forgetTemplates()
}

// forgetTemplates 排除新記憶庫原有的文字。private/ 以相同的標題開頭時，不代表共用檔案衍生自它。
func (p *syncPolicy) forgetTemplates() error {
	delete(p.privateText, "")
	return fs.WalkDir(templates.AgentsMemory, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(templates.AgentsMemory, name)
		delete(p.privateText, plainText(string(data)))
		for _, s := range ParseDocument(data).sections {
			delete(p.privateText, sectionText(s))
		}
		return err
	})
}

func plainText(text string) string {
	return strings.Trim(toLF(strings.TrimPrefix(text, "\ufeff")), blank)
}

// sectionText 是一段內容的正文，只有標題時為標題。
func sectionText(s section) string {
	if s.entry != nil {
		return cmp.Or(plainText(s.entry.Body), s.entry.Title)
	}
	_, title, body := handwritten(s.raw)
	return cmp.Or(body, title)
}

// fromPrivate 表示內容就是 private/ 的檔案，不論是硬連結或整份複製。
func (p *syncPolicy) fromPrivate(name string, data []byte) bool {
	if p.privateText[plainText(string(data))] {
		return true
	}
	info, err := os.Stat(filepath.Join(p.access.dataRoot, filepath.FromSlash(name)))
	return err == nil && slices.ContainsFunc(p.privateInfo, func(private fs.FileInfo) bool { return os.SameFile(info, private) })
}

var slashes = regexp.MustCompile(`[\\/]+`)

// plainReference 讓同一個位置的不同寫法相同：反斜線、重複的斜線與大小寫。
func plainReference(text string) string {
	return strings.ToLower(slashes.ReplaceAllString(text, "/"))
}

// heldReason 是一個檔案不進 Git 的原因。
type heldReason struct {
	text       string
	restricted bool // 授權限制，不列出檔名
	outside    bool // 使用者沒有選擇同步這類內容，不逐檔回報
}

func held(text string) *heldReason { return &heldReason{text: text} }

// verdict 是「能不能進 Git」唯一的判定，nil 才可以。預設拒絕：分類不明、無法解析或無法核對授權的都有原因。
// 目前的工作檔、既有提交、合併結果與其他設備送來的內容都經過這裡，呼叫端不另外放行。
func (p *syncPolicy) verdict(name string, data []byte) *heldReason {
	class, text := classify(name), string(data)
	switch class {
	case classNever:
		return held("屬於本機限定、執行狀態或憑證檔")
	case classOther:
		return held("不是可辨識的記憶或設定")
	}
	if !utf8.Valid(data) {
		return held("不是 UTF-8 文字，無法檢查")
	}
	if reason := p.restricted(name, data); reason != nil {
		return reason
	}
	if reason := p.unsafeText(name + "\n" + text); reason != nil {
		return reason
	}
	if p.fromPrivate(name, data) {
		return held("與本機限定的內容相同")
	}
	switch class {
	case classIgnore:
		return nil
	case classPortable:
		if reason := p.portable(name, data); reason != nil {
			return reason
		}
	default:
		if reason := p.document(name, text); reason != nil {
			return reason
		}
	}
	return p.outside(name, data)
}

// change 判定一項變更。取代或刪除受限的內容也是處理該範圍，因此原有的版本同樣核對授權。data 為 nil 表示刪除。
func (p *syncPolicy) change(name string, data []byte, before ...[]byte) *heldReason {
	for _, old := range before {
		if old != nil {
			if reason := p.restricted(name, old); reason != nil {
				return reason
			}
		}
	}
	if data != nil {
		return p.verdict(name, data)
	}
	for _, old := range before {
		if old != nil && classify(name).syncable() {
			if reason := p.outside(name, old); reason != nil {
				return reason
			}
		}
	}
	return nil
}

// restricted 逐筆核對授權，來源屬於某個對象時與範圍標有它相同。設定與需求檔以其中出現的專案識別核對。
func (p *syncPolicy) restricted(name string, data []byte) *heldReason {
	class := classify(name)
	if !class.syncable() {
		return nil
	}
	scopes := [][]string{nil}
	if !class.markdown() {
		text := string(data)
		if file, err := decodePortable(data); err == nil { // 識別可能以跳脫字元寫成
			text += "\n" + strings.Join(valueLines("", file), "\n")
		}
		scopes = append(scopes, mentionedProjects(text))
	} else {
		doc := parseSections(string(data)) // 起始標記之後的範圍也決定能不能說出檔名
		for _, s := range doc.sections {
			if reason := p.restrictedEntry(name, sectionOf(name, s)); reason != nil {
				return reason
			}
		}
		scopes = append(scopes, mentionedProjects(strings.Join(strayComments(doc, string(data)), "\n")))
	}
	return p.restrictedScope(name, scopes...)
}

func (p *syncPolicy) restrictedEntry(name string, e Entry) *heldReason {
	scopes := [][]string{e.Scope}
	for _, source := range e.Sources {
		for _, ref := range p.isolated {
			if ref.MatchString(plainReference(source)) {
				return &heldReason{text: "來源是授權受限的內容", restricted: true}
			}
		}
		scopes = append(scopes, sourceOwners(source))
	}
	return p.restrictedScope(name, scopes...)
}

// learn 記下授權受限的條目與檔案，包含以它們為來源的條目。須在判定以前以看得到的全部版本呼叫，因為來源可能在另一個檔案。
func (p *syncPolicy) learn(versions ...map[string][]byte) {
	if len(p.access.settings.Limits) == 0 {
		return
	}
	add := func(ref string) {
		if ref = plainReference(strings.TrimSpace(ref)); ref != "" && p.isolated[ref] == nil {
			p.isolated[ref] = regexp.MustCompile(`(^|[^a-z0-9_-])` + regexp.QuoteMeta(ref) + `($|[^a-z0-9_-])`)
		}
	}
	type part struct {
		name string
		Entry
	}
	var rest []part
	for _, files := range versions {
		for name, data := range files {
			if p.restricted(name, data) != nil {
				add(name)
			}
			if classify(name).markdown() {
				for _, s := range parseSections(string(data)).sections {
					rest = append(rest, part{name, sectionOf(name, s)})
				}
			}
		}
	}
	for before := -1; before != len(rest); {
		before = len(rest)
		rest = slices.DeleteFunc(rest, func(e part) bool {
			found := p.restrictedEntry(e.name, e.Entry) != nil
			if found {
				add(e.name)
				add(e.ID)
			}
			return found
		})
	}
}

func (p *syncPolicy) restrictedScope(name string, scopes ...[]string) *heldReason {
	for _, scope := range scopes {
		if err := p.access.Check(Sync, Resource{Path: filepath.FromSlash(name), Scope: scope}); err != nil {
			return &heldReason{text: err.Error(), restricted: true}
		}
	}
	return nil
}

// mentionedProjects 是文字中出現的專案識別，寫成範圍標籤。
func mentionedProjects(text string) (tags []string) {
	for _, id := range projectMention.FindAllString(strings.ToLower(text), -1) {
		tags = append(tags, scopeProject+id)
	}
	return tags
}

// sourceOwners 列出一個來源可能屬於的對象，寫成範圍標籤，供 Access.Check 以相同的規則核對。
// 識別本身可以含 /，無法得知到哪裡為止，因此每個可能的結尾都列入，寧可多擋。
func sourceOwners(source string) (tags []string) {
	for _, text := range []string{foldTag(source), foldTag(normalizeWidth(source))} {
		tags = append(tags, mentionedProjects(text)...)
		if platform, _ := splitTag(text); platform != "" { // 對話的來源也會以平台為類型，例如 codex:<對話識別>
			tags = append(tags, "ai:"+platform)
		}
		for _, at := range ownerMention.FindAllStringSubmatchIndex(text, -1) {
			kind, id := text[at[2]:at[3]], text[at[1]:]
			tags = append(tags, kind+":"+id)
			for i, c := range id {
				if !unicode.IsLetter(c) && !unicode.IsDigit(c) && !strings.ContainsRune("-_.@", c) {
					tags = append(tags, kind+":"+id[:i])
				}
			}
		}
	}
	return tags
}

var (
	projectMention = regexp.MustCompile(`p-[0-9a-f]{16}`)
	ownerMention   = regexp.MustCompile(`\b(` + strings.Join(limitKinds, "|") + `)\s*:\s*`)
	muninComments  = regexp.MustCompile(`(?is)<!--\s*munin\s.*?(-->|$)`)
	conflictMarks  = regexp.MustCompile(`(?m)^(<<<<<<<|>>>>>>>)( |$)`)
)

// strayComments 在註解數與條目數不同時回傳全部 munin 註解。損壞或不在條目位置的註解會被當成手寫內容，看不出授權範圍。
func strayComments(doc *Document, text string) []string {
	if found := muninComments.FindAllString(text, -1); len(found) != len(doc.Entries()) {
		return found
	}
	return nil
}

// sectionOf 以讀取與寫入共用的判定，說明一段內容是什麼。
func sectionOf(name string, s section) Entry {
	if file := (markdown{name: name, real: name}); s.entry != nil {
		return judge(file, *s.entry)
	} else {
		return placeOf(file)
	}
}

// unsafeText 沿用記憶寫入的憑證與本機路徑規則，另辨識對本機限定內容的引用。
func (p *syncPolicy) unsafeText(text string) *heldReason {
	switch plain := plainReference(text); {
	case explicitSecret(text, "") != nil:
		return held("疑似含憑證")
	case HasMachinePath(text, p.local...):
		return held("含這台電腦或使用者目錄的路徑")
	case slices.ContainsFunc(p.private, func(ref string) bool { return strings.Contains(plain, ref) }):
		return held("引用本機限定的內容")
	}
	return nil
}

func (p *syncPolicy) document(name, text string) *heldReason {
	if conflictMarks.MatchString(text) {
		return held("含未處理的 Git 衝突標記")
	}
	doc := ParseDocument([]byte(text))
	if strayComments(doc, text) != nil {
		return held("條目註解無法解析，不能核對授權範圍")
	}
	for _, s := range doc.sections {
		e := sectionOf(name, s)
		past := e.past || e.Kind == "history"
		switch {
		case s.entry == nil && past && strings.Trim(s.raw, blank) != "", past && s.entry != nil && (e.Kind != "history" || !traceable(e.Sources)):
			return held("歷史內容沒有可核對的條目格式與來源")
		case p.privateText[sectionText(s)]:
			return held("與本機限定的內容相同")
		case s.entry == nil:
			continue
		case e.unresolved() != "":
			return held("條目的種類、等級或狀態無法辨識")
		case slices.ContainsFunc(e.Sources, func(source string) bool {
			id, ok := strings.CutPrefix(foldTag(source), scopeProject)
			return ok && p.privateProjects[id]
		}), e.Kind == "daily" && p.privateProjects[projectOf(e)]:
			return held("衍生自本機限定的專案概覽")
		}
		// 註解中的文字可能以跳脫字元寫成，解碼後再檢查一次。
		lines := []string{e.plain(), e.ID, e.Replaces, strings.Join(e.Sources, "\n"), strings.Join(e.Scope, "\n")}
		for key, raw := range e.extra {
			var value any
			if json.Unmarshal(raw, &value) != nil {
				return held("條目註解無法解析，不能核對授權範圍")
			}
			if marked, isBool := value.(bool); key == keyFiltered && !(isBool && marked) {
				return held("歷史內容的篩選標示無效")
			}
			lines = append(lines, valueLines(key, value)...)
		}
		if reason := p.unsafeText(strings.Join(lines, "\n")); reason != nil {
			return reason
		}
	}
	return nil
}

// traceable 表示每個來源都有效，且不只是同步合併時自己加上的標記。
func traceable(sources []string) bool {
	return !slices.ContainsFunc(sources, func(source string) bool { return !validSource(source) }) &&
		slices.ContainsFunc(sources, func(source string) bool { return source != syncConflictSource })
}

// fullHistory 表示這個範圍的每個專案都允許完整分析歷史，採用順序與讀取這項偏好的其他功能相同。
func (p *syncPolicy) fullHistory(scope []string) bool {
	projects := []string{None}
	for _, tag := range scope {
		if kind, id := splitTag(tag); kind+":" == scopeProject {
			projects = append(projects, id)
		}
	}
	if len(projects) > 1 {
		projects = projects[1:]
	}
	return !slices.ContainsFunc(projects, func(project string) bool {
		value, err := p.access.preferenceIn(project, "history_import", "index")
		return err != nil || value != "full"
	})
}

// outside 判斷內容是否在使用者選擇的同步範圍外。種類以條目為準，放在其他目錄的摘要與歷史也算。
func (p *syncPolicy) outside(name string, data []byte) *heldReason {
	chosen, more := true, p.content != contentMemoryOnly
	switch class := classify(name); {
	case class == classPortable:
		chosen = more
	case class.markdown():
		chosen = p.memoryEnabled && (more || class == classFormal)
		for _, s := range parseSections(string(data)).sections {
			if e := sectionOf(name, s); e.Kind == "daily" {
				chosen = chosen && more
			} else if e.Kind == "history" || e.past {
				chosen = chosen && more && (e.extra[keyFiltered] == nil || p.content == contentWithHistory && p.fullHistory(e.Scope))
			}
		}
	}
	if chosen {
		return nil
	}
	return &heldReason{text: "不在目前選擇的同步內容內", outside: true}
}

// portableChecks 由各格式的擁有者登記，以檔案的最上層名稱為鍵。檢查須拒絕不認得的欄位。
var portableChecks = map[string]func(data []byte) error{}

// RegisterPortable 登記一種可攜檔案的檢查。data 是解碼後重新編成的 JSON，欄位名稱只有小寫英數字、- 與 _。
// 最上層的 sync_conflicts 由同步取出，每一項放回原欄位後另行檢查。沒有登記的格式不同步。
func RegisterPortable(top string, check func(data []byte) error) { portableChecks[top] = check }

// decodePortable 解碼 JSON 或 YAML。JSON 也以 YAML 解碼，因為它會拒絕重複的鍵。
func decodePortable(data []byte) (file map[string]any, err error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&file); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("含多份文件")
	}
	return file, nil
}

// portable 解碼後逐欄檢查，跳脫字元、重複的鍵與第二份文件都不能藏住內容。
func (p *syncPolicy) portable(name string, data []byte) *heldReason {
	broken := held("格式無法解析")
	if path.Ext(name) == ".json" && !json.Valid(data) {
		return broken
	}
	file, err := decodePortable(data)
	if err != nil {
		return broken
	}
	if reason := p.unsafeText(strings.Join(valueLines("", file), "\n")); reason != nil {
		return reason
	}
	conflicts, isMap := file[keySyncConflicts].(map[string]any)
	if file[keySyncConflicts] != nil && !isMap {
		return broken
	}
	delete(file, keySyncConflicts) // 只取出這一個，其他位置的同名欄位由擁有者拒絕
	check := func(file map[string]any) *heldReason {
		if field, found := oddField(file); found {
			return held(fmt.Sprintf("含不可同步或不認得的欄位：%q", field))
		}
		content, err := json.Marshal(file)
		owner := portableChecks[topFolder(name)]
		if err != nil || owner == nil {
			return held("沒有可用的格式檢查")
		}
		if err := owner(content); err != nil {
			return held("含不可同步或不認得的欄位：" + err.Error())
		}
		return nil
	}
	if reason := check(file); reason != nil {
		return reason
	}
	// 未採用的版本放回原欄位後，須同樣通過擁有者的檢查。
	for key, value := range conflicts {
		trial, err := decodePortable(data)
		if err != nil {
			return broken
		}
		delete(trial, keySyncConflicts)
		holder, field, whole := conflictField(trial, conflictNumber.ReplaceAllString(key, ""))
		_, exists := holder[field]
		switch {
		case holder == nil && !whole, whole && value != deletedVersion, !whole && value == deletedVersion && !exists:
			return held(keySyncConflicts + " 的 " + key + " 不對應任何欄位，請使用者處理後刪除該項")
		case value == deletedVersion:
			continue
		}
		holder[field] = value
		if reason := check(trial); reason != nil {
			return held(keySyncConflicts + " 的 " + key + "：" + reason.text)
		}
	}
	return nil
}

var fieldName = regexp.MustCompile(`^[a-z0-9_-]+$`)

// oddField 找出大小寫不同的欄位名稱。encoding/json 不分大小寫，這種欄位會與正確的欄位互相覆蓋而躲過擁有者的檢查。
func oddField(value any) (name string, found bool) {
	switch value := value.(type) {
	case map[string]any:
		for name, item := range value {
			if !fieldName.MatchString(name) {
				return name, true
			}
			if name, found = oddField(item); found {
				return name, true
			}
		}
	case []any:
		for _, item := range value {
			if name, found = oddField(item); found {
				return name, true
			}
		}
	}
	return "", false
}

var conflictNumber = regexp.MustCompile(`( \(\d+\))+$`)

// conflictField 找出 mergeFields 記下的位置在檔案中的欄位，items 的項目以識別開頭。
// whole 表示整個檔案或整個項目，只可能是一方已刪除。沒有這個位置時 holder 為 nil。
func conflictField(file map[string]any, at string) (holder map[string]any, field string, whole bool) {
	if at == "" {
		return nil, "", true
	}
	items, _ := file["items"].([]any)
	found := ""
	for _, item := range items {
		m, _ := item.(map[string]any)
		id, _ := m["id"].(string)
		switch {
		case id == "":
		case at == id:
			return nil, "", true
		case strings.HasPrefix(at, id+".") && len(id) > len(found): // 識別可能含有句點
			found, file = id, m
		}
	}
	if found != "" {
		at = at[len(found)+1:]
	}
	parts := strings.Split(at, ".")
	for _, part := range parts[:len(parts)-1] {
		if file[part] == nil {
			file[part] = map[string]any{}
		}
		next, ok := file[part].(map[string]any)
		if !ok {
			return nil, "", false
		}
		file = next
	}
	return file, parts[len(parts)-1], false
}

// valueLines 把解碼後的每個值寫成「鍵: 值」，讓憑證規則看得到標示詞與值。
func valueLines(key string, value any) (lines []string) {
	switch value := value.(type) {
	case map[string]any:
		for name, item := range value {
			lines = append(append(lines, name), valueLines(name, item)...)
		}
	case []any:
		for _, item := range value {
			lines = append(lines, valueLines(key, item)...)
		}
	default:
		lines = append(lines, fmt.Sprintf("%s: %v", key, value), fmt.Sprint(value))
	}
	return lines
}

// workFile 是記憶庫中可能同步的一個檔案。
type workFile struct {
	data []byte
	held *heldReason // 無法讀取或不是一般檔案
}

func texts(work map[string]workFile) map[string][]byte {
	files := map[string][]byte{}
	for name, file := range work {
		files[name] = file.data
	}
	return files
}

// readWork 讀取記憶庫目前的內容。tracked 中讀不到的檔案不會被當成已刪除。others 是不認得的檔案數。
func readWork(root string, tracked gitTree) (files map[string]workFile, others int, err error) {
	files = map[string]workFile{}
	unreadable, link := held("無法讀取"), held("是連結，只同步實際的檔案")
	var links []string
	err = filepath.WalkDir(root, func(full string, d fs.DirEntry, err error) error {
		rel, relErr := filepath.Rel(root, full)
		if relErr != nil || rel == "." {
			return errors.Join(err, relErr)
		}
		name := filepath.ToSlash(rel)
		class := classify(name)
		if err == nil && d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			links = append(links, name+"/")
		}
		switch {
		case class == classNever && (err != nil || d.IsDir()) && !strings.EqualFold(topFolder(name), "environment"):
			return fs.SkipDir
		case err != nil: // 其中已追蹤的檔案在下面保留
			files[name] = workFile{held: unreadable}
			return fs.SkipDir
		case d.IsDir() || class == classNever:
			return nil
		case class == classOther:
			if !neverRead(name) {
				others++
			}
			return nil
		case !d.Type().IsRegular():
			files[name] = workFile{held: link}
			return nil
		}
		data, readErr := os.ReadFile(full)
		if files[name] = (workFile{data: data}); readErr != nil {
			files[name] = workFile{held: unreadable}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	for name := range tracked {
		if _, found := files[name]; found || !classify(name).syncable() {
			continue
		}
		if slices.ContainsFunc(links, func(dir string) bool { return strings.HasPrefix(name, dir) }) {
			files[name] = workFile{held: link} // 目標可能只是尚未掛載
		} else if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name))); !errors.Is(err, fs.ErrNotExist) {
			files[name] = workFile{held: unreadable}
		}
	}
	return files, others, nil
}
