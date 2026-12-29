package memory

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	keyProjectLocations = "project_locations"
	scopeProject        = "project:"
	sourceGitRoot       = "git-root:"
	sourceGitRemote     = "git-remote:"
)

// location 是本機路徑與專案的對照，只存在 Runtime Root。
type location struct {
	Project string `json:"project"`
	Root    string `json:"root"`
	Git     string `json:"git,omitempty"` // 各工作樹共用的 Git 目錄
	// Until 只用於 LimitPeriod.Places：這個位置到何時為止適用這段期間，零值表示與期間相同。
	Until time.Time `json:"until,omitzero"`
}

// Overview 是專案概覽條目與它所在的檔案。
type Overview struct {
	Entry
	Path string
}

// Withheld 見 StoredEntry.Withheld。只看檔名，不受記憶庫所在路徑影響。
func (o Overview) Withheld() string {
	return StoredEntry{o.Entry, filepath.Base(o.Path)}.Withheld()
}

// label 是供使用者辨識的名稱與識別，含憑證的概覽不顯示名稱。
func (o Overview) label() string {
	title := o.Title
	if o.Withheld() != "" {
		title = Hidden
	}
	return title + "（" + projectOf(o.Entry) + "）"
}

// Project 是一個路徑或工作樹的辨識結果。
type Project struct {
	ID         string // 空字串表示未登記或歸屬不明
	Name       string
	Root       string    // 目前工作樹的根目錄。以識別查詢而本機沒有位置時為空字串
	Overview   *Overview // 尚無概覽時為 nil
	Candidates []string  // ID 為空時可能相符的既有專案與原因，須由使用者決定

	next    string            // 不能就地決定歸屬時的下一步，見 Question
	owners  [][]string        // 與 Candidates 對應的適用範圍，供核對授權
	files   map[string]string // Candidates 的每一項所依據的概覽檔案，沒有時為空字串，見 hideCandidates
	pending bool              // 這裡沒有實際的登記，而以 Git 的證據相連的專案有兩個以上。匯入其中的對話須等使用者決定歸屬
	git     int               // 以 Git 的證據（根提交相同或遠端相符）與這個位置相連的專案數
	// also 的來源，供 memory-access 說明原因：連結的登記、Git 紀錄相連、資料夾同名。
	unsettled bool     // 見 identifyIn 的第四步
	maybe     []string // 歸屬不明時每一個候選的專案識別（概覽讀不出來的候選沒有識別，不在其中），供匯入核對既有索引的限制
	// 先前的直接登記是這個位置登記過的專案，而現在的 Git 紀錄已與它不同。
	// 各是哪些專案，說明時只提其中真的帶來限制的。
	alsoLinked, alsoGit, alsoNamed, alsoPrevious []string
	links                                        []location // 由這個位置往上到實際的邊界為止，路徑經過連結而通到途中任何一層的每一筆登記（findRoot 的結果）
	also                                         []string   // 另外適用限制的專案：它們登記的路徑現在是連結，指到這個目錄或它在本專案內的上層
	at                                           location   // 目前位置，尚未寫入設定
	mapped                                       bool       // ID 來自本機對照
	was                                          string     // 使用者決定歸屬以前的 ID，見 rememberLocation

	settings AccessSettings // 只供決定怎麼說出位置
	dataRoot string
}

