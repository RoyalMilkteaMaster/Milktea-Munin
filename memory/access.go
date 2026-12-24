package memory

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
}

// OpenAccess 依目前設定核對存取情境。
func OpenAccess(runtimeRoot string, c Context) (*Access, error) {
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return nil, err
	}
	return openAccess(runtimeRoot, config, c)
}

// accessKeys 是授權所依據的設定。
var accessKeys = []string{keyDataRoot, keyMemoryEnabled, keyProjectLocations, keyAccessLimits, keyEphemeralAccess, keyEphemeralDirs}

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
	a := &Access{settings: settings, runtimeRoot: runtimeRoot, dataRoot: dataRoot, config: config}
	declared := c.Project
	c.Project, c.owners = a.projectOf(c)
	a.declined = declared != "" && foldTag(declared) != foldTag(c.Project)
	a.context = c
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
	if c.Project != "" && len(c.owners) > 0 {
		a.Gaps = append(a.Gaps, "另一個專案登記的路徑現在是連到這個工作目錄的連結，已一併套用它的限制")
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
		"要查明或決定一個目錄的歸屬，從其他目錄執行 munin project-show 或 project-update，以 --dir 指定它"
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

// limitIn 是 c 的一類識別適用的等級。
func (a *Access) limitIn(c Context, d dimension) Level {
	if d.kind != "project" || len(c.owners) == 0 {
		return a.settings.limitOf(splitTag(d.kind + ":" + d.id))
	}
	level := ReadWrite
	for _, owner := range c.owners {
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
	if _, err := os.Stat(path); err == nil {
		return nil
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
	for level := Isolated; level <= ReadWrite; level++ {
		if _, err := os.Stat(filepath.Join(a.runtimeRoot, "ephemeral-chats", hash+"."+level.String())); err == nil {
			return level, true
		} else if !errors.Is(err, fs.ErrNotExist) {
			return Isolated, true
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
