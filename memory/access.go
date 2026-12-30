package memory

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Level 是允許的讀寫範圍。零值是隔離，漏填時不會放寬。
type Level int

const (
	Isolated Level = iota
	ReadOnly
	ReadWrite
)

var levelNames = []string{"isolated", "read-only", "read-write"}

func (l Level) String() string { return levelNames[l] }

func (l Level) MarshalText() ([]byte, error) { return []byte(l.String()), nil }

func (l *Level) UnmarshalText(text []byte) error {
	i := slices.Index(levelNames, string(text))
	if i < 0 {
		return fmt.Errorf("授權等級須為 %s", strings.Join(levelNames, "、"))
	}
	*l = Level(i)
	return nil
}

// None 表示已確認不屬於任何帳號、專案、AI 或環境。空字串則是無法辨識，會套用該類最嚴的限制。
const None = "none"

// Unconnected 作為 Account 時，表示平台接入已確認這個帳號尚未接入，不能讀寫記憶內容。
// 其他模組的設定與狀態不受影響，帳號限制依無法辨識處理。
const Unconnected = "unconnected"

// EphemeralEnv 是啟動隨拋聊天的平台或啟動設定所提供的環境變數。
// 未設定表示未提供，0 或 false 表示一般對話，其他值一律視為隨拋。
const EphemeralEnv = "MUNIN_EPHEMERAL"

// Context 描述一個對話的存取情境，也用來描述匯入內容原本來自哪個對話。
type Context struct {
	AI, Account, Environment string

	Project      string // 呼叫端宣告的專案，由 Dir 辨識得出時不採用，見 Access.projectOf
	Conversation string // 平台提供的對話識別
	Dir          string // 對話的工作目錄或工作樹，須為本機絕對路徑
	Ephemeral    string // 隨拋標識的原值，見 EphemeralEnv。空字串表示未提供

	// Via 是由環境偵測到的 AI 平台，包含啟動這個對話的其他 AI，只需平台、帳號、環境與對話識別。
	// 結果會回到啟動者，因此它們的限制一併套用，宣告的識別只能收緊、不能放寬。
	Via []Context

	owners [][]string // 工作目錄歸屬不明時，每個可能專案的適用範圍，由 projectOf 填寫
	past   string     // 見 place.past，只用於匯入的來源
}

func (c Context) unconnected() bool {
	return c.Account == Unconnected || slices.ContainsFunc(c.Via, Context.unconnected)
}

// outside 用於省略專案時由工作目錄辨識的命令：確定不在任何已登記的專案時視為 None，不套用最嚴的限制。
func (c Context) outside() Context {
	if c.Project == "" && c.Dir != "" {
		c.Project = None
	}
	return c
}

// viewer 是核定後、用來判斷內容是否適用的情境。匯入與讀取決定能看到什麼、能寫到哪裡時只能用它，
// 請求中宣告的 Context 只能交給 OpenAccess、openWriter 等核定的函式，見 TestOnlyApprovalReadsTheDeclaredContext。
func (a *Access) viewer() Context { return a.context.viewer() }

// viewer 是判斷內容是否適用時的情境。自稱的平台不在偵測到的平台中時，仍以偵測到的為準，否則會帶出其他平台限定的內容。
func (c Context) viewer() Context {
	if len(c.Via) > 0 && !slices.ContainsFunc(c.Via, func(v Context) bool { return v.AI == c.AI && v.Account == c.Account }) {
		c.AI, c.Account = c.Via[0].AI, c.Via[0].Account
	}
	return c
}

// Operation 是要對記憶進行的動作。
type Operation int

const (
	Read  Operation = iota
	Write           // 保存到任何位置，包含匯入、摘要與索引
	Sync            // 離開這台設備，例如 Git 提交
)

// Resource 描述要存取的內容，只含中繼資料。
type Resource struct {
	Path  string   // 相對於記憶庫的位置
	Scope []string // 條目的適用範圍

	Origins []Context  // 內容取自其他對話或平台來源時，原本的存取情境
	From    []Resource // 摘要、索引或通知所依據的內容，衍生結果不得比它們更寬
}

// LocalState 作為 Path 時表示內容留在本機狀態目錄 .munin/，不屬於記憶庫。
const LocalState = ".munin"

// Restricted 表示授權不允許這次存取。訊息不含對象識別，可寫入日誌與通知。
type Restricted struct{ Reason string }

func (e *Restricted) Error() string { return "受限：" + e.Reason }

// Access 是一次操作的有效授權。每次操作重新取得，不跨操作保留。
type Access struct {
	Level       Level
	Gaps        []string // 平台未能提供的資訊與因此採取的處理
	context     Context
	settings    AccessSettings
	runtimeRoot string
	dataRoot    string
	config      map[string]json.RawMessage // 授權、記憶庫位置與專案的對照都取自這一份
	here        *Project                   // 工作目錄的辨識結果，沒有辨識時為 nil
	declined    bool                       // 宣告的專案與採用的不同
	cited       *cited                     // 來源的限制，見 sourceLimits
	unkept      error                      // 記不下工作目錄的原因，讀取來源的命令因此停止
}

// OpenAccess 依目前設定核對存取情境。
func OpenAccess(runtimeRoot string, c Context) (_ *Access, err error) {
	defer conceal(runtimeRoot, &err) // 辨識專案時會讀取概覽
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return nil, err
	}
	return openAccess(runtimeRoot, config, c)
}

// accessKeys 是授權所依據的設定。
var accessKeys = []string{keyDataRoot, keyMemoryEnabled, keyProjectLocations, keyAccessLimits, keyAccessPeriods, keyEphemeralAccess, keyEphemeralDirs}