// known 是認定與這個位置相連的專案：這裡所屬的專案、登記通到這裡的，以及 Git 紀錄相連的。
// 只有名稱相同或找不到位置的候選不算，它們與大多數資料夾都可能相符。
func (p *Project) known() string {
	ids := []string{p.ID}
	for _, l := range p.links {
		ids = append(ids, l.Project)
	}
	for _, id := range slices.Concat(p.maybe, p.also) {
		if !slices.Contains(p.alsoNamed, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return strings.Join(slices.Compact(ids), "\n")
}

// OverviewPlace 是供顯示的概覽位置，見 AccessSettings.known。
func (p *Project) OverviewPlace() string {
	if name, err := filepath.Rel(p.dataRoot, p.Overview.Path); err == nil && p.settings.names(name) {
		return p.settings.place(name)
	}
	return p.Overview.Path
}

// Note 是已辨識的位置另外要讓使用者知道的事：對話暫不匯入的原因與確認的指令。沒有時為空字串。
func (p *Project) Note() string {
	if p.ID == "" || !p.pending {
		return ""
	}
	return "這個位置另有可能的專案，工作目錄在這裡的對話暫不匯入。確定是這個專案時，在這個目錄執行 munin project-update --project <專案識別> 確認一次"
}

// ShowProject 供對話查詢目錄 dir 或識別 id 的專案，id 為空字串時以 dir 為準。
// 先核對對話，再核對目標專案，之後才說明概覽、候選或檔案，見 checkProject。
func ShowProject(runtimeRoot string, c Context, dir, id string) (p *Project, err error) {
	defer conceal(runtimeRoot, &err)
	access, err := openProjects(runtimeRoot, c, Read)
	if err != nil {
		return nil, err
	}
	defer func() { err = access.withoutPlace(err) }()
	if id != "" {
		if err := access.checkScope(Read, []string{scopeProject + id}); err != nil {
			return nil, err // 不論專案是否存在，結果都相同
		}
		p, err = findIn(access.config, access.dataRoot, id)
	} else {
		p, err = access.identify(dir)
	}
	if err == nil {
		err = access.checkProject(Read, p)
	}
	if err != nil {
		return nil, err
	}
	switch {
	case len(p.owners) == 0: // 已確定歸屬，或沒有可能的專案
	case access.strictest(p.owners) < ReadWrite:
		p.next = "這個位置可能屬於唯讀的專案，不能直接決定" + decideOwner
	case access.checkScope(Write, nil) != nil:
		p.next = "這次對話只能讀取。使用者決定後，在可以寫入的對話" + updateOwner
	}
	return p, nil
}

// openProjects 核對這次對話能否讀取或更新專案資料。被拒時還沒有辨識目標專案，也沒有建立鎖檔。
func openProjects(runtimeRoot string, c Context, op Operation) (*Access, error) {
	access, err := OpenAccess(runtimeRoot, c.outside())
	if err != nil {
		return nil, err
	}
	if err := access.Check(Read, Resource{}); err != nil {
		return nil, err
	}
	if err := access.checkScope(op, nil); err != nil {
		return nil, err
	}
	_, err = access.library()
	return access, err
}

// checkScope 在決定檔案以前核對適用範圍，實際的位置在讀寫時另外核對。
func (a *Access) checkScope(op Operation, scope []string) error {
	return a.Check(op, Resource{Path: LocalState, Scope: scope})
}

// candidate 加上一個可能的專案，text 說出 file 這份概覽的名稱或位置。
func (p *Project) candidate(text, file string) {
	if p.files == nil {
		p.files = map[string]string{}
	}
	p.Candidates, p.files[text] = append(p.Candidates, text), file
}

// hiddenCandidate 代替不能提供的概覽。相符的原因也不說，名稱相同就等於說出名稱。
const hiddenCandidate = "另一個專案，它的概覽依據授權受限的內容，不顯示名稱與識別。須由使用者本人以 munin memory-access 調整授權之後才能查看"

// hideCandidates 在說出候選以前，確認每一份概覽都可以提供，與直接查詢它時相同。
func (a *Access) hideCandidates(p *Project) {
	for i, text := range p.Candidates {
		if file := p.files[text]; file != "" && a.place(file) == unlisted {
			p.Candidates[i] = hiddenCandidate
		}
	}
}

// checkProject 核對目標專案與它的概覽。歸屬不明的位置可能屬於任何一個候選，因此每一個都須允許，
// 否則另立新專案或改指定其他專案，就能讓受限的專案脫離限制。
func (a *Access) checkProject(op Operation, p *Project) error {
	if p.ID != "" {
		if err := a.checkScope(op, []string{scopeProject + p.ID}); err != nil {
			return err
		}
	}
	if p.Overview != nil {
		if err := cmp.Or(a.checkScope(op, p.Overview.Scope), a.checkCited(op, p.Overview.Entry)); err != nil {
			return err
		}
	}
	for _, owner := range p.owners {
		if a.checkScope(op, owner) != nil {
			return &Restricted{"這個位置歸屬不明，" + maybeRestricted + decideOwner}
		}
	}
	for _, id := range p.also {
		if err := a.checkScope(op, []string{scopeProject + id}); err != nil {
			return err
		}
	}
	a.hideCandidates(p)
	return nil
}

// ownerOf 是看不到內容的概覽檔案所屬的專案。檔名不是標準位置時可能是任何專案，識別為空表示套用最嚴的限制。
func ownerOf(dataRoot, path string) []string {
	name, _ := filepath.Rel(dataRoot, path)
	if m := overviewFile.FindStringSubmatch(filepath.ToSlash(name)); m != nil {
		return []string{scopeProject + m[1]}
	}
	return []string{scopeProject}
}

// place 回傳可以對這次對話說出的檔案位置。檔案中有任何一筆不可讀，或看不出屬於誰而可能受限時，以 unlisted 代替。
func (a *Access) place(path string) string {
	data, err := readRegular(path)
	file, invalid := fileAt(a.dataRoot, path)
	doc := ParseDocument(data)
	var inside []Entry
	if err != nil || invalid != nil || !utf8.Valid(data) || doc.Broken() {
		owner := ownerOf(a.dataRoot, path)
		if owner[0] == scopeProject {
			for _, kind := range limitKinds {
				owner = append(owner, kind+":")
			}
		}
		inside = append(inside, Entry{Scope: owner})
	}
	for _, f := range file.names() {
		inside = append(inside, placeOf(f))
		for _, e := range doc.Entries() {
			inside = append(inside, judgeAt(f, e))
		}
		if hidden := doc.masked(); hidden != nil {
			inside = append(inside, maskedOwners(f, *hidden)...)
		}
	}
	if slices.ContainsFunc(inside, func(e Entry) bool { return cmp.Or(a.checkScope(Read, e.Scope), a.checkCited(Read, e)) != nil }) {
		return unlisted
	}
	return a.settings.file(a.dataRoot, path) // 可以得知的位置，仍依授權設定決定說到哪一層
}

// withoutPlace 讓讀取失敗的說明不含這次對話無權得知的檔案。
func (a *Access) withoutPlace(err error) error {
	var file *unreadableFile
	if errors.As(err, &file) {
		return file.overview(a.place(filepath.Join(a.dataRoot, filepath.FromSlash(file.name))))
	}
	var failed *fs.PathError
	if errors.As(err, &failed) && contains(a.dataRoot, failed.Path) && a.place(failed.Path) == unlisted {
		return (&unreadableFile{err: failed}).overview(unlisted)
	}
	return err
}

// IdentifyProject 判斷 dir 屬於哪個專案，不變更任何資料，不判斷存取授權，因此結果不可直接提供給對話，見 ShowProject。
// 其他模組一律由此取得專案識別。名稱與位置都由路徑衍生，拆開後就認不出憑證，因此路徑含明確的憑證時為 *SecretError。
func IdentifyProject(runtimeRoot, dir string) (_ *Project, err error) {
	defer conceal(runtimeRoot, &err)
	config, dataRoot, err := openLibrary(runtimeRoot)
	if err != nil {
		return nil, err
	}
	return identifyEntered(config, dataRoot, dir)
}

// identifyEntered 沒有對話的授權可以核對，讀取失敗時依授權設定決定位置能說到哪一層。
func identifyEntered(config map[string]json.RawMessage, dataRoot, dir string) (*Project, error) {
	p, err := enterProject(dir, func(dir string) (*Project, error) { return identifyIn(config, dataRoot, dir) })
	return p, strictSettings(config).unreadableOverview(dataRoot, err)
}

// identify 與 identifyEntered 相同。dir 就是對話的工作目錄時沿用取得授權時的結果，不再走訪一次 Git 歷史。
// 讀取失敗的說明由呼叫端以 withoutPlace 決定。
func (a *Access) identify(dir string) (*Project, error) {
	return enterProject(dir, func(dir string) (*Project, error) {
		if a.here != nil && dir == a.context.Dir {
			return a.here, nil
		}
		p, err := identifyIn(a.config, a.dataRoot, dir)
		if err == nil {
			a.markPlace(dir, p)
		}
		return p, err
	})
}

func enterProject(dir string, identify func(dir string) (*Project, error)) (*Project, error) {
	const next = "它在專案目錄的路徑中，請使用者更改目錄名稱後再執行"
	entered, err := EnteredPath("", dir, next)
	if err != nil {
		return nil, err
	}
	p, err := identify(entered)
	if err != nil {
		return nil, err
	}
	// 工作樹的主要位置由 Git 提供，不在輸入的路徑中。
	if err := explicitSecret(p.at.Git, next); err != nil {
		return nil, err
	}
	return p, nil
}

// identifyIn 不檢查路徑，直接使用時只取專案識別，不使用名稱與位置，必讀的規則才不會因目錄名稱而缺少。
func identifyIn(config map[string]json.RawMessage, dataRoot, dir string) (*Project, error) {
	locations, err := projectLocations(config)
	if err != nil {
		return nil, err
	}
	settings := strictSettings(config)
	overviews, broken, err := loadOverviews(dataRoot)
	if err != nil {
		return nil, err // 位置能不能說出來由呼叫端決定，見 identifyEntered 與 Access.withoutPlace
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return nil, err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}
	if info, err := os.Stat(dir); err != nil {
		return nil, err
	} else if !info.IsDir() {
		return nil, &fileError{dir, dir + " 不是目錄"}
	}

	s, err := findRoot(dir, locations)
	if err != nil {
		return nil, err
	}
	fileOf := func(id string) string {
		if o := overviewOf(overviews, id); o != nil {
			return o.Path
		}
		return ""
	}
	unclear := func(root string, owners []string) *Project {
		p := &Project{Root: root, at: location{Root: root}, Name: filepath.Base(root), settings: settings, dataRoot: dataRoot}
		for _, id := range owners {
			p.candidate("這個目錄同時登記給多個專案，或有多個專案登記的路徑連到這裡："+settings.id(id), fileOf(id))
			p.maybe = append(p.maybe, id)
			p.owners = append(p.owners, []string{scopeProject + id})
		}
		return p
	}
	// 一、依證據，這個位置是誰的：實際的登記、Git 紀錄、名稱與遺失專案的候選。連結的登記在這一步不是邊界，
	// 也不是這個位置先前的登記；它只表示那個專案位在連結的目標，因此有位置（見 hasLocalRoot）。
	// 得到的專案與每一個可能的專案都原樣保留，之後只會再加上限制。
	var p *Project
	switch {
	case s.root == "":
		p = identifyAt(settings, locations, overviews, broken, dataRoot, dir, location{Root: dir}, "")
	case len(s.direct) > 1:
		p = unclear(s.root, s.direct)
	case len(s.direct) == 1:
		p = identifyAt(settings, locations, overviews, broken, dataRoot, s.root, s.at, s.direct[0])
	default: // 沒有直接登記的 Git 工作樹，依 Git 紀錄辨識
		p = identifyAt(settings, locations, overviews, broken, dataRoot, s.root, s.at, "")
	}
	// 二、這是哪個專案。第一步有專案或可能的專案時以它為準。完全沒有時才以最近一層的連結登記為準，
	// 例如專案搬移後在原處留下連結；同一層有多個是歸屬不明。第一步只指出一個可能的專案、而它正是最近一層
	// 唯一的連結登記時，認定為它（搬移後資料夾名稱沒有改變）。匯入與索引的範圍跟著這一步的結果。
	git := p.git // 第二步可能改認為連結登記的專案，Git 的證據以第一步看到的為準
	sole := func(id string) bool {
		return !slices.ContainsFunc(p.owners, func(owner []string) bool { return !slices.Equal(owner, []string{scopeProject + id}) })
	}
	if p.ID == "" && len(s.nearest) == 1 && sole(s.nearest[0]) {
		at := location{Root: s.near}
		if s.near == s.root {
			at = s.at
		}
		if q := identifyAt(settings, locations, overviews, broken, dataRoot, s.near, at, s.nearest[0]); q.ID != "" {
			p = q
		}
	} else if p.ID == "" && len(p.owners) == 0 && len(s.nearest) > 1 {
		p = unclear(s.near, s.nearest)
	}
	// 三、連結的登記帶來的限制一律加上，不論它的路徑指到哪一層，也不論登記的先後。
	// 可能的專案在兩處列舉：概覽的證據（Git 紀錄、名稱、位置遺失）在 identifyAt 的 possible，連結的登記在這裡（findRoot 的結果）。
	// 兩者在這裡合併到 also 或 owners，之後只由 Access.strictest 取最嚴，不再經過提升或排除。新增證據的種類時兩處都要看。
	applies := slices.Compact(slices.Sorted(slices.Values(slices.Concat(s.direct, s.linked))))
	for _, id := range applies {
		switch {
		case id == p.ID:
		case p.ID != "":
			if !slices.Contains(p.also, id) {
				p.also = append(p.also, id)
			}
			// 直接登記在這裡、而沒有被認定的專案，是這個位置先前的登記，不是連結。
			if slices.Contains(s.linked, id) {
				p.alsoLinked = append(p.alsoLinked, id)
			}
			if slices.Contains(s.direct, id) && !slices.Contains(p.alsoPrevious, id) {
				p.alsoPrevious = append(p.alsoPrevious, id)
			}
		case !slices.ContainsFunc(p.owners, func(owner []string) bool { return slices.Equal(owner, []string{scopeProject + id}) }):
			p.candidate("另一個專案登記的路徑現在是連到這裡的連結："+settings.id(id), fileOf(id))
			p.maybe = append(p.maybe, id)
			p.owners = append(p.owners, []string{scopeProject + id})
		}
	}
	// 四、沒有實際登記的位置，以 Git 的證據相連的專案有兩個以上時（例如同一個範本的兩個專案），無法確定是哪一個：
	// 匯入其中的對話要等使用者決定歸屬。名稱、位置遺失與讀不出來的概覽是較弱的證據，只影響限制，匯入照原本的規則；
	// 例外是有專案登記的路徑連到這裡而歸屬不明（專案搬到這裡並留下連結，另有較弱的候選）：它原本的對話屬於那個專案，
	// 照原本的規則會改以全域建立索引，並允許移除既有的專案限制，因此同樣等使用者決定。
	// 兩種強證據指向不同的專案（Git 的證據認定為一個專案，而另一個專案登記的路徑連到這裡）時相同。
	conflict := p.ID != "" && !p.mapped && slices.ContainsFunc(s.linked, func(id string) bool { return id != p.ID })
	p.pending = len(s.direct) == 0 && (git >= 2 || conflict || p.ID == "" && len(p.owners) > 0 && len(s.linked) > 0)
	// 這裡有實際的登記、卻因為 Git 紀錄已不同而歸屬不明，又有另一個專案登記的路徑連過來：以實際路徑記下的對話同樣
	// 等使用者決定（照歸屬不明的規則會以全域建立索引）。經由那個連結路徑記下的對話仍歸給登記它的專案，見 placeOf。
	p.unsettled = len(s.direct) > 0 && p.ID == "" && len(p.owners) > 0 && len(s.linked) > 0
	p.links = s.links
	return p, nil
}

// identifyAt 判斷根目錄為 root、位置為 at 的專案。previous 是這個位置登記的專案，由 findRoot 的結果決定，沒有時為空字串。
func identifyAt(settings AccessSettings, locations []location, overviews []Overview, broken []string, dataRoot, root string, at location, previous string) *Project {
	p := &Project{Root: root, at: at, settings: settings, dataRoot: dataRoot}
	p.Name = filepath.Base(p.at.Root)

	if previous != "" {
		if o := overviewOf(overviews, previous); o == nil || p.agreesWith(o.Sources) {
			p.ID, p.Overview, p.mapped = previous, o, true
			return p
		}
	}

	current := p.evidence()
	// possible 是概覽中有任何一種證據與這個位置相連的每一個專案，不經過提升或排除。連結的登記由 identifyIn 的第三步加入。
	var matches, possible, git []string
	// Git 的證據分兩級。R 級：這個位置的遠端與專案紀錄的遠端相符（evidenceSame）。C 級：根提交相同而遠端沒有相符
	// （任一邊沒有遠端，或兩邊的遠端不同）。恰好一個專案是 R 級時就是它，只有 C 級的專案在這裡不是可能的專案：
	// 由同一個範本或 fork 建立的專案各有自己的遠端，不能互相擋住。沒有 R 級或有兩個以上時，C 級照原本的規則。
	// 遠端相符而根提交不同（互相矛盾）不屬於這兩級，一律照原本列為可能的專案。
	remotes := withPrefix(current, sourceGitRemote)
	var exact []string
	for _, o := range overviews {
		if id := projectOf(o.Entry); !o.afterPEM && compareEvidence(o.Sources, current) == evidenceSame && !slices.Contains(exact, id) {
			exact = append(exact, id)
		}
	}
	for _, o := range overviews {
		if o.afterPEM {
			p.candidate("檔案內有 PEM 的起始標記，不能排除標記之後是同一專案。"+maskedAdvice+"："+settings.file(dataRoot, o.Path), o.Path)
			p.owners = append(p.owners, ownerOf(dataRoot, o.Path))
			continue
		}
		id := projectOf(o.Entry)
		reason := ""
		evidence := compareEvidence(o.Sources, current)
		rootOnly := evidence == evidenceSameRoot || evidence == evidencePartial && !overlaps(withPrefix(o.Sources, sourceGitRemote), remotes)
		if len(exact) == 1 && rootOnly && id != previous {
			continue
		}
		if evidence == evidenceSameRoot && hasMovedAway(locations, id) {
			evidence = evidenceSame
		}
		switch evidence {
		case evidenceSame:
			if !slices.Contains(matches, id) {
				matches = append(matches, id)
			}
			reason = "Git 紀錄相符"
		case evidenceSameRoot:
			reason = "Git 根提交相同，但雙方都沒有遠端，可能是同一專案，也可能是由同一範本開始的另一個專案"
		case evidencePartial:
			reason = "Git 紀錄只有部分相符，可能是由它分出的另一個專案"
		case evidenceMissing:
			if strings.EqualFold(o.Title, p.Name) {
				reason = "名稱相同，但沒有可比對的 Git 紀錄"
			} else if len(current) == 0 && len(gitSources(o.Sources)) == 0 && !hasLocalRoot(locations, id) {
				reason = "沒有可比對的 Git 紀錄，且此電腦找不到它的位置"
			}
		}
		if evidence != evidenceMissing && evidence != evidenceDifferent && !slices.Contains(git, id) {
			git = append(git, id)
		}
		if id == previous {
			reason = "此位置先前屬於它，但 Git 紀錄已不同"
		}
		if reason != "" {
			switch linked := evidence == evidenceSame || evidence == evidenceSameRoot || evidence == evidencePartial; {
			case slices.Contains(matches, id):
			case id == previous:
				p.alsoPrevious = append(p.alsoPrevious, id)
			case linked:
				p.alsoGit = append(p.alsoGit, id)
			case evidence == evidenceMissing:
				p.alsoNamed = append(p.alsoNamed, id)
			}
			p.candidate(reason+"："+o.label(), o.Path)
			p.owners = append(p.owners, o.Scope)
			if !slices.Contains(possible, id) {
				possible = append(possible, id)
			}
		}
	}
	p.git = len(git)
	if len(matches) == 1 {
		p.ID, p.Overview, p.Candidates, p.owners = matches[0], overviewOf(overviews, matches[0]), nil, nil
		// 唯一相符只決定這是哪個專案。其他可能的專案（例如根提交相同的另一個專案）的限制仍然適用。
		// 讀不出來或在 PEM 起始標記之後的概覽在這裡不再列為候選，與主線相同；見 docs/access-scope.md 的已知界線。
		p.also = slices.DeleteFunc(possible, func(id string) bool { return id == p.ID || id == "" })
		slices.Sort(p.also)
		return p
	}
	p.maybe = slices.DeleteFunc(possible, func(id string) bool { return id == "" })
	for _, path := range broken {
		p.candidate("概覽無法讀取或註解無法解析，不能排除是同一專案："+settings.file(dataRoot, path), path)
		p.owners = append(p.owners, ownerOf(dataRoot, path))
	}
	return p
}

// FindProject 以識別取得概覽，並找出它在本機的位置。與 IdentifyProject 相同，不判斷存取授權。
func FindProject(runtimeRoot, id string) (_ *Project, err error) {
	defer conceal(runtimeRoot, &err)
	config, dataRoot, err := openLibrary(runtimeRoot)
	if err != nil {
		return nil, err
	}
	return findIn(config, dataRoot, id)
}

func findIn(config map[string]json.RawMessage, dataRoot, id string) (*Project, error) {
	locations, err := projectLocations(config)
	if err != nil {
		return nil, err
	}
	for _, l := range slices.Backward(locations) {
		if l.Project != id {
			continue
		}
		// 位置可能已換成別的專案，重新辨識後才採用。
		if p, err := identifyEntered(config, dataRoot, l.Root); err == nil && p.ID == id {
			return p, nil
		}
	}
	overviews, _, err := loadOverviews(dataRoot)
	if err != nil {
		return nil, strictSettings(config).unreadableOverview(dataRoot, err)
	}
	o := overviewOf(overviews, id)
	if o == nil {
		return nil, InvalidInput("找不到專案 " + id)
	}
	return &Project{ID: id, Name: o.Title, Overview: o, settings: strictSettings(config), dataRoot: dataRoot}, nil
}

// DocumentPath 將本專案的文件來源轉成本機路徑，不屬於本專案或本機沒有位置時為空字串。
func (p *Project) DocumentPath(source string) string {
	rel, ok := strings.CutPrefix(source, scopeProject+p.ID+"/")
	if rel = filepath.FromSlash(rel); !ok || p.Root == "" || !filepath.IsLocal(rel) {
		return ""
	}
	return filepath.Join(p.Root, rel)
}

func openLibrary(runtimeRoot string) (config map[string]json.RawMessage, dataRoot string, err error) {
	if config, err = readConfig(runtimeRoot); err != nil {
		return nil, "", err
	}
	dataRoot, err = libraryIn(runtimeRoot, config)
	return config, dataRoot, err
}

// library 與 openLibrary 相同，但使用取得授權時的那一份設定，不重新讀取。
func (a *Access) library() (dataRoot string, err error) {
	return libraryIn(a.runtimeRoot, a.config)
}

// libraryIn 核對 config 接入的記憶庫可以使用。位置與是否啟用取自同一份設定，不會混用前後兩個版本。
func libraryIn(runtimeRoot string, config map[string]json.RawMessage) (string, error) {
	dataRoot, err := dataRootIn(runtimeRoot, config)
	if err != nil {
		return "", err
	}
	if dataRoot == "" {
		return "", errors.New("尚未接入記憶庫，請先執行 munin memory-init")
	}
	// Requirement 可只記錄位置而不啟用 Memory。
	var enabled bool
	if err := configKeyIn(config, keyMemoryEnabled, &enabled); err != nil {
		return "", err
	}
	if !enabled {
		return "", errors.New("尚未啟用 Memory，請先執行 munin memory-init")
	}
	if info, err := os.Stat(dataRoot); err != nil || !info.IsDir() {
		return "", fmt.Errorf("記憶庫 %s 目前無法讀取", dataRoot)
	}
	return dataRoot, nil
}

func projectLocations(config map[string]json.RawMessage) ([]location, error) {
	var locations []location
	if raw := config[keyProjectLocations]; raw != nil {
		if err := json.Unmarshal(raw, &locations); err != nil {
			return nil, fmt.Errorf("本機設定的 %s 無效：%w", keyProjectLocations, err)
		}
	}
	return locations, nil
}

// rememberLocation 記錄目前位置屬於 p.ID，取代同一位置的舊紀錄。呼叫端須持有 lockConfig 的鎖。
// 識別由 access 的記憶庫與授權決定，設定已改變時不寫入，否則會改掉另一個記憶庫的對照。沒有變更時同樣核對。
func (p *Project) rememberLocation(access *Access) error {
	p.at.Project = p.ID
	return editConfig(access.runtimeRoot, func(config map[string]json.RawMessage) error {
		if err := access.checkSame(config); err != nil {
			return err
		}
		locations, err := projectLocations(config)
		if err != nil {
			return err
		}
		// 先前適用於這個位置的專案，包含歸屬不明時每一個可能的專案。
		before := slices.Clone(p.owners)
		for _, id := range append([]string{p.was}, p.also...) {
			if id != "" {
				before = append(before, []string{scopeProject + id})
			}
		}
		if err := keepPeriods(config, p.at, time.Time{}, func(q LimitPeriod) bool {
			target := canonicalTag(q.Target)
			return strings.HasPrefix(target, scopeProject) && target != canonicalTag(scopeProject+p.ID) && q.then().strictest(before) < ReadWrite
		}); err != nil {
			return err
		}
		for _, l := range locations { // 被取代的登記，它的路徑可能不同
			if !p.at.matches(l) || l.Project == p.ID && l.Root == p.at.Root {
				continue
			}
			if err := keepPeriods(config, l, time.Time{}, func(q LimitPeriod) bool { return canonicalTag(q.Target) == canonicalTag(scopeProject+l.Project) }); err != nil {
				return err
			}
		}
		if slices.Contains(locations, p.at) {
			return nil
		}
		locations = append(slices.DeleteFunc(locations, p.at.matches), p.at)
		config[keyProjectLocations], err = json.Marshal(locations)
		return err
	})
}

func (l location) matches(other location) bool {
	return l.Git != "" && other.Git != "" && samePath(l.Git, other.Git) || samePath(l.Root, other.Root)
}

// hasLocalRoot 表示專案在這台電腦有位置。登記的路徑是連結時，專案就位在連結的目標，同樣算有位置：
// 它不是「不知道搬去哪裡」，因此不會成為其他目錄的候選，也不適用 hasMovedAway。只有路徑不存在或連結失效才是遺失。
func hasLocalRoot(locations []location, id string) bool {
	return slices.ContainsFunc(locations, func(l location) bool {
		info, err := os.Stat(l.Root)
		return l.Project == id && err == nil && info.IsDir() // 指到一般檔案的路徑不是專案的位置
	})
}

// hasMovedAway 表示本機登記過這個專案，但原位置已全部不存在。
func hasMovedAway(locations []location, id string) bool {
	known := slices.ContainsFunc(locations, func(l location) bool { return l.Project == id })
	return known && !hasLocalRoot(locations, id)
}

// standing 是各個登記對一個目錄的主張，只由 findRoot 決定，與登記的先後、登記路徑的寫法無關。
type standing struct {
	root   string   // 實際的邊界：最近的 Git 工作樹，或直接登記的目錄。沒有時為空字串
	at     location // 邊界的位置
	direct []string // 直接登記在邊界上的專案，登記的路徑本身沒有經過連結
	linked []string // 登記的路徑經過連結，而指到目前目錄與邊界之間任何一層的專案。沒有邊界時一路到檔案系統的根
	// links 是 linked 所依據的每一筆登記。同一個專案可以有幾筆登記，要問「是不是這一筆登記通到這裡」時看它，不看專案識別。
	links []location
	// nearest 是 linked 中最靠近目前目錄的一層，near 是那一層的目錄。
	nearest []string
	near    string
}

// findRoot 由實際的目錄往上，列出每一個登記的主張。「是不是同一個目錄」只看檔案系統（samePath），不比對字串。
// 實際的邊界之內才是同一個專案的目錄樹，因此到邊界為止；邊界以上的登記屬於外層的專案，不適用。
func findRoot(dir string, locations []location) (s standing, err error) {
	add := func(list []string, id string) []string {
		if slices.Contains(list, id) {
			return list
		}
		return append(list, id)
	}
	for now := dir; ; now = filepath.Dir(now) {
		var at location
		git := hasGit(now)
		if git {
			out, err := worktree(now)
			if err != nil {
				return s, err
			}
			at = out
		}
		var direct, via []string
		for _, l := range locations {
			if !samePath(l.Root, now) && !(git && l.Git != "" && samePath(l.Git, at.Git)) {
				continue
			}
			if linkFree(l.Root) {
				direct = add(direct, l.Project)
			} else {
				via, s.links = add(via, l.Project), append(s.links, l)
			}
		}
		for _, id := range via {
			s.linked = add(s.linked, id)
		}
		if len(via) > 0 && s.near == "" {
			s.nearest, s.near = via, now
		}
		if git || len(direct) > 0 {
			if !git {
				at = location{Root: now}
			}
			s.root, s.at, s.direct = now, at, direct
			slices.Sort(s.direct)
			slices.Sort(s.nearest)
			return s, nil
		}
		if now == filepath.Dir(now) {
			slices.Sort(s.nearest)
			return s, nil
		}
	}
}

// worktree 取得 dir 所在工作樹的主要位置與各工作樹共用的 Git 目錄。
func worktree(dir string) (location, error) {
	out, err := git(dir, "rev-parse", "--git-common-dir")
	if err != nil || len(out) != 1 {
		return location{}, &fileError{dir, fmt.Sprintf("無法讀取 %s 的 Git 資料，不能辨識專案：%v", dir, err)}
	}
	common := filepath.FromSlash(out[0])
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	common = realPath(common)
	main := dir
	if filepath.Base(common) == ".git" {
		main = filepath.Dir(common)
	}
	return location{Root: main, Git: common}, nil
}

// linkFree 表示路徑的每一層都不是連結，也就是登記的路徑本身就是那個目錄。只看檔案系統，不比對字串：
// 不分大小寫的檔案系統上寫法不同仍是直接登記，名稱只差大小寫的連結則不是。
func linkFree(path string) bool {
	for at := filepath.Clean(path); ; at = filepath.Dir(at) {
		info, err := os.Lstat(at)
		if err != nil || info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return false
		}
		if at == filepath.Dir(at) {
			return true
		}
	}
}

// hasGit 與 Git 相同，忽略沒有 HEAD 的 .git 空目錄。工作樹與子模組的 .git 是檔案。
func hasGit(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, ".git"))
	if err != nil || !info.IsDir() {
		return err == nil
	}
	_, err = os.Lstat(filepath.Join(dir, ".git", "HEAD"))
	return err == nil
}

