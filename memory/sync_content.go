package memory

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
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
	classExcluded                  // 排除標記，只存在於提交，見 exclusion.go
)

var (
	neverFiles = regexp.MustCompile(`(?i)(^|/)(\.munin|\.git)(/|$)|\.(sqlite3?|db)(-[a-z]+)?$|\.(log|jsonl|key|pem|p12|pfx)$|(^|/)(\.env(\.[^/]*)?|\.?credentials(\.json|\.ya?ml)?|auth\.json|id_(rsa|dsa|ecdsa|ed25519)[^/]*|\.munin-write-check-[^/]*)$|^(config|device|notices|sync|sync-limits)\.json$`)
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
	case exclusionFiles.MatchString(name):
		return classExcluded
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

// syncable 表示由工作目錄同步。
func (c syncClass) syncable() bool { return c > classNever && c != classExcluded }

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

	privateData map[string][]byte // 記憶檔案的內容
	root        string            // 記憶庫的實體位置，見 readPrivate
	unsure      []*diskFile       // private/ 之下有無法確定身分的段落的檔案，由 trace 連同其他工作檔一起回報
	recorded    bool              // 這台有保存的來源紀錄，或讀不出來。來源追蹤完成以前，restricts 以此代替追蹤的結果
	traced      bool              // origins 已經算出
	disk        diskCache         // 讀過的檔案。一次同步重讀設定好幾次，內容沒有變的檔案只解析一次
	privateDisk map[string]*diskFile
	diskTree    *linkTree // 讀取當時的工作目錄與其中每個連結的內容，見 workLinks
	diskLinks   map[string][]byte

	// 由 syncRun.trace 計算。
	origins      origins         // 受限的來源
	present      origins         // 同上，不含已經找不到的
	gonePrivate  []string        // 已經找不到的本機限定識別與檔案
	goneProjects map[string]bool // 本機限定的概覽已經找不到的專案
	lost         bool            // 限制的紀錄缺少一部分
	guards       []limitRecord   // 見 guard
	goneRecords  bool            // 保存的紀錄中有已經找不到的來源
}

func newSyncPolicy(access *Access) *syncPolicy {
	return &syncPolicy{access: access, privateIDs: map[string]bool{}, privateFiles: map[string]bool{}, privateText: map[string]bool{}, privateProjects: map[string]bool{},
		privateData: map[string][]byte{}, privateDisk: map[string]*diskFile{}, disk: diskCache{}}
}

// syncSettings 只取得設定，尚未讀取本機限定的內容。root 是記憶庫的實體位置。
// 讀取以前先確認 settings.json 沒有經連結離開記憶庫：同步用的設定也只能來自記憶庫，否則改庫外的檔案就改變送出的內容，
// 而且要在讀到庫外的設定以前擋下，結果才不隨它的內容改變。
func syncSettings(root string, access *Access) (*syncPolicy, error) {
	if viaLink(root, settingsFile) {
		tree, links, err := workLinks(root)
		if err != nil {
			return nil, err
		}
		if _, _, outside := tree.resolve(settingsFile, links); outside {
			return nil, told(settingsFile + " 是指向記憶庫以外的連結，同步用的設定不在記憶庫內，同步因此停止，尚未完成的步驟不再繼續。請使用者把它換成記憶庫內的檔案，或改成記憶庫內的相對路徑")
		}
	}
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
			// 不退回較寬的預設。值來自記憶庫裡的 settings.json，不說名稱的時候也不回顯
			return nil, invalid(setting.key + " 的設定值" + either(fmt.Sprintf(" %q ", value), "") + "無效，請執行 munin settings 修正")
		}
		*setting.into = value
	}
	return p, nil
}

// openSyncPolicy 讀取設定與本機限定的內容。root 是記憶庫的實體位置，與 Git 用的是同一個（見 syncRun.root）。
func openSyncPolicy(runtimeRoot, root string, access *Access, disk diskCache) (*syncPolicy, error) {
	p, err := syncSettings(root, access)
	if err != nil {
		return nil, err
	}
	p.disk = disk
	// 匯入紀錄存在卻讀不出來時，這台電腦記下的限制無從得知，不能照不完整的授權同步。名稱確實不存在時表示沒有匯入過，照常。
	if checkLocalLimits(runtimeRoot) != nil {
		return nil, &Restricted{"匯入紀錄 " + importRecordFile + " 無法讀取，不能確認這台電腦記下的範圍限制，同步因此停止，尚未完成的步驟不再繼續。" +
			"請先修復本機狀態目錄（預設 ~/.munin）的這個檔案，或由備份放回，再重新同步"}
	}
	saved, err := readLimits(runtimeRoot) // 讀不出來時由 trace 回報
	p.recorded = err != nil || len(saved) > 0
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
	p.local = []string{home, runtimeRoot, access.dataRoot, root, access.context.Dir}
	for _, l := range locations {
		p.local = append(p.local, l.Root, l.Git)
	}
	return p, p.readPrivate(root)
}