var errAccessChanged = &Restricted{"接入的記憶庫或授權設定已改變，請重新執行"}

// CheckUnchanged 核對授權所依據的設定仍與取得時相同，無法確認時也視為已改變。沿用同一份授權，又使用其他模組自行讀取的狀態時，提供結果以前先呼叫。
func (a *Access) CheckUnchanged() error {
	config, _, err := loadConfig(a.runtimeRoot)
	if err != nil {
		config = nil
	}
	return a.checkSame(config)
}

// checkSame 核對 config 中授權所依據的設定與取得授權時相同。改寫設定的程式在鎖內以剛讀到的 config 呼叫。
func (a *Access) checkSame(config map[string]json.RawMessage) error {
	if config == nil || !sameKeys(a.config, config, accessKeys...) {
		return errAccessChanged
	}
	return nil
}

// openAccess 的授權與記憶庫位置取自同一份 config，不會混用前後兩個版本。
func openAccess(runtimeRoot string, config map[string]json.RawMessage, c Context) (*Access, error) {
	settings, err := decodeAccessSettings(config)
	if err != nil {
		return nil, err
	}
	var dataRoot string
	if err := decodeKey(config, keyDataRoot, &dataRoot); err != nil {
		return nil, err
	}
	a := &Access{settings: settings, runtimeRoot: runtimeRoot, dataRoot: dataRoot, config: config, cited: &cited{}}
	c.Project = foldTag(c.Project) // 宣告的寫法在核定時統一，其他地方不再讀取宣告
	declared := c.Project
	c.Project, c.owners = a.projectOf(c)
	a.declined = declared != "" && foldTag(declared) != foldTag(c.Project)
	a.context = c
	a.markPlace(c.Dir, a.here)
	a.Level = a.contextLevel(c, settings.Ephemeral)
	ephemeral, known, unidentified := a.isEphemeral(c), false, false
	// 啟動者的對話也要記錄，否則改填識別後，實際對話遺失標識就會恢復授權。
	for _, chat := range c.chain() {
		_, recorded := a.recordedLevel(chat.Conversation)
		known = known || recorded
		unidentified = unidentified || chat.Conversation == ""
		if chat.Conversation == "" || !recorded && !ephemeral {
			continue
		}
		if err := a.recordChat(chat.Conversation, a.contextLevel(chat, settings.Ephemeral)); err != nil {
			return nil, fmt.Errorf("無法記錄隨拋對話，稍後匯入將無從辨識，已停止存取：%w", err)
		}
	}
	switch {
	case ephemeral && unidentified:
		a.Gaps = append(a.Gaps, "平台未提供對話識別，無法記錄這個隨拋聊天，稍後匯入只能依工作目錄辨識")
	case !ephemeral && !known && strings.TrimSpace(c.Ephemeral) == "":
		a.Gaps = append(a.Gaps, "環境未提供隨拋標識，無法確認是否為隨拋聊天，依一般對話處理")
	}
	// 只說出確實存在、而且真的帶來限制的原因：每一種原因只看屬於它的專案有沒有限制。確認歸屬後這裡成為實際的登記，
	// 先前的登記、Git 紀錄與名稱帶來的限制就不再適用；連結的登記仍然適用。
	if c.Project != "" && len(c.owners) > 0 && a.here != nil {
		const confirm = "確定這裡是哪個專案時，在這裡執行 munin project-update --project <專案識別> 確認一次即可解除；被那個專案的限制擋住而無法執行時，由使用者先以 munin memory-access 放寬它，確認後再恢復"
		limited := func(ids []string) bool {
			return slices.ContainsFunc(ids, func(id string) bool { return a.scopeLevel([]string{scopeProject + id}) < ReadWrite })
		}
		if limited(a.here.alsoLinked) {
			a.Gaps = append(a.Gaps, "另一個專案登記的路徑現在是連到這個工作目錄的連結，已一併套用它的限制。要解除請移除那個連結，或由使用者調整那個專案的授權")
		}
		if limited(a.here.alsoPrevious) {
			a.Gaps = append(a.Gaps, "這個位置先前登記為另一個專案，而現在的 Git 紀錄與它不同，無法排除仍有它的內容，已一併套用它的限制。"+confirm)
		}
		if limited(a.here.alsoGit) {
			a.Gaps = append(a.Gaps, "這個工作目錄的 Git 紀錄也與另一個已登記的專案相連，無法排除是它，已一併套用它的限制。"+confirm)
		}
		if limited(a.here.alsoNamed) {
			a.Gaps = append(a.Gaps, "另一個已登記的專案與這個資料夾同名，而且沒有可比對的 Git 紀錄，無法排除是它，已一併套用它的限制。"+confirm)
		}
	}
	if c.unconnected() {
		a.Gaps = append(a.Gaps, "這個 AI 帳號或啟動它的 AI 帳號尚未接入，不能讀寫共同記憶")
	}
	for _, d := range c.dimensions() {
		switch {
		case d.id != "" || a.limitIn(c, d) == ReadWrite:
		case d.kind == "project" && len(c.owners) > 0:
			a.Gaps = append(a.Gaps, "工作目錄歸屬不明，"+maybeRestricted+"，已套用可能的專案中最嚴的限制")
		default:
			a.Gaps = append(a.Gaps, "無法辨識"+d.name+"，已套用這類限制中最嚴的一項")
		}
	}
	return a, nil
}