// evidence 回傳可跨路徑與設備比對的 Git 紀錄，不含路徑、網址或憑證。
// shortcut: 會走訪完整歷史尋找根提交，只在未登記或寫入時執行，超大型專案變慢時再快取。
func (p *Project) evidence() []string {
	evidence := p.remoteEvidence()
	if p.at.Git == "" {
		return evidence
	}
	// 淺層複製的最早提交不是真正的根提交。
	if shallow, err := git(p.Root, "rev-parse", "--is-shallow-repository"); err != nil || !slices.Equal(shallow, []string{"false"}) {
		return evidence
	}
	roots, _ := git(p.Root, "rev-list", "--max-parents=0", "HEAD") // 尚無提交時沒有根提交
	slices.Sort(roots)
	for _, root := range roots {
		evidence = append(evidence, sourceGitRoot+root)
	}
	return evidence
}

func (p *Project) remoteEvidence() []string {
	if p.at.Git == "" {
		return nil
	}
	name := "origin"
	if remotes, _ := git(p.Root, "remote"); len(remotes) == 1 {
		name = remotes[0]
	}
	address, err := git(p.Root, "remote", "get-url", name)
	if err != nil || len(address) != 1 {
		return nil
	}
	if remote := normalizeRemote(address[0]); remote != "" {
		// 只存雜湊，遠端路徑可能含使用者名稱或存取代碼。
		sum := sha256.Sum256([]byte(remote))
		return []string{sourceGitRemote + hex.EncodeToString(sum[:8])}
	}
	return nil
}