// readPrivate 蒐集本機限定的內容。任何一處讀不到，就無法判斷其他檔案是否衍生自它，因此整個同步停止。
// private/ 只放實際的檔案與資料夾：private 本身或它之下的任何項目是連結時，不論名稱與指向哪裡都不解開，直接停止。
// 依連結的名稱與目標逐類處理時，每多一類就可能漏掉一類。dataRoot 須是記憶庫的實體位置。
func (p *syncPolicy) readPrivate(dataRoot string) error {
	fail := func(name string, err error) error {
		return told("無法讀取本機限定的內容，不能確認其他檔案是否衍生自它，同步因此停止，尚未完成的步驟不再繼續。請使用者檢查 "+
			either(name, "private/ 之下每一個檔案與資料夾的讀取權限，以及它們是不是文字檔（不顯示名稱；例如在記憶庫執行 ls -laR private，隱藏的檔案與資料夾也要看）"), err)
	}
	tree, links, err := workLinks(dataRoot)
	if err != nil {
		return err
	}
	p.root, p.diskTree, p.diskLinks = dataRoot, tree, links
	if err := privateLinks(links); err != nil {
		return err
	}
	for _, folder := range slices.Sorted(maps.Keys(tree.kids[""])) {
		if !namedPrivate(folder) {
			continue
		}
		root := filepath.Join(dataRoot, folder)
		err := filepath.WalkDir(root, func(full string, d fs.DirEntry, err error) error {
			if err != nil {
				return fail(folder+"/", err)
			}
			rel, err := filepath.Rel(root, full)
			if err != nil || d.IsDir() {
				return err
			}
			rel = filepath.ToSlash(rel)
			p.privateFiles[rel] = true
			p.private = append(p.private, plainSource("private/"+rel))
			if !d.Type().IsRegular() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return fail(folder+"/"+rel, err)
			}
			p.privateInfo = append(p.privateInfo, info)
			name := folder + "/" + rel
			file, err := p.disk.read(name, full)
			if err != nil {
				return fail(name, err)
			}
			p.privateDisk[name] = file
			p.privateText[file.plain()] = true
			// 不分名稱與深度，每個文字檔的段落與識別都要比對，其中的識別與 Markdown 的一樣記進來源的紀錄。
			// 一般名稱的 Markdown 在下面連同它的其他名稱一起處理；不是文字的檔案只比對整份，不因此停止。
			if utf8.Valid(file.data) && (neverRead(name) || !strings.EqualFold(path.Ext(name), ".md")) {
				p.privateData[name] = file.data
				if len(file.uncertain()) > 0 {
					p.unsure = append(p.unsure, file)
				}
				p.keep(markdown{name: name, real: name}, file.sections())
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	for _, f := range insideMarkdown(dataRoot, tree, links) {
		if !namedPrivate(f.name) && !namedPrivate(f.real) {
			continue
		}
		file, err := p.disk.read(f.real, filepath.Join(dataRoot, filepath.FromSlash(f.real)))
		if err != nil {
			return fail(f.name, err)
		}
		if !utf8.Valid(file.data) {
			return fail(f.name, told("不是 UTF-8 文字"))
		}
		p.privateData[f.name] = file.data
		if f.name == f.real { // 同一個檔案的其他名稱另外解析，寫壞的註解也不重複列
			p.privateDisk[f.name] = file
			if len(file.uncertain()) > 0 {
				p.unsure = append(p.unsure, file)
			}
		}
		p.keep(f, file.sections()) // 起始標記之後的內容也是本機限定，只用來擋下，不輸出
	}
	p.private = slices.DeleteFunc(p.private, func(ref string) bool { return ref == "" })
	return p.forgetTemplates()
}

// keep 記下一個本機限定檔案的每一段正文，以及其中認得出的識別與本機限定的專案概覽。
func (p *syncPolicy) keep(f markdown, doc *Document) {
	for _, s := range doc.sections {
		p.privateText[sectionText(s)] = true
		e := placeOf(f)
		if who := identityOf(s); who != nil {
			e = judge(f, *who)
			p.privateIDs[e.ID] = true
			p.private = append(p.private, plainSource(e.ID))
		}
		if id := projectOf(e); e.Kind == "overview" && id != "" {
			p.privateProjects[id] = true
		}
	}
}

// 同步的訊息裡，凡是來自檔案的文字（檔名、行數、標題、識別、其他程式的錯誤訊息）都不直接寫成字串，而是以 either 連同
// 「不說的時候改說什麼」一起包起來。要輸出哪一個，由同步結束時的 restricts 決定（見 syncRun.conceal 與 render）：
// 組出訊息的當下不決定，所以等待鎖的期間授權收緊了，先前組好的訊息也不會說出名稱。三個記號是私人使用區的字元。
const altOpen, altMid, altClose = "\ue000", "\ue001", "\ue002"

var (
	altMarks     = strings.NewReplacer(altOpen, "", altMid, "", altClose, "")
	alternatives = regexp.MustCompile(`(?s)\x{e000}([^\x{e000}\x{e002}]*?)\x{e001}([^\x{e000}\x{e002}]*)\x{e002}`)
)

// either 的 open 是來自檔案的文字，fixed 是不說的時候的固定文字。open 裡的記號先拿掉，檔名不能自己冒充記號。
func either(open, fixed string) string {
	return altOpen + altMarks.Replace(open) + altMid + fixed + altClose
}

// listed 與 either 相同，但 open 是已經組好的一段說明，裡面可以再有 either（例如逐一列出的檔名）。
func listed(open, fixed string) string { return altOpen + open + altMid + fixed + altClose }

// spoken 把訊息中的每一處 either 換成其中一個。restricted 為是時只留下固定文字。
func spoken(text string, restricted bool) string {
	pick := "$1"
	if restricted {
		pick = "$2"
	}
	for strings.Contains(text, altOpen) {
		next := alternatives.ReplaceAllString(text, pick)
		if next == text { // 記號不成對：不能確定哪一段是檔案的文字，整段不說
			return "（訊息無法顯示）"
		}
		text = next
	}
	return altMarks.Replace(text)
}

// unnamed 代替不能說出名稱的檔案。
const unnamed = "不顯示名稱的檔案"

// shown 是寫進訊息的檔案名稱，見 either。同步的每一則訊息提到檔案時都經過這裡或 syncRun.shown。
func (p *syncPolicy) shown(name string) string { return either(name, unnamed) }

// syncError 是同步自己組出的錯誤說明，cause 是造成它的原因（作業系統、Git 或其他模組回報的）。
// 記憶庫有受限的內容時只輸出 text 與 cause 的固定分類，不輸出 cause 自己的文字，見 syncRun.conceal。
type syncError struct {
	text  string
	cause error
}

func (e *syncError) Error() string {
	if e.cause == nil {
		return e.text
	}
	return e.text + "\n" + e.cause.Error()
}
func (e *syncError) Unwrap() error { return e.cause }

// told 建立同步自己的錯誤說明。text 提到檔案時用 shown 或 either。
func told(text string, cause ...error) error { return &syncError{text, errors.Join(cause...)} }

// syncInvalid 是同步自己指出的輸入錯誤，呼叫端仍以 InvalidInput 辨識。
// 其他模組的 InvalidInput 可能回顯設定檔或輸入的值，受限時只留分類，見 fixedParts。
type syncInvalid struct{ text string }

func (e *syncInvalid) Error() string { return e.text }
func (e *syncInvalid) Unwrap() error { return InvalidInput(e.text) }
func invalid(text string) error      { return &syncInvalid{text} }

// findPrivateLinks 與 namedPrivate 的判定相同：不分大小寫，結尾可以有句點與空白，其他以 private 開頭的名稱不算。
// 只比對最上層的名稱：其下的名稱可能含換行或不是 UTF-8，比對整個路徑會漏掉它們。
const findPrivateLinks = `find . -maxdepth 1 -iregex '\./private[. ]*' -exec find {} -type l \;`

// privateLinks 在 private 本身或它之下有連結時回報錯誤並列出它們。links 是 workLinks 找到的全部連結。
func privateLinks(links map[string][]byte) error {
	var list []string
	for _, name := range slices.Sorted(maps.Keys(links)) {
		if namedPrivate(name) {
			list = append(list, name)
		}
	}
	if len(list) == 0 {
		return nil
	}
	return told("private/ 只能放實際的檔案與資料夾，其中有符號連結：" +
		either(strings.Join(list, "、"), fmt.Sprintf("共 %d 個，不顯示名稱。請使用者在記憶庫執行 %s 列出它們", len(list), findPrivateLinks)) +
		"。同步不解開它們，不能確認其他檔案是否衍生自本機限定的內容，同步因此停止，尚未完成的步驟不再繼續。" +
		"請使用者把連結換成實際的檔案，或移出 private/。移出之後，連結指向的檔案會照一般內容同步；要讓它留在這台電腦，請把實際的檔案放進 private/")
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
	if who := identityOf(s); who != nil {
		return cmp.Or(plainText(who.Body), who.Title)
	}
	_, title, body := handwritten(s.raw)
	return cmp.Or(body, title)
}

// fromPrivate 表示內容就是 private/ 的檔案，不論是硬連結或整份複製。
func (p *syncPolicy) fromPrivate(name string, data []byte) bool {
	return p.privateText[plainText(string(data))] || p.privateLink(name)
}

func (p *syncPolicy) privateLink(name string) bool {
	if len(p.privateInfo) == 0 {
		return false
	}
	real, ok, _ := p.diskTree.resolve(name, p.diskLinks) // 只在記憶庫之內解開，見 insideMarkdown
	if !ok {
		return false
	}
	info, err := os.Lstat(filepath.Join(p.root, filepath.FromSlash(real)))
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
	gone       bool // 來源已經找不到，依先前確定的限制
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
	case classExcluded: // 內容固定，沒有其他須檢查的
		if toLF(text) != string(exclusionData(name)) {
			return held("不是 Munin 產生的排除標記")
		}
		return nil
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

// piece 是檔案中的一段。text 是正文，full 是解碼後的全部文字，已由 searchable 整理。
type piece struct {
	Entry
	path, text, full string
	whole            string // 所在檔案的完整文字，供辨識整份本機限定副本
	unsure           bool   // 檔案有無法確定身分的段落，見 piecesOf。工作檔有這種段落時同步已經停止；Git 中的版本取保守的一邊，所在的位置視為本機限定
	place            string // 見 anywhere
}

// piecesOf 列出一個檔案的每一段，起始標記之後的也在內。無法解析的註解、設定與需求檔以其中出現的專案識別為範圍。
func piecesOf(name string, data []byte) []piece { return sectionMemo(nil).piecesOf(name, data) }

// sectionMemo 記下同一個檔案中出現過的段落。一段的結果只由檔名與它的原文決定，歷史中一再重複的段落不必每個版本重新解析；
// 整份原文仍然每個版本都切段並核對註解，因此結果與沒有它時相同。nil 表示不記。
type sectionMemo map[[2]string]sectionPiece

type sectionPiece struct {
	piece
	unsure bool // 見 uncertain
}

func (m sectionMemo) piecesOf(name string, data []byte) (list []piece) {
	text := string(data)
	whole := plainText(text)
	switch {
	case strings.EqualFold(path.Ext(name), ".md"), namedPrivate(name), name == "": // private/ 之下的文字檔不分名稱都取段落，見 readPrivate
		var stray []string
		for _, raw := range splitSections(text) { // 起始標記之後的範圍也決定能不能說出檔名
			one, known := m[[2]string{name, raw}]
			if !known {
				doc := &Document{}
				if doc.add(raw); len(doc.sections) == 0 {
					continue
				}
				s := doc.sections[0]
				e := sectionOf(name, s)
				full, _ := e.allText()
				one = sectionPiece{piece{Entry: e, path: name, text: sectionText(s), full: searchable(name + "\n" + s.raw + "\n" + full)}, unsure(s)}
				if m != nil {
					m[[2]string{name, raw}] = one
				}
			}
			if list = append(list, one.piece); one.unsure {
				stray = append(stray, raw)
			}
		}
		// 有無法確定身分的段落時，檔案另有一筆沒有識別的來源：寫壞的註解（可能跨過標題）與那些段落提到的專案是它的範圍，位置視為本機限定。
		// 只限制這個檔案，不動其中認得出的條目：它們的識別、範圍與來源仍然照自己的註解。
		if stray != nil {
			stray = append(stray, muninComments.FindAllString(text, -1)...)
			list = append(list, piece{Entry: Entry{Scope: mentionedProjects(strings.Join(stray, "\n"))}, path: name, unsure: true})
		}
	default:
		if file, err := decodePortable(data); err == nil { // 識別可能以跳脫字元寫成
			text += "\n" + strings.Join(valueLines("", file), "\n")
		}
		list = append(list, piece{Entry: Entry{Scope: mentionedProjects(text)}, path: name, text: whole, full: searchable(name + "\n" + text)})
		// 其中認得出的條目可以被引用，它們的識別、範圍與來源照自己的註解，檔案也因此受到它們的限制。
		if utf8.Valid(data) {
			for _, s := range parseSections(string(data)).sections {
				if identityOf(s) != nil {
					list = append(list, piece{Entry: sectionOf(name, s), path: name, text: sectionText(s), full: searchable(name + "\n" + s.raw)})
				}
			}
		}
	}
	if len(list) == 0 {
		list = []piece{{path: name}}
	}
	for i := range list {
		list[i].whole = whole
	}
	return list
}

// identityOf 是一個段落在同步裡的身分：主線確定解析出的條目（可提供的，或註解正確而正文另有問題的），否則為 nil（手寫內容）。
// 限制、保護、搬移、接收時的配對與副本提醒都只用它。能不能提供由主線另外判定（section.entry），不提供的檔案不送出也不套用，
// 但它仍然是那一筆。同步不自己解讀註解：帶著條目註解而主線無法確定的段落見 unsure，工作檔有這種段落時整個同步停止。
func identityOf(s section) *Entry { return s.known() }

// uncertain 說明一個段落為什麼無法確定它是哪一筆，可以確定時為空字串。這是唯一的判斷：工作檔有這種段落時整個同步停止，
// Git 中的版本、其他設備送來的內容與合併的結果有這種段落時，那個檔案不送出也不套用（見 document）。
// 「看得出是條目註解」沿用主線讀取的判斷（hasEntryComment），不另寫一套辨認，也不從寫壞的註解猜識別：猜一種寫法，下一種就繞過。
// 以 munin 開頭的一般註解也算：它與條目註解只差在內容，放在哪裡都同樣處理，才不會同一種寫法在不同位置有不同的結果。
func uncertain(s section) string {
	who, marked := s.known(), 0
	if strings.Contains(s.raw, "<!--") {
		marked = len(muninComments.FindAllString(s.raw, 2))
	}
	switch {
	case who == nil && s.broken == unparsed:
		return "註解無法解析"
	// 主線切段時已經判定過，不必每一段再比對一次。只有「另提到其他專案」會蓋掉「註解無法解析」的判定，這時才重新看。
	case who == nil && (s.broken == misplaced || s.broken == identified && hasEntryComment(foldComment(s.raw))):
		return "註解不在二級標題的下一行"
	case who == nil && marked > 0:
		return "以 munin 開頭的註解不是條目註解"
	case who == nil:
		return ""
	case s.broken == extraComment: // 例如下一筆的標題寫壞，它的註解併進這一段：那一筆的識別、範圍與來源都不見了
		return "同一段有兩個條目註解，其中一筆的標題可能寫壞了"
	case len(who.twice) > 0: // 讀取以最後一個為準，前一個寫的範圍或來源就被略過
		return "註解的同一個欄位寫了兩次"
	case marked > 1:
		return "條目的正文另有以 munin 開頭的註解"
	}
	return ""
}

func unsure(s section) bool { return uncertain(s) != "" }

// unsureAt 是一個 unsure 的段落。不引用它的標題或正文：範圍無從得知，不能確認可以顯示。
type unsureAt struct {
	line int // 段落的第一行
	why  string
}

// unsureIn 找出一份文件中 unsure 的段落。
func unsureIn(doc *Document) (list []unsureAt) {
	line := 1
	for _, s := range doc.sections {
		if why := uncertain(s); why != "" {
			list = append(list, unsureAt{line, why})
		}
		line += strings.Count(s.raw, "\n")
	}
	return list
}

// restricts 表示對這次執行來說，記憶庫有受限的內容或生效的限制：有對象（含隨拋聊天）的等級低於同步所需，或來源追蹤判定任何內容的授權不允許
// （受保護的內容與遺失的紀錄也在其中）。來源還沒有追蹤完時（讀取 private/ 就失敗的時候），這台只要有保存的來源紀錄就算有。
// 同步的輸出能不能說出檔名、行數與其他程式的訊息，都只問這裡，而且只在結束時問一次，見 syncRun.conceal。
func (p *syncPolicy) restricts() bool {
	if p.access != nil && p.access.restricts(Sync) {
		return true
	}
	if !p.traced {
		return p.recorded
	}
	for _, level := range p.origins.limits {
		if level == forbidden {
			return true
		}
	}
	return false
}

// unsureListed 是停止的說明最多列出幾處。一個檔案可以有幾千處，全部列出只會讓做法被淹沒。
const unsureListed = 20

// 不說出檔名時，請使用者自己找到它的固定做法。做法與檔案的內容無關，Munin 也沒有說出任何名稱；每一種都有測試實際照做。
const (
	whyUnnamed = "這個記憶庫有授權受限或受保護的內容，或這次無法確認有沒有" // 授權不明時同樣不說
	// UnnamedAdvice：沒有納入同步、或其他設備送來而沒有套用的檔案。
	UnnamedAdvice = whyUnnamed + "，同步的說明因此不說出任何檔名與位置。" +
		"請使用者在記憶庫執行 git status --untracked-files=all：沒有納入同步的檔案列為未追蹤或已修改，其他設備送來而沒有套用的列為已修改或已刪除；" +
		"private/ 不在 Git 裡，請看其中最近修改的檔案，以 . 開頭的檔案、資料夾與不是 .md 的文字檔也算"
	// UnchangedAdvice：接在 UnnamedAdvice 之後。先前已提交（不一定已送出）、之後沒有再修改的檔案，git status 不會列出。受限的來源與引用它們的檔案
	// 都在這台的 limitsFile（見 records），因內容本身而沒有納入的不在其中。
	UnchangedAdvice = "git status 沒有列出時，是先前已提交、之後沒有再修改的檔案（上列原因以「已提交的版本」開頭的，以及受授權限制的）。" +
		"請使用者執行 grep '\"path\"' ~/.munin/" + limitsFile + " | sort -u 列出這台記下的受限位置，再從中核對：檔名是整理過的寫法（一律小寫與半形，去掉看不見的字元，&、<、> 寫成 \\u0026、\\u003c、\\u003e），也包含 private/ 的檔案與歷史中的舊位置；" +
		"本機狀態目錄不是預設的 ~/.munin 時，換成實際的位置。名稱對不上，或原因是憑證、路徑或格式而不在其中時，" +
		"請在記憶庫執行 git -c core.quotepath=false ls-files 列出所有已追蹤的檔案，依原因與實際的名稱核對"
	// adviceBothChanged：兩台設備都改過、兩邊都已提交的檔案，git status 看不出來。
	adviceBothChanged = whyUnnamed + "，因此不說出檔名。請使用者在記憶庫執行 git diff --name-only HEAD...FETCH_HEAD 與 " +
		"git diff --name-only FETCH_HEAD...HEAD：前者是其他設備改過的檔案，後者是這台改過的，兩份都有的就是兩台都改過的檔案"
	// adviceCommitted：這一次提交動到的檔案。
	adviceCommitted = whyUnnamed + "，因此不說出檔名。請使用者在記憶庫執行 git show --stat HEAD 查看這次提交動到的檔案；" +
		"之後又有新的提交時，改用 git log --stat 往前找"
	// adviceUnpushed：尚未送出的提交裡的檔案。
	adviceUnpushed = whyUnnamed + "，因此不說出檔名。請使用者在記憶庫執行 git log --stat FETCH_HEAD..HEAD 查看尚未送出的提交動到的檔案" +
		"（還沒有推送過時用 git log --stat）"
)

// 接在訊息後面的做法：沒有受限的內容時不出現。
var (
	hintBothChanged = either("", "。"+adviceBothChanged)
	hintCommitted   = either("", "。"+adviceCommitted)
	hintUnpushed    = either("", "。"+adviceUnpushed)
)

// UnsureSearchTerms 是 git status 找不到時（例如升級以前就提交過的內容）請使用者搜尋的字串，不分大小寫。它們由判斷本身推得：
// 無法確定的段落不是有以 munin 開頭的註解（muninComments），就是被主線認成條目註解（hasEntryComment），後者照一般寫法
// 一定有 munin、m- 開頭的識別，或 kind、scope、sources、status 這幾個欄位中的一個。測試把這份清單與判斷綁在一起。
var UnsureSearchTerms = []string{"munin", "<!--", "m-", "kind", "scope", "sources", "status"}

// unsureError 是工作檔有 unsure 的段落時停止同步的說明，沒有時為 nil。做法寫在前面、位置列在最後：
// 名稱疑似含憑證時輸出會遮掉它之後的文字，做法不能跟著不見。同步可能已經做到一半，因此不說提交或推送了沒有，由結果的其他部分回報。
//
// 能不能指出位置，不看無法確定的段落裡寫了什麼：它無法解析，怎麼整理它的文字都會有下一種寫法。記憶庫有任何受限的內容時（見 restricts）
// 一律只說有幾處；完全沒有時，沒有任何檔名需要隱藏，才逐一指出。
func (p *syncPolicy) unsureError(files []*diskFile) error {
	if len(files) == 0 {
		return nil
	}
	slices.SortFunc(files, func(a, b *diskFile) int { return cmp.Compare(a.name, b.name) })
	var items []string
	total := 0
	for _, file := range slices.Compact(files) {
		for _, at := range file.uncertain() {
			if total++; len(items) < unsureListed {
				items = append(items, fmt.Sprintf("%s 第 %d 行起的段落（%s）", p.shown(file.name), at.line, at.why))
			}
		}
	}
	where := strings.Join(items, "、")
	if total > len(items) {
		where += fmt.Sprintf("、其餘 %d 處未列出，修正後重新同步會繼續指出", total-len(items))
	}
	hidden := fmt.Sprintf("共 %d 處，不指出位置。%s。這樣找不到時（升級以前就提交過的內容不會出現在 git status），"+
		"在整個記憶庫搜尋下列字串並逐一核對：%s。每一筆正常的條目也有這些字串；沒有註解外框、只寫著識別與欄位的文字同樣會被認成條目註解；"+
		"寫成全形、跳脫或被其他字元隔開時搜尋不到，只能逐一查看最近改過的檔案", total, UnnamedAdvice, strings.Join(UnsureSearchTerms, "、"))
	return told("有段落帶著條目註解，卻無法確定它是哪一筆，同步因此停止，尚未完成的步驟不再繼續。" +
		"請使用者開啟檔案修正後重新執行 munin memory-sync：註解須緊接在二級標題的下一行，寫成一行 <!-- munin {…} -->，內容是合格的 JSON，" +
		"每個欄位只寫一次、型別正確（id、kind、status 是文字，scope、sources 是文字的清單），一個二級標題只有一個註解；" +
		"不是條目的說明文字，不要寫成以 munin 開頭的註解，程式碼區塊裡也一樣；要示範條目註解的寫法時，請把 < 與所有引號改成 HTML 寫法（&lt;、&quot;）。" +
		"有問題的段落：" + listed(where, hidden))
}

// restricted 核對授權，任何一段或它的來源受限就算。
func (p *syncPolicy) restricted(name string, data []byte) *heldReason {
	if !classify(name).syncable() {
		return nil
	}
	if err := p.access.Check(Sync, Resource{Path: filepath.FromSlash(name)}); err != nil {
		return &heldReason{text: err.Error(), restricted: true}
	}
	for _, c := range piecesOf(name, data) {
		basis := p.access.basis(c.Entry)
		if own := len(p.access.owners(Sync, c.Entry)) > 0; own || p.origins.of(basis) == forbidden {
			return &heldReason{text: "內容或來源的授權不允許同步", restricted: true, gone: !own && p.present.of(basis) != forbidden}
		}
		if len(p.guards) > 0 {
			candidate := guardFor(c)
			if slices.ContainsFunc(p.guards, func(r limitRecord) bool { return r.covers(candidate) }) {
				return &heldReason{text: "內容或來源的授權不允許同步", restricted: true, gone: true}
			}
		}
	}
	return nil
}

var (
	// munin 之後是空白或文字的結尾：正文最後幾個字是註解的開頭時，寫進檔案後補上的換行會讓它成立，所以結尾也算
	muninComments = regexp.MustCompile(`(?is)<!--\s*munin(\s.*?(-->|$)|$)`)
	conflictMarks = regexp.MustCompile(`(?m)^(<<<<<<<|>>>>>>>)( |$)`)
)

// sectionOf 以讀取與寫入共用的判定，說明一段內容是什麼。
func sectionOf(name string, s section) Entry {
	if file, who := (markdown{name: name, real: name}), identityOf(s); who != nil {
		return judge(file, *who)
	} else {
		return placeOf(file)
	}
}

// unsafeText 沿用記憶寫入的憑證與本機路徑規則，另辨識對本機限定內容的引用。
func (p *syncPolicy) unsafeText(text string) *heldReason {
	switch {
	case explicitSecret(text, "") != nil:
		return held("疑似含憑證")
	case HasMachinePath(text, p.local...):
		return held("含這台電腦或使用者目錄的路徑")
	}
	if len(p.private)+len(p.gonePrivate) == 0 {
		return nil
	}
	if text = searchable(text); !p.mentionsPrivate(text) {
		return nil
	}
	return &heldReason{text: "引用本機限定的內容", gone: !mentionsAny(text, p.private)}
}

// mentionsPrivate 的 text 須已由 searchable 整理。
func (p *syncPolicy) mentionsPrivate(text string) bool {
	return mentionsAny(text, p.private) || mentionsAny(text, p.gonePrivate)
}

func mentionsAny(text string, refs []string) bool {
	return slices.ContainsFunc(refs, func(ref string) bool { return strings.Contains(text, ref) })
}

// fromPrivateProject 表示內容來自概覽為本機限定的專案。
func (p *syncPolicy) fromPrivateProject(e Entry) bool {
	return fromProject(e, p.privateProjects) || fromProject(e, p.goneProjects)
}

// fromProject 核對每日摘要與對話索引的全部專案範圍，以及任何內容的來源。索引可能屬於多個專案。
func fromProject(e Entry, projects map[string]bool) bool {
	return (e.Kind == "daily" || e.Kind == "history") && (projects[projectOf(e)] || slices.ContainsFunc(e.Scope, func(tag string) bool {
		kind, id := splitTag(tag)
		return kind+":" == scopeProject && projects[id]
	})) || slices.ContainsFunc(e.Sources, func(source string) bool {
		return slices.ContainsFunc(sourceForms(source), func(text string) bool {
			kind, id := splitTag(text)
			return kind+":" == scopeProject && projects[id]
		})
	})
}

// allText 是條目解碼後的全部文字，註解中的文字可能以跳脫字元寫成。ok 為 false 表示有欄位無法解析。
func (e Entry) allText() (text string, ok bool) {
	lines := []string{e.plain(), e.ID, e.Replaces}
	for key, raw := range e.extra {
		var value any
		if json.Unmarshal(raw, &value) != nil {
			return "", false
		}
		lines = append(lines, valueLines(key, value)...)
	}
	return strings.Join(lines, "\n"), true
}

func (p *syncPolicy) document(name, text string) *heldReason {
	if conflictMarks.MatchString(text) {
		return held("含未處理的 Git 衝突標記")
	}
	doc := ParseDocument([]byte(text))
	// 與工作檔用同一個判斷：有無法確定身分的段落，或有不提供內容的條目，這個檔案在任何位置都不送出也不套用。
	if slices.ContainsFunc(doc.sections, func(s section) bool { return unsure(s) || s.entry == nil && identityOf(s) != nil }) {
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
		case p.fromPrivateProject(e):
			return &heldReason{text: "衍生自本機限定的專案概覽", gone: !fromProject(e, p.privateProjects)}
		}
		all, ok := e.allText()
		if !ok {
			return held("條目註解無法解析，不能核對授權範圍")
		}
		if raw := e.extra[keyFiltered]; raw != nil && strings.TrimSpace(string(raw)) != "true" {
			return held("歷史內容的篩選標示無效")
		}
		if reason := p.unsafeText(all); reason != nil {
			return reason
		}
		if p.origins.of(e.Sources) != unlimited {
			text := "來源衍生自本機限定的內容"
			switch outside, staged, stored := p.origins.leaves(e.Sources); { // 只建議照做之後真的有用的做法
			case stored:
				text = leavesLibraryText + "這個連結在 Git 的提交或歷史中也是這樣，舊的版本仍然算數，只改連結沒有用。下一步：把來源改成實際檔案在記憶庫內的路徑"
			case staged:
				text = leavesLibraryText + "這個連結也在 Git 的暫存區，那裡的版本同樣算數。下一步：把來源改成實際檔案在記憶庫內的路徑，或把連結改成記憶庫內的相對路徑並以 git add 更新暫存區"
			case outside:
				text = leavesLibraryText + "下一步：把來源改成實際檔案在記憶庫內的路徑，或把連結改成記憶庫內的相對路徑"
			}
			return &heldReason{text: text, gone: p.present.of(e.Sources) == unlimited}
		}
	}
	return nil
}

const leavesLibraryText = "來源經過指向記憶庫以外的連結（內容是絕對路徑，或往上離開了記憶庫），其他設備無法得到相同的位置。"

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
		return nil, told("含多份文件")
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
			return held("含不可同步或不認得的欄位" + either(fmt.Sprintf("：%q", field), ""))
		}
		content, err := json.Marshal(file)
		owner := portableChecks[topFolder(name)]
		if err != nil || owner == nil {
			return held("沒有可用的格式檢查")
		}
		if err := owner(content); err != nil {
			return held("含不可同步或不認得的欄位" + either("："+err.Error(), ""))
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
			return held(keySyncConflicts + " 的" + either(" "+key+" ", "某一項") + "不對應任何欄位，請使用者處理後刪除該項")
		case value == deletedVersion:
			continue
		}
		holder[field] = value
		if reason := check(trial); reason != nil {
			return held(keySyncConflicts + " 的" + either(" "+key, "某一項") + "：" + reason.text)
		}
	}
	return nil
}

var portableField = regexp.MustCompile(`^[a-z0-9_-]+$`)

// oddField 找出大小寫不同的欄位名稱。encoding/json 不分大小寫，這種欄位會與正確的欄位互相覆蓋而躲過擁有者的檢查。
func oddField(value any) (name string, found bool) {
	switch value := value.(type) {
	case map[string]any:
		for name, item := range value {
			if !portableField.MatchString(name) {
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
		case class == classOther || class == classExcluded:
			if !neverRead(name) {
				others++
			}
			return nil
		case !d.Type().IsRegular():
			files[name] = workFile{held: link}
			return nil
		}
		data, readErr := readRegular(full)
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