// projectOf 決定對話所屬的專案。工作目錄屬於已登記的專案時以它為準，否則宣告其他專案或 none 就能避開限制。
// 歸屬不明或無法辨識時為空字串，不以宣告代替使用者的決定。歸屬不明時另外回傳可能的專案，套用其中最嚴的限制，
// 與從其他目錄指定同一位置的結果相同，見 checkProject。無法辨識時套用所有專案中最嚴的限制。
// 確定不屬於任何已登記的專案，或沒有記憶庫、沒有工作目錄而無從辨識時，宣告才生效。
func (a *Access) projectOf(c Context) (id string, owners [][]string) {
	if a.dataRoot == "" || c.Dir == "" {
		return c.Project, nil
	}
	if info, err := os.Stat(a.dataRoot); err != nil || !info.IsDir() || !filepath.IsAbs(a.dataRoot) {
		return "", nil
	}
	p, err := identifyIn(a.config, a.dataRoot, c.Dir)
	if err != nil {
		return "", nil
	}
	a.here = p
	if p.ID == "" && len(p.Candidates) > 0 {
		return "", p.owners
	}
	if p.ID != "" && len(p.also) > 0 {
		return p.ID, place{project: p.ID, also: strings.Join(p.also, "\n")}.in(c).owners
	}
	return cmp.Or(p.ID, c.Project), nil
}

const (
	maybeRestricted = "它可能屬於授權受限的專案"
	decideOwner     = "。須由使用者本人以 munin memory-access 調整授權，再以 munin project-update 加上 --project 或 --new 決定歸屬，之後可恢復限制"
)

// nextStep 說明對話因專案無法確定而被拒時的下一步，其他原因時為空字串。只有固定文字，不含候選、識別或路徑。
func (a *Access) nextStep(need Level) string {
	project := dimension{kind: "project"}
	switch {
	case a.context.Project != "" || a.limitIn(a.context, project) >= need:
		return ""
	case len(a.context.owners) > 0:
		return "。工作目錄歸屬不明，" + maybeRestricted + decideOwner
	}
	return "。無法辨識這次對話的專案。請改從專案的目錄執行，確定不屬於任何專案時加上 --project none。" +
		"要查明或決定一個目錄的歸屬，從其他目錄執行 munin project-show 或 project-update，以 --dir 指定它。" +
		"所有目錄都無法辨識時，請使用者檢查記憶庫 project-overviews 內檔案的讀取權限"
}

// ProjectNote 說明實際採用的專案，以對話的專案為寫入或查詢對象的命令都要顯示。
// 不能讀取記憶的對話得到固定文字，不透露識別，也不透露宣告的是否正確。
func (a *Access) ProjectNote() string {
	if a.Check(Read, Resource{}) != nil {
		return "專案：這次對話不能讀取記憶，不顯示。已登記或歸屬不明的工作目錄以辨識的結果為準，不採用宣告的專案"
	}
	name := cmp.Or(map[string]string{"": "未指定或無法辨識", None: "無"}[a.context.Project], a.context.Project)
	if a.declined {
		name += "。宣告的專案沒有採用，這裡的結果不屬於它。" + otherProject
	}
	return "專案：" + name
}

const otherProject = "請到該專案的目錄執行，或從不屬於任何已登記專案的目錄以 --project 指定"

type dimension struct{ kind, name, id string }

func (c Context) dimensions() []dimension {
	if c.Account == Unconnected {
		c.Account = ""
	}
	return []dimension{
		{"ai", " AI", c.AI}, {"account", "帳號", c.Account},
		{"project", "專案", c.Project}, {"environment", "環境", c.Environment},
	}
}

// chain 回傳 c 與啟動它的各平台對話，後者沿用 c 的專案、工作目錄與隨拋標識。
func (c Context) chain() []Context {
	chats := []Context{c}
	for _, via := range c.Via {
		via.Project, via.owners, via.Dir, via.Ephemeral = c.Project, c.owners, c.Dir, c.Ephemeral
		chats = append(chats, via)
	}
	return chats
}

// contextLevel 計算對話或來源的等級。unrecorded 用於辨識為隨拋但沒有紀錄的對話。
func (a *Access) contextLevel(c Context, unrecorded Level) Level {
	level := ReadWrite
	for _, via := range c.chain()[1:] {
		level = min(level, a.contextLevel(via, unrecorded))
	}
	for _, d := range c.dimensions() {
		level = min(level, a.limitIn(c, d))
	}
	recorded, found := a.recordedLevel(c.Conversation)
	if found {
		return min(level, recorded, a.settings.Ephemeral)
	}
	if a.isEphemeral(c) {
		return min(level, unrecorded, a.settings.Ephemeral)
	}
	return level
}

// pastLimits 是 r 的來源與範圍受限過的期間，path 是來源的檔案。以每段期間的對象當作唯一的限制，用與目前的限制相同的規則核對，
// 因此無法辨識或歸屬不明時同樣從嚴。位置先前屬於那個對象時也適用，見 keepPeriods。
func (a *Access) pastLimits(r Resource, path string) (periods []LimitPeriod) {
	for i, p := range a.settings.allPeriods() {
		if p.then().scopeLevel(r.Scope) < ReadWrite || slices.ContainsFunc(r.Origins, func(c Context) bool { return a.limitedThen(i, p, c) }) {
			periods = append(periods, p)
		} else if applies, until := a.accountThen(p, path); applies {
			if !until.IsZero() && (p.To.IsZero() || until.Before(p.To)) {
				p.To = until
			}
			periods = append(periods, p)
		}
	}
	return periods
}