// normalizeRemote 讓同一遠端的 HTTPS 與 SSH 寫法相同，本機路徑回傳空字串。
func normalizeRemote(address string) string {
	var host, path string
	if strings.Contains(address, "://") {
		u, err := url.Parse(address)
		if err != nil || u.Scheme == "file" {
			return ""
		}
		host, path = u.Host, u.Path
	} else {
		var ok bool
		host, path, ok = strings.Cut(address, ":")
		if !ok || strings.ContainsAny(host, `/\`) || len(host) == 1 { // 單一字母是 Windows 磁碟代號
			return ""
		}
		host = host[strings.LastIndex(host, "@")+1:]
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if host == "" || path == "" {
		return ""
	}
	return strings.ToLower(host) + "/" + path
}

// agreesWith 檢查已登記的位置是否仍是同一專案，路徑可能已被別的專案使用。
func (p *Project) agreesWith(sources []string) bool {
	stored := gitSources(sources)
	if len(stored) == 0 {
		return true
	}
	if p.at.Git == "" {
		return false
	}
	current := p.remoteEvidence()
	if overlaps(stored, current) {
		return true
	}
	if len(current) > 0 && len(withPrefix(stored, sourceGitRemote)) > 0 {
		return false // 遠端不同，根提交相同也可能是由同一範本分出的專案
	}
	return slices.ContainsFunc(stored, func(source string) bool {
		commit, ok := strings.CutPrefix(source, sourceGitRoot)
		if !ok {
			return false
		}
		_, err := git(p.Root, "rev-parse", "--verify", "--quiet", "--end-of-options", commit+"^{commit}")
		return err == nil
	})
}

const (
	evidenceMissing   = iota // 沒有可互相比對的紀錄
	evidenceSame             // 可視為同一專案
	evidenceSameRoot         // 只有根提交相同，且雙方都沒有遠端
	evidencePartial          // 互相矛盾或不足，需要確認
	evidenceDifferent        // 確定不同
)

func compareEvidence(a, b []string) int {
	rootsA, rootsB := withPrefix(a, sourceGitRoot), withPrefix(b, sourceGitRoot)
	remotesA, remotesB := withPrefix(a, sourceGitRemote), withPrefix(b, sourceGitRemote)
	sameRoot, sameRemote := overlaps(rootsA, rootsB), overlaps(remotesA, remotesB)
	comparableRoots := len(rootsA) > 0 && len(rootsB) > 0
	switch {
	case sameRemote && (sameRoot || !comparableRoots):
		return evidenceSame
	case sameRoot && len(remotesA) == 0 && len(remotesB) == 0:
		return evidenceSameRoot
	case sameRoot || sameRemote:
		return evidencePartial
	case comparableRoots || len(remotesA) > 0 && len(remotesB) > 0:
		return evidenceDifferent
	}
	return evidenceMissing
}

func gitSources(sources []string) []string { return withPrefix(sources, "git-") }

func withPrefix(sources []string, prefix string) []string {
	return slices.DeleteFunc(slices.Clone(sources), func(s string) bool { return !strings.HasPrefix(s, prefix) })
}

func overlaps(a, b []string) bool {
	return slices.ContainsFunc(a, func(s string) bool { return slices.Contains(b, s) })
}

// loadOverviews 讀取共用與本機限定的概覽，檔案的列舉與判定都和 ReadMemory 相同。
// 概覽在 PEM 起始標記之後時只有檔案位置，歸屬由檔名而來，只供說明與拒絕寫入。
// broken 是含有無法解析註解、不是 UTF-8 文字、無法讀取或連到不供讀取位置的檔案與目錄。
func loadOverviews(dataRoot string) (overviews []Overview, broken []string, err error) {
	dirs := []string{"project-overviews", "private/project-overviews"}
	isOverview := func(name string) bool { return slices.Contains(dirs, path.Dir(name)) && path.Ext(name) == ".md" }
	full := func(name string) string { return filepath.Join(dataRoot, filepath.FromSlash(name)) }

	files, unreadable, blocked := markdownFiles(dataRoot)
	for _, name := range append(unreadable, blocked...) {
		if isOverview(name) || name == "private" || slices.Contains(dirs, name) {
			broken = append(broken, full(name))
		}
	}
	for _, file := range files {
		if !isOverview(file.name) {
			continue
		}
		data, err := readRegular(full(file.name))
		if err != nil {
			return nil, nil, &unreadableFile{file.name, err}
		}
		doc, err := parseText(file.name, data)
		if err != nil || doc.Broken() {
			broken = append(broken, full(file.name))
		}
		if err != nil {
			continue
		}
		for _, e := range doc.Entries() {
			e.Kind = judge(file, e).Kind
			if e.Kind == "overview" && projectOf(e) != "" && foldTag(e.Status) != "pending" { // 同步衝突留下的另一方由使用者決定，不是另一份概覽
				overviews = append(overviews, Overview{e, full(file.name)})
			}
		}
		if doc.masked() != nil { // 即使有可讀的概覽，後面仍可能有同名或 Git 紀錄相符的另一筆
			e := placeOf(file)
			e.afterPEM = true
			overviews = append(overviews, Overview{e, full(file.name)})
		}
	}
	return overviews, broken, nil
}

// overviewFile 是概覽的標準位置，識別的格式見 NewID。
var overviewFile = regexp.MustCompile(`^(?:private/)?project-overviews/(p-[0-9a-f]{16})\.md$`)

// otherProject 表示檔名證明這是 id 以外的專案。不在標準位置、識別不完整，或另有名稱是這個專案時不能證明。
func (f markdown) otherProject(id string) bool {
	named := func(name string) string {
		if m := overviewFile.FindStringSubmatch(name); m != nil {
			return m[1]
		}
		return ""
	}
	return named(f.real) != "" && named(f.real) != id && !slices.ContainsFunc(f.names(), func(a markdown) bool { return named(a.name) == id })
}

// unreadableOverview 說明因讀取失敗而停止的原因與下一步，位置依授權設定決定能說到哪一層。其他錯誤不變。
func (s AccessSettings) unreadableOverview(dataRoot string, err error) error {
	var file *unreadableFile
	if !errors.As(err, &file) {
		return err
	}
	return file.overview(s.file(dataRoot, filepath.Join(dataRoot, filepath.FromSlash(file.name))))
}

// overview 是概覽讀取失敗的說明，place 是已決定可以說出來的位置。
func (file *unreadableFile) overview(place string) error {
	cause := file.err
	if failed := (*fs.PathError)(nil); errors.As(cause, &failed) {
		cause = failed.Err // 原本的訊息含完整路徑
	}
	return fmt.Errorf("無法確認這個專案是否已有概覽，未變更任何資料。請使用者檢查下列檔案或目錄的讀取權限，修正後再執行：%s：%w", place, cause)
}

func overviewOf(overviews []Overview, id string) *Overview {
	for _, o := range overviews {
		if projectOf(o.Entry) == id {
			return &o
		}
	}
	return nil
}

// projectOf 回傳條目所屬的專案識別，不限定專案時為空字串。
func projectOf(e Entry) string {
	for _, scope := range e.Scope {
		if id, ok := strings.CutPrefix(scope, scopeProject); ok {
			return id
		}
	}
	return ""
}