// limitedAt 在 places 加上 dir 認定屬於的受限對象，已記下的不重複。只看認定的證據，
// 因目錄不存在等無法辨識而從嚴的不算，否則暫時的狀況會讓不相關的位置一直受限。
func (a *Access) limitedAt(dir string, at place, places map[string][]string) {
	if !filepath.IsAbs(dir) {
		return
	}
	for i, p := range a.settings.allPeriods() {
		kind, id := splitTag(p.Target)
		if !slices.Contains(a.settings.Seen[p.key()], dir) &&
			(p.Target == targetEphemeralDir && (contains(foldedPath(p.Places[0].Root), foldedPath(dir)) || within(p.Places[0].Root, dir)) ||
				kind == "project" && (slices.Contains(strings.Split(foldTag(at.known), "\n"), id) || slices.Contains(strings.Fields(at.past), strconv.Itoa(i)))) {
			places[p.key()] = append(places[p.key()], dir)
		}
	}
}

// markPlace 記下 dir 認定屬於的受限對象，p 是在那裡辨識的專案，沒有辨識時為 nil。設定的鎖由這個行程持有時不寫入，取得它的命令已先核定過。
func (a *Access) markPlace(dir string, p *Project) {
	if _, held := lockedConfigs.Load(filepath.Clean(a.runtimeRoot)); held || len(a.settings.Limits)+len(a.settings.Periods)+len(a.settings.EphemeralDirs) == 0 {
		return
	}
	var at place
	if p != nil {
		at = place{known: p.known(), past: a.formerly(dir)}
	}
	places := map[string][]string{}
	a.limitedAt(dir, at, places)
	if len(places) == 0 {
		return
	}
	// 其他程序正在改寫設定時等待，因為歸屬的依據之後可能改變，不一定還有命令能補記。
	// 等不到，或平台的沙箱不能寫入時，不影響這次的授權，因此不停止，只有讀取來源的命令停止，見 newImportScan。
	if err := UpdateConfig(a.runtimeRoot, rememberPlaces(places)); err != nil {
		a.unkept = err
		a.Gaps = append(a.Gaps, "無法記下這個工作目錄屬於受限的對象，之後它若不再認得，稍後匯入可能無從辨識")
	}
}

// then 是只有 p 的對象受限時的授權。
func (p LimitPeriod) then() *Access {
	return &Access{settings: AccessSettings{Limits: map[string]Level{p.Target: ReadOnly}}}
}

// accountThen 表示 path 位於先前屬於這個帳號的位置，until 是到何時為止，見 location.Until。接入紀錄還在、標記已移除的設定目錄也算。
func (a *Access) accountThen(p LimitPeriod, path string) (applies bool, until time.Time) {
	if kind, _ := splitTag(p.Target); kind != "account" {
		return false, until
	}
	var accounts map[string]string
	_ = decodeKey(a.config, keyConnectedAccounts, &accounts) // 內容無效時沒有任何帳號算接入，由帳號不明的規則從嚴
	for folder, id := range accounts {
		if canonicalTag("account:"+id) == canonicalTag(p.Target) && contains(folder, path) {
			return true, until
		}
	}
	for _, at := range p.Places {
		if contains(at.Root, path) && (!applies || at.Until.IsZero() || !until.IsZero() && at.Until.After(until)) {
			applies, until = true, at.Until
		}
	}
	return applies, until
}

// limitedThen 表示第 i 段期間 p 適用於對話 c。隨拋目錄的期間用於沒有紀錄的對話，有紀錄的依紀錄的等級，另外受隨拋聊天的等級限制。
func (a *Access) limitedThen(i int, p LimitPeriod, c Context) bool {
	_, recorded := a.recordedLevel(c.Conversation)
	seen := slices.Contains(a.settings.Seen[p.key()], c.Dir)
	switch p.Target {
	case targetEphemeral:
		return recorded
	case targetEphemeralDir:
		// 其中的目錄之後搬走、在原處留下連結時，實際的位置已不在裡面，因此也看記下來的路徑。
		dir := p.Places[0].Root
		then := Access{settings: AccessSettings{EphemeralDirs: []string{dir}}}
		return !recorded && (seen || then.isEphemeral(c) || within(dir, c.Dir))
	}
	then := p.then()
	return seen || slices.Contains(strings.Fields(c.past), strconv.Itoa(i)) ||
		slices.ContainsFunc(c.dimensions(), func(d dimension) bool { return then.limitIn(c, d) < ReadWrite })
}

// within 只比較路徑的文字，不解析連結。
func within(parent, child string) bool {
	rel, err := filepath.Rel(strings.ToLower(parent), strings.ToLower(child))
	return err == nil && filepath.IsLocal(rel)
}

// limitIn 是 c 的一類識別適用的等級。
func (a *Access) limitIn(c Context, d dimension) Level {
	if d.kind != "project" || len(c.owners) == 0 {
		return a.settings.limitOf(splitTag(d.kind + ":" + d.id))
	}
	return a.strictest(c.owners)
}

// strictest 是幾個可能的範圍中最嚴的等級。
func (a *Access) strictest(owners [][]string) Level {
	level := ReadWrite
	for _, owner := range owners {
		level = min(level, a.scopeLevel(owner))
	}
	return level
}

// isEphemeral 只看環境標識與工作目錄，不看對話內容。無法判讀時從嚴。
func (a *Access) isEphemeral(c Context) bool {
	marker := strings.ToLower(strings.TrimSpace(c.Ephemeral))
	if marker != "" && marker != "0" && marker != "false" {
		return true
	}
	if len(a.settings.EphemeralDirs) == 0 {
		return false
	}
	if !filepath.IsAbs(c.Dir) {
		return marker == ""
	}
	return slices.ContainsFunc(a.settings.EphemeralDirs, func(dir string) bool {
		return contains(foldedPath(dir), foldedPath(c.Dir))
	})
}

// chatFile 是隨拋對話在某等級下的紀錄。只建立空檔、不改寫，並行的對話不會互相覆蓋。
// shortcut: 紀錄不會自動清除，每個隨拋對話一個空檔，數量造成負擔時再依平台保留期限清理。
func (a *Access) chatFile(conversation string, level Level) string {
	return filepath.Join(a.runtimeRoot, "ephemeral-chats", chatHash(conversation)+"."+level.String())
}

// recordChat 記下對話實際生效的等級，已包含帳號、專案等限制。
func (a *Access) recordChat(conversation string, level Level) error {
	path := a.chatFile(conversation, level)
	if _, found, err := readState(path, os.Stat); found { // 不經由失效的連結建立檔案
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}

// recordedLevel 回傳對話曾經歷的最嚴等級。無法確認時視為隔離。
func (a *Access) recordedLevel(conversation string) (level Level, found bool) {
	if conversation == "" {
		return ReadWrite, false
	}
	return a.recordedAs(chatHash(conversation))
}

// chatLevel 是只知道對話識別的摘要時，隨拋紀錄允許的等級。
func (a *Access) chatLevel(hash string) Level {
	level, found := a.recordedAs(hash)
	if !found {
		return ReadWrite
	}
	return min(level, a.settings.Ephemeral)
}

func (a *Access) recordedAs(hash string) (level Level, found bool) {
	dir := filepath.Join(a.runtimeRoot, "ephemeral-chats")
	if _, found, err := readState(dir, os.Stat); err != nil { // 目錄是失效的連結時，其中的每一筆看起來都不存在
		return Isolated, true
	} else if !found {
		return ReadWrite, false
	}
	for level := Isolated; level <= ReadWrite; level++ {
		if _, found, err := readState(filepath.Join(dir, hash+"."+level.String()), os.Stat); err != nil {
			return Isolated, true
		} else if found {
			return level, true
		}
	}
	return ReadWrite, false
}

// Check 是讀取、寫入、匯入、維護與同步共用的範圍檢查，不允許時回傳 *Restricted。
func (a *Access) Check(op Operation, r Resource) error {
	need := ReadWrite
	if op == Read {
		need = ReadOnly
	}
	if a.context.unconnected() && r.Path != LocalState && r.Path != settingsFile {
		return &Restricted{"這個 AI 帳號或啟動它的 AI 帳號尚未接入 Munin，須由使用者本人接入"}
	}
	if a.Level < need {
		return &Restricted{"目前對話的授權不允許這項操作" + a.nextStep(need)}
	}
	// 同步只搬移已核准的內容，唯讀專案的既有內容仍可同步。
	scopeNeed := need
	if op == Sync {
		scopeNeed = ReadOnly
	}
	if a.scopeLevel(r.Scope) < scopeNeed {
		return &Restricted{"內容所屬範圍的授權不允許這項操作"}
	}
	if err := a.checkPath(op, r.Path); err != nil {
		return err
	}
	if op != Read && !a.storedLocally(r.Path) && slices.ContainsFunc(r.From, a.isLocal) {
		return &Restricted{"本機限定內容的衍生資料只能留在 private/ 或本機狀態"}
	}
	return a.checkSources(need, r)
}

// checkSources 逐層核對來源對話與衍生依據。
func (a *Access) checkSources(need Level, r Resource) error {
	for _, origin := range r.Origins {
		if a.contextLevel(origin, ReadOnly) < need {
			return &Restricted{"內容來源的授權不允許這項操作"}
		}
	}
	for _, source := range r.From {
		// 衍生內容保留來源的所有限定，來源範圍的限制因此已由 Check 核對。
		if !narrower(r.Scope, source.Scope) {
			return &Restricted{"衍生內容的適用範圍不能大於來源"}
		}
		if err := a.checkPath(Read, source.Path); err != nil {
			return err
		}
		if err := a.checkSources(need, source); err != nil {
			return err
		}
	}
	return nil
}

// scopeLevel 讓限制同時作用於標有該對象的內容，從其他對話也不能繞過。
func (a *Access) scopeLevel(scope []string) Level {
	level := ReadWrite
	for _, tag := range scope {
		level = min(level, a.settings.limitOf(splitTag(tag)))
	}
	return level
}

// narrower 確認 derived 保留了來源的所有限定。scope 須全部符合才適用，標籤越多範圍越小。
func narrower(derived, source []string) bool {
	return !slices.ContainsFunc(source, func(tag string) bool {
		kind, id := splitTag(tag)
		return kind != "global" && !slices.ContainsFunc(derived, func(t string) bool {
			k, v := splitTag(t)
			return k == kind && v == id
		})
	})
}

// elsewhere 代替不能告知的檔案位置。
const elsewhere = "另一個檔案（這次對話無權得知）"

// tell 決定缺口與錯誤訊息能不能提到一個內容有問題的檔案，以及說到哪一層，讀取與寫入都以此為準。
// known 是內容已知的範圍與來源，範圍不知道時由位置決定。不能確認適用這次對話時 ok 為 false。
func (a *Access) tell(name string, known Entry, domains []string) (place string, ok bool) {
	scope := known.Scope
	fits := match(scope, a.context, domains)
	// 專案不明時，專案限定的內容可能屬於任何專案，與不適用相同。範圍的種類不認得時仍說出可以說的位置。
	if !a.sees(StoredEntry{known, filepath.FromSlash(name)}) || fits == matchNo ||
		fits == matchHidden && !unrecognized(scope) {
		return elsewhere, false
	}
	return a.settings.place(name), true
}

// offers 表示可以對這次對話，或 contexts 中的任一情境，說出一筆既有內容的標題與識別。
// 設有隔離對象時還須適用其中一個情境，因為寫錯的範圍可能只是看起來屬於別的對象。目前專案不明時當成不屬於任何專案。
func (a *Access) offers(e StoredEntry, contexts ...Context) bool {
	return a.sees(e) && (!a.settings.isolates() ||
		slices.ContainsFunc(append(contexts, a.viewer()), func(c Context) bool {
			c.Project = cmp.Or(c.Project, None)
			return match(e.Scope, c, nil) >= matchUnknown
		}))
}

// listed 是遺忘、復原與徹底刪除輸出的條目，須已確認可以提供給這次對話。讀取不提供範圍無法辨識的內容，這裡也不顯示。
func (a *Access) listed(e StoredEntry) StoredEntry {
	shown := a.settings.shown(e)
	if *shown.verdict == "" && unrecognized(e.Scope) {
		*shown.verdict = "因適用範圍無法辨識而未提供"
	}
	return shown
}

// place 在設有任何隔離對象時只留下固定的分類，因為其他目錄與檔案的名稱可能透露隔離對象。
func (s AccessSettings) place(name string) string {
	if !s.isolates() {
		return name
	}
	parts := strings.Split(strings.ToLower(filepath.ToSlash(name)), "/")
	known := 0
	for known < len(parts) && slices.Contains(categories, parts[known]) {
		known++
	}
	if known == 0 {
		return "記憶庫的其他位置"
	}
	return strings.Join(parts[:known], "/")
}

func (s AccessSettings) isolates() bool {
	return slices.ContainsFunc(limitKinds, func(kind string) bool { return s.limitOf(kind, "") == Isolated })
}

// categories 是記憶庫固定的目錄與檔案名稱，見 locate。
var categories = []string{"private", "memory.md", "user.md", "preferences.md", "rules.md", "preferences", "decisions",
	"lessons", "red", "orange", "yellow", "project-overviews", "daily", "history", "archive"}

// known 是已確認可讀的檔案位置。名稱含隔離專案的識別時仍只說分類。
func (s AccessSettings) known(name string) string {
	if classify(name) == classExcluded { // 名稱是對話識別的雜湊，不讓任何對話由它推知其他對話
		return exclusionFolder
	}
	if s.names(name) {
		return s.place(name)
	}
	return name
}

// entered 是使用者輸入、整個值就是路徑的文字。組成訊息時先經過這裡，conceal 就不必由標點猜測它在哪裡結束。
func (s AccessSettings) entered(path string) string {
	if s.names(path) {
		return "記憶庫以外的位置"
	}
	return path
}

// names 表示文字含隔離專案的識別，不論夾了什麼字元或用什麼寫法。識別已知，因此只看 16 位的部分，
// 前面的 project:、p 與橫線不在或被隔開時也算，與只憑格式辨識的 identity 不同。
func (s AccessSettings) names(text string) bool { return len(s.named(text)) > 0 }

// named 列出文字含有哪些隔離專案的識別。文字原本就可能含其中一個，要知道有沒有多出來時須逐一比較，不能只用 names。
func (s AccessSettings) named(text string) (found []string) {
	folded := ""
	for target, level := range s.Limits {
		kind, id := splitTag(target)
		if level != Isolated || kind != "project" {
			continue
		}
		if strings.Contains(strings.ToLower(text), id) {
			found = append(found, id)
			continue
		}
		if formalProject.MatchString(id) {
			rule, ok := projectSpellings.Load(id)
			if !ok {
				rule, _ = projectSpellings.LoadOrStore(id, regexp.MustCompile(spell(skip, id[len("p-"):])))
			}
			if folded = cmp.Or(folded, foldComment(text)); rule.(*regexp.Regexp).MatchString(folded) {
				found = append(found, id)
			}
		}
	}
	return found
}

var (
	formalProject    = regexp.MustCompile(`^p-[0-9a-f]{16}$`)
	projectSpellings sync.Map // 隔離專案的識別對應到比對各種寫法的樣式
)

// hiddenID 代替不能說出來的條目識別。它不能用在命令中，因此使用者須開啟檔案處理。
const hiddenID = "（識別未顯示）"

// id 是輸出中的條目識別。使用者可以手寫任何文字，因此含隔離專案的識別時不顯示。與 place、known 相同，須在組成訊息以前套用。
func (s AccessSettings) id(id string) string {
	if s.names(id) {
		return hiddenID
	}
	return id
}

// tags 是輸出中的適用範圍，寫法不認得時仍可能含隔離專案的識別。
func (s AccessSettings) tags(scope []string) []string {
	if !slices.ContainsFunc(scope, s.names) {
		return scope
	}
	shown := slices.Clone(scope)
	for i, tag := range shown {
		if s.names(tag) {
			shown[i] = "（範圍未顯示）"
		}
	}
	return shown
}

// withheld 是原始條目不能提供的原因，判定見 StoredEntry.Withheld，其中的識別換成可以顯示的。
func (s AccessSettings) withheld(e StoredEntry) string {
	reason := e.Withheld()
	if rest, ok := strings.CutPrefix(reason, "條目 "+e.ID+" "); ok {
		return "條目 " + s.id(e.ID) + " " + rest
	}
	return reason
}

// Barred 是不能輸出這筆內容的原因，可以輸出時為空字串。顯示用的條目沿用換掉識別與位置以前的判定。
func (e StoredEntry) Barred() string {
	if e.verdict != nil {
		return *e.verdict
	}
	return e.Withheld()
}

// shown 是供顯示的條目，須已確認可以提供給這次對話。能不能輸出在換掉識別與位置以前判定，由 Barred 取得。
func (s AccessSettings) shown(e StoredEntry) StoredEntry {
	shown := e
	if e.verdict == nil {
		reason := s.withheld(e)
		shown.verdict = &reason
	}
	shown.Path, shown.ID, shown.Scope = s.known(e.Path), s.id(e.ID), s.tags(e.Scope)
	return shown
}

// strictSettings 供沒有授權檢查的命令決定能否說出位置。設定無效時當成設有隔離對象，不因此停止。
func strictSettings(config map[string]json.RawMessage) AccessSettings {
	settings, err := decodeAccessSettings(config)
	if err != nil {
		return AccessSettings{Limits: map[string]Level{"project:": Isolated}}
	}
	return settings
}

// file 與 place 相同，但 path 是完整路徑，可以說出檔案時照原樣回傳。專案命令只辨識歸屬，沒有對話的授權可以核對。
func (s AccessSettings) file(dataRoot, path string) string {
	name, err := filepath.Rel(dataRoot, path)
	if err != nil || !s.isolates() {
		return path
	}
	return s.place(filepath.ToSlash(name))
}

// fileError 是訊息提到檔案、但還沒決定能不能說出來的錯誤。path 是訊息中的寫法，conceal 由此得知路徑在哪裡結束。
type fileError struct{ path, text string }

func (e *fileError) Error() string { return e.text }

// concealed 只換掉訊息，原因仍可用 errors.Is 與 errors.As 判斷。
type concealed struct {
	text string
	error
}

func (e *concealed) Error() string { return e.text }
func (e *concealed) Unwrap() error { return e.error }

// conceal 是錯誤離開本模組之前的出口，會碰到記憶庫檔案的公開函式都以 defer 呼叫。
// fileError 的位置與完整路徑（包含作業系統回傳的）都還沒有決定能不能說出來，在這裡統一改為 place 的結果。
// 不是路徑的文字分不出來源：單獨的專案識別會照常顯示，因為使用者這次可能輸入了它。
// 因此訊息不可引用檔案的內容，例如自訂欄名、欄位的值與標題，須由產生訊息的地方負責。
func conceal(runtimeRoot string, err *error) {
	if *err == nil {
		return
	}
	config, failed := readConfig(runtimeRoot)
	settings := strictSettings(config)
	var dataRoot string
	if failed != nil || !settings.isolates() || decodeKey(config, keyDataRoot, &dataRoot) != nil || dataRoot == "" {
		return
	}
	before := (*err).Error()
	text := settings.conceal(dataRoot, before, pathsIn(*err))
	if text == before {
		return
	}
	var question *NeedsConfirmation
	if errors.As(*err, &question) { // 呼叫端直接使用 Question
		*err = &NeedsConfirmation{text}
		return
	}
	*err = &concealed{text, *err}
}

func (s AccessSettings) conceal(dataRoot, text string, paths []string) string {
	slices.SortFunc(paths, func(a, b string) int { return len(b) - len(a) }) // 較長的先換，不會留下後半段
	roots := []string{dataRoot, realPath(dataRoot)}
	for _, path := range paths {
		inside := slices.IndexFunc(roots, func(root string) bool { return strings.HasPrefix(path, root+string(filepath.Separator)) }) // 不解析連結
		switch {
		case !filepath.IsAbs(path):
			text = strings.ReplaceAll(text, path, s.place(path))
		case inside >= 0:
			text = strings.ReplaceAll(text, path, s.file(roots[inside], path))
		default: // 使用者的連結指向記憶庫以外
			text = strings.ReplaceAll(text, path, s.entered(path))
		}
	}
	// 沒有以 fileError 標明的路徑看不出在哪裡結束，因此到行尾都不顯示。
	for _, root := range roots {
		root += string(filepath.Separator)
		for from := strings.Index(text, root); from >= 0; from = strings.Index(text, root) {
			end := strings.IndexByte(text[from:], '\n')
			if end < 0 {
				end = len(text) - from
			}
			text = text[:from] + "記憶庫內的檔案" + text[from+end:]
		}
	}
	return s.hideNamed(text)
}

var (
	pathLike  = regexp.MustCompile(`(?i)[/\\]|\.md\b`)
	endsInHex = regexp.MustCompile(`[0-9a-f][^a-z0-9]*$`)
)

// hideNamed 換掉其餘路徑中含隔離專案識別的部分。單獨的識別當成這次的參數，照常顯示，見 conceal。
func (s AccessSettings) hideNamed(text string) string {
	var shown strings.Builder
	last := 0
	for _, path := range s.namedPaths(text) {
		shown.WriteString(text[last:path[0]])
		shown.WriteString("記憶庫內的檔案")
		last = path[1]
	}
	shown.WriteString(text[last:])
	return shown.String()
}

// namedPaths 是 hideNamed 換掉的範圍，依序且不重疊。名稱可以含空白、括號與標點，因此同一句有像路徑的文字，
// 或同一行前面已經出現過時，都當成路徑的一部分。識別本身也可以含這些字元，因此先找出識別，切開時不切斷它。
func (s AccessSettings) namedPaths(text string) (found [][2]int) {
	inID := make([]bool, len(text))
	for target, level := range s.Limits {
		kind, id := splitTag(target)
		if level != Isolated || kind != "project" || id == "" {
			continue
		}
		rule := regexp.MustCompile(`(?i)` + regexp.QuoteMeta(id))
		for from, at := 0, rule.FindStringIndex(text); at != nil; at = rule.FindStringIndex(text[from:]) {
			for i := range at[1] - at[0] {
				inID[from+at[0]+i] = true
			}
			_, size := utf8.DecodeRuneInString(text[from+at[0]:])
			from += at[0] + size // 出現的位置可能重疊
		}
	}
	split := func(in [2]int, marks string) (parts [][2]int) {
		from := in[0]
		for i, c := range text[in[0]:in[1]] {
			if at := in[0] + i; !inID[at] && strings.ContainsRune(marks, c) {
				parts = append(parts, [2]int{from, at})
				from = at + utf8.RuneLen(c)
			}
		}
		return append(parts, [2]int{from, in[1]})
	}
	like := func(in [2]int) bool { return pathLike.MatchString(text[in[0]:in[1]]) }
	named := func(in [2]int) bool { return slices.Contains(inID[in[0]:in[1]], true) || s.names(text[in[0]:in[1]]) }
	if level, ok := s.Limits["project:"]; ok && level == Isolated { // 不知道是哪些專案，見 strictSettings
		named = func(in [2]int) bool {
			return anyProject.MatchString(strings.ToLower(text[in[0]:in[1]])) || like(in)
		}
	}
	for _, line := range split([2]int{0, len(text)}, "\n") {
		inPath := false
		for _, sentence := range split(line, "：、；，。") {
			if inPath = inPath || like(sentence); !inPath {
				continue
			}
			for _, part := range split(sentence, "（）") {
				if !named(part) {
					continue
				}
				for _, word := range split(part, " \t\f\r") {
					if !like(word) && !named(word) {
						continue
					}
					// 前面是路徑以前的說明，照常顯示。最後一個英數字可能是識別的一位時，識別可能夾了空白而分在兩邊，一起換掉。
					if said := [2]int{part[0], word[0]}; !named(said) && !endsInHex.MatchString(foldComment(text[said[0]:said[1]])) {
						part[0] = word[0]
					}
					break
				}
				found = append(found, part)
			}
		}
	}
	return found
}

// pathsIn 列出錯誤與所有原因提到的路徑。
func pathsIn(err error) []string {
	var paths []string
	switch e := err.(type) {
	case *fileError:
		paths = append(paths, e.path)
	case *fs.PathError:
		paths = append(paths, e.Path)
	case *os.LinkError:
		paths = append(paths, e.Old, e.New)
	}
	switch e := err.(type) {
	case interface{ Unwrap() error }:
		if cause := e.Unwrap(); cause != nil {
			paths = append(paths, pathsIn(cause)...)
		}
	case interface{ Unwrap() []error }:
		for _, cause := range e.Unwrap() {
			paths = append(paths, pathsIn(cause)...)
		}
	}
	return slices.DeleteFunc(paths, func(path string) bool { return len(path) < 2 })
}

func (a *Access) checkPath(op Operation, path string) error {
	switch {
	case path == "" && op == Read, path == LocalState && op != Sync:
		return nil
	case path == LocalState:
		return &Restricted{"本機狀態不同步"}
	case path == "" || a.dataRoot == "" || !filepath.IsLocal(path):
		return &Restricted{"內容不在已接入的記憶庫內"}
	case op == Read:
		return nil
	case a.brokenLink(path):
		return &Restricted{"位置含無法解析的符號連結"}
	case namedPrivate(path) && (op == Sync || !a.storedLocally(path)):
		return &Restricted{"本機限定內容只能留在 private/，不同步"}
	case !namedPrivate(path) && !contains(a.dataRoot, filepath.Join(a.dataRoot, path)):
		return &Restricted{"位置經符號連結指向記憶庫以外"}
	case op == Sync && a.isLocal(Resource{Path: path}):
		return &Restricted{"本機限定內容不同步"}
	}
	return nil
}

// isLocal 判斷內容本身或任何依據是否為本機限定。
func (a *Access) isLocal(r Resource) bool {
	return r.Path == LocalState || namedPrivate(r.Path) ||
		r.Path != "" && contains(filepath.Join(a.dataRoot, "private"), filepath.Join(a.dataRoot, r.Path)) ||
		slices.ContainsFunc(r.From, a.isLocal)
}

// storedLocally 確認位置實際由 Git 排除。寫法須與 .gitignore 的 /private/ 完全相同，private/ 本身也不可是連結。
func (a *Access) storedLocally(path string) bool {
	private := filepath.Join(a.dataRoot, "private")
	return path == LocalState || topFolder(path) == "private" &&
		realPath(private) == filepath.Join(realPath(a.dataRoot), "private") &&
		contains(private, filepath.Join(a.dataRoot, path))
}

// brokenLink 找出目標不存在或循環的連結。realPath 無法得知它們指向何處，寫入時卻可能落在別處。
func (a *Access) brokenLink(path string) bool {
	for full := filepath.Join(a.dataRoot, path); full != filepath.Dir(full); full = filepath.Dir(full) {
		if _, err := os.Lstat(full); err == nil {
			_, err = filepath.EvalSymlinks(full)
			return err != nil
		}
	}
	return false
}

// namedPrivate 從寬認定，Windows 會忽略大小寫與結尾的點和空白。
func namedPrivate(path string) bool {
	return strings.EqualFold(strings.TrimRight(topFolder(path), ". "), "private")
}

func topFolder(path string) string {
	top, _, _ := strings.Cut(filepath.ToSlash(filepath.Clean(path)), "/")
	return top
}
