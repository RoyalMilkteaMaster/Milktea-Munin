package memory

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// 概覽只容納簡短交接，技術細節與正式決策留在原專案。
const maxFieldLength = 300

// 專案常見的正式文件，存在時自動列為來源。
var projectDocuments = []string{"CONTEXT.md", "README.md", "docs/planning/requirements.md", "docs/planning/architecture.md"}

// InvalidInput 表示輸入不符規則，未變更任何資料。
type InvalidInput string

func (e InvalidInput) Error() string { return string(e) }

// ProjectUpdate 指定要更新的概覽內容，空字串表示不變更。
type ProjectUpdate struct {
	RuntimeRoot string
	Context     Context // 執行命令的對話，與目標專案無關
	Dir         string
	ProjectID   string // 使用者指明這是哪個既有專案
	New         bool   // 使用者指明這是另一個新專案
	Seen        string // 呼叫端讀到的概覽版本，改動既有內容時必填

	Name, Summary, Progress string
	State, Basis            string   // 已完成與已封存須附依據
	Documents               []string // 專案內的相對路徑
	Now                     time.Time
}

// UpdateProject 登記專案並更新概覽，進度有變化時另記入每日摘要。
// 沒有任何變化時 changed 為 false，且不寫入檔案。
// 順序為對話的授權、目標專案的授權，之後才是輸入、PEM 標記與版本，未授權時不會從後面的訊息得知專案或檔案。
func UpdateProject(u ProjectUpdate) (p *Project, changed bool, err error) {
	defer conceal(u.RuntimeRoot, &err)
	access, p, err := u.open()
	if err != nil {
		return nil, false, err // 被擋下時連寫入鎖的檔案也不建立
	}
	for _, document := range u.Documents {
		if _, err := EnteredPath(p.Root, filepath.FromSlash(document), "它在文件的路徑中，請使用者更改檔案或目錄名稱後再執行"); err != nil {
			return nil, false, err
		}
	}
	unlock, err := lockLibrary(u.RuntimeRoot)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	// 等待鎖的期間授權、記憶庫或專案的歸屬可能已改變。
	if access, p, err = u.open(); err != nil {
		return nil, false, err
	}
	defer func() { err = access.withoutPlace(err) }()
	dataRoot := access.dataRoot
	if err := u.validate(p); err != nil {
		return p, false, err
	}
	overviews, broken, err := loadOverviews(dataRoot)
	if err != nil {
		return p, false, err
	}
	if err := u.checkMasks(access, p, overviews); err != nil {
		return p, false, err
	}
	p.was = p.ID
	if err := u.resolveProject(access, p); err != nil {
		return p, false, err
	}
	overviews = slices.DeleteFunc(overviews, func(o Overview) bool { return projectOf(o.Entry) != p.ID })
	for _, o := range overviews { // 同一專案的概覽可能另外限定帳號或平台
		if err := cmp.Or(access.checkScope(Write, o.Scope), access.checkCited(Write, o.Entry)); err != nil {
			return nil, false, err
		}
	}
	if len(overviews) > 1 {
		return p, false, &NeedsConfirmation{fmt.Sprintf("專案 %s 有 %d 份概覽，請先決定保留哪一份：%s、%s",
			p.ID, len(overviews), access.place(overviews[0].Path), access.place(overviews[1].Path))}
	}
	for _, path := range broken {
		// 整個目錄無法讀取時，已知專案的概覽可能就在裡面。
		inside := filepath.Ext(path) != ".md" && (p.mapped || u.ProjectID != "")
		if len(overviews) == 0 && (inside || filepath.Base(path) == p.ID+".md") {
			if _, err := fileAt(dataRoot, path); err != nil {
				return p, false, err
			}
			return p, false, &NeedsConfirmation{"既有概覽無法讀取或註解無法解析，請先修正，不另建一份：" + access.place(path)}
		}
	}

	target := Overview{
		Entry: Entry{ID: NewID("m-"), Title: p.Name, Kind: "overview", Scope: []string{scopeProject + p.ID}, Status: "active"},
		Path:  filepath.Join(dataRoot, "project-overviews", p.ID+".md"),
	}
	if len(overviews) == 1 {
		target = overviews[0]
		p.Overview = &overviews[0]
	} else if u.State == "" {
		u.State = "進行中"
	}
	target.fresh = p.Overview == nil && !p.mapped && u.ProjectID == ""
	if !target.fresh {
		path, err := otherOverview(dataRoot, p.ID, target.Path, p.Overview != nil)
		switch {
		case err != nil:
			return p, false, err
		case path != "" && p.Overview != nil:
			return p, false, &NeedsConfirmation{fmt.Sprintf("專案 %s 同時有可同步與本機限定的概覽，不能確定進度該留在哪裡。請先決定保留哪一份，並移除另一份：%s、%s",
				p.ID, access.place(target.Path), access.place(path))}
		case path != "":
			return p, false, &NeedsConfirmation{"這個專案已有概覽，但不是 project-overviews/ 或 private/project-overviews/ 內 <專案識別>.md 的有效條目，請先修正，不另建一份：" + access.place(path)}
		}
	}
	// 沒有變更或重複的進度也要檢查，否則結果會透露標記之後的內容。沒有給進度時不會寫入當日摘要。
	daily := dailyPath(dataRoot, target.Path, u.Now)
	if _, err := fileAt(dataRoot, daily); err == nil && u.Progress != "" {
		if err := checkMasked(daily); err != nil {
			return p, false, err
		}
	}
	before := target.Entry
	progressed := u.apply(p, &target.Entry)
	changed = target.Title != before.Title || target.Body != before.Body || target.Status != before.Status ||
		!slices.Equal(target.Sources, before.Sources)
	if (changed || p.Overview == nil) && u.Seen != before.Version() {
		return p, false, ErrVersionChanged
	}
	// 概覽與每日摘要一起檢查與寫入。概覽在最後，途中中斷時重跑仍會補齊對照與每日摘要。
	overview, err := entryChange(dataRoot, target.Path, before.Version(), target.Entry)
	if err != nil {
		return p, false, err
	}
	changes := []fileChange{overview}
	if err := access.checkFile(target.Path, target.Scope); err != nil {
		return p, false, err
	}
	if progressed {
		if err := access.checkFile(daily, target.Scope); err != nil {
			return p, false, err
		}
		record, err := dailyChange(dataRoot, daily, p.ID, target.Title, u.Progress)
		if err != nil {
			return p, false, err
		}
		if record.edit != nil {
			changes = []fileChange{record, overview}
		}
	}
	edits, err := prepareEdits(dataRoot, changes...)
	if err != nil {
		return p, false, err
	}
	defer closeFolders(edits)
	unchanged := !changed && p.Overview != nil
	if unchanged {
		edits = nil
	}
	// 核對、對照與概覽在同一個鎖內完成，期間不能改接記憶庫或收緊授權。
	release, err := lockConfig(u.RuntimeRoot)
	if err != nil {
		return p, false, err
	}
	defer release()
	if err := writeFiles(edits, func() error { return p.rememberLocation(access) }); err != nil || unchanged {
		return p, false, err
	}
	// 重新讀取剛才記錄的專案對照，記憶庫仍是取得授權時的那一個。
	config, err := readConfig(u.RuntimeRoot)
	if err != nil {
		return nil, true, err
	}
	p, err = identifyEntered(config, dataRoot, u.Dir)
	return p, true, err
}

// open 核對授權並辨識目標專案。改指定或拆開時，目前的歸屬與指定的專案都須可寫。
func (u *ProjectUpdate) open() (*Access, *Project, error) {
	access, err := openProjects(u.RuntimeRoot, u.Context, Write)
	if err != nil {
		return nil, nil, err
	}
	if u.ProjectID != "" {
		if err := access.checkScope(Write, []string{scopeProject + u.ProjectID}); err != nil {
			return nil, nil, err
		}
	}
	p, err := access.identify(u.Dir)
	if err == nil {
		err = access.checkProject(Write, p)
	}
	if err != nil {
		return nil, nil, access.withoutPlace(err)
	}
	return access, p, nil
}

// checkFile 核對要寫入的檔案，path 是完整路徑。
func (a *Access) checkFile(path string, scope []string) error {
	name, err := filepath.Rel(a.dataRoot, path)
	if err != nil {
		return err
	}
	return a.Check(Write, Resource{Path: name, Scope: scope})
}

// otherOverview 以讀取的列舉與判定，找出這個專案在 target 以外的概覽，沒有時為空字串。
// 它可能是本機限定的，忽略它會讓進度進入可同步的位置。手寫、損壞或不能讀取的檔案由位置判定。
// exists 表示 target 已有概覽，這時只找保存範圍不同的，同一範圍的舊副本不影響進度留在哪裡。
// 含 PEM 起始標記的檔案已由 checkMasks 拒絕。
func otherOverview(dataRoot, id, target string, exists bool) (string, error) {
	current, err := fileAt(dataRoot, target)
	if err != nil {
		return "", err
	}
	ours := func(e Entry) bool { return e.Kind == "overview" && narrower(e.Scope, []string{scopeProject + id}) }

	files, unreadable, blocked := markdownFiles(dataRoot)
	for _, name := range append(unreadable, blocked...) {
		files = append(files, markdown{name: name, real: name})
	}
	for _, file := range files {
		if file.real == current.real || exists && file.local() == current.local() {
			continue
		}
		path := filepath.Join(dataRoot, filepath.FromSlash(file.name))
		if ours(placeOf(file)) {
			return path, nil
		}
		if slices.Contains(blocked, file.name) {
			continue // 連到不供讀取的位置
		}
		data, err := readRegular(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue // 失效的連結沒有內容
		}
		if err != nil {
			return "", &unreadableFile{file.name, err}
		}
		if slices.ContainsFunc(ParseDocument(data).Entries(), func(e Entry) bool { return ours(judge(file, e)) }) {
			return path, nil
		}
	}
	return "", nil
}

// checkMasks 在決定歸屬、更換識別、比對版本與任何提前返回之前，檢查專案的概覽是否可能在起始標記之後。
// 寫入時由 guardOverviews 再檢查一次，但它看不到歸屬是怎麼決定的，也不處理沒有寫入的情況。
// 這時已確認可以寫入目標專案。找到的檔案可能屬於其他專案，因此只說出這次對話可以得知的位置。
func (u *ProjectUpdate) checkMasks(access *Access, p *Project, overviews []Overview) error {
	id := cmp.Or(u.ProjectID, p.ID)
	guessed := !p.mapped && u.ProjectID == "" // 只憑 Git 紀錄推定歸屬，看不到的概覽也可能相符
	if id == "" || guessed && u.New {         // 沒有登記的位置由使用者決定是不是新專案，看不到的概覽已列入 p.Candidates
		return nil
	}
	if i := slices.IndexFunc(overviews, func(o Overview) bool { return o.afterPEM }); i >= 0 && guessed {
		return maskedError(access.place(overviews[i].Path))
	}
	path, err := maskedOverview(access.dataRoot, id, overviews)
	if path != "" {
		return maskedError(access.place(path))
	}
	return err
}

// guardOverviews 是概覽的整檔保護。改寫記憶檔案的命令都經過 prepareEdits，因此都在這裡檢查，新增的命令不需另外處理。
// 概覽要建立、修改、取代、搬移、停用或移除時，可能放有同一專案概覽的檔案都不能含起始標記。
// 含標記的檔案有任何一個名稱在概覽目錄時，任何內容都不能改寫。
func guardOverviews(dataRoot, path string, file markdown, before, after *Document) error {
	if before.masked() != nil && file.overview() && string(before.Bytes()) != string(after.Bytes()) {
		return maskedError(path)
	}
	old, next := before.Entries(), after.Entries()
	for i, e := range slices.Concat(old, next) {
		others := next
		if i >= len(old) {
			others = old
		}
		if e = judge(file, e); e.Kind != "overview" || e.fresh || slices.ContainsFunc(others, func(o Entry) bool { return o.Version() == e.Version() }) {
			continue
		}
		overviews, _, err := loadOverviews(dataRoot)
		if err != nil {
			return err
		}
		if masked, err := maskedOverview(dataRoot, projectOf(e), overviews); err != nil {
			return err
		} else if masked != "" {
			return maskedError(unlisted) // 這裡不知道對話的授權，不能說出其他檔案的位置
		}
	}
	return nil
}

// unlisted 代替不能告知的檔案位置。
const unlisted = "另一個可能放有這個專案概覽的檔案（它在封存的位置，或這次對話無權得知）"

// maskedOverview 找出可能放有專案 id 的概覽，而且含起始標記的檔案，沒有時為空字串。看不到不表示沒有。
// 還沒有可讀的概覽時，任何檔案都可能有。已有時看下列位置：它所在的檔案、概覽目錄，以及另一種保存範圍中沒有特定種類的檔案。
// 概覽目錄中只有檔名是另一個專案的完整識別時，才視為與這個專案無關。
func maskedOverview(dataRoot, id string, overviews []Overview) (string, error) {
	own, scopes := []string{}, map[bool]bool{}
	for _, o := range overviews {
		if !o.afterPEM && projectOf(o.Entry) == id {
			file, err := fileAt(dataRoot, o.Path)
			if err != nil {
				return "", err
			}
			own, scopes[file.local()] = append(own, o.Path), true
		}
	}
	files, _, _ := markdownFiles(dataRoot)
	for _, file := range files {
		path := filepath.Join(dataRoot, filepath.FromSlash(file.name))
		if len(own) > 0 && !slices.Contains(own, path) {
			switch placeOf(file).Kind {
			case "overview":
				if file.otherProject(id) {
					continue
				}
			case "", "index":
				if scopes[file.local()] {
					continue
				}
			default:
				continue
			}
		}
		if checkMasked(path) != nil {
			return path, nil
		}
	}
	return "", nil
}

func (u *ProjectUpdate) validate(p *Project) error {
	home, _ := os.UserHomeDir()
	// 經符號連結進入時，連結本身的路徑也不可寫入概覽。
	entered, err := filepath.Abs(u.Dir)
	if err != nil {
		return err
	}
	for parent := filepath.Dir(entered); parent != entered && contains(p.Root, parent); parent = filepath.Dir(entered) {
		entered = parent
	}
	if home != "" && p.at.Git == "" && contains(p.Root, home) {
		return InvalidInput("家目錄或其上層不是專案，登記後底下所有目錄都會被認成它。請在專案目錄執行或以 --dir 指定")
	}
	for _, field := range []*string{&u.Name, &u.Summary, &u.Progress, &u.Basis} {
		*field = strings.TrimSpace(*field)
		if strings.ContainsAny(*field, "\r\n") || utf8.RuneCountInString(*field) > maxFieldLength {
			return InvalidInput(fmt.Sprintf("每個欄位限單行 %d 字內。細節與正式決策請寫在原專案文件，再以 --doc 指明來源", maxFieldLength))
		}
		for _, local := range []string{p.Root, p.at.Root, entered, home} {
			if len(local) > 1 && strings.Contains(*field, local) || HasMachinePath(*field) {
				return InvalidInput("概覽會同步到其他設備，不可包含本機路徑。文件請以 --doc 加專案內相對路徑指明")
			}
		}
	}
	switch u.State {
	case "已完成", "已封存":
		if u.Basis == "" {
			return InvalidInput(u.State + "須以 --basis 說明依據，閒置不算依據")
		}
		u.State += "（依據：" + u.Basis + "）"
	case "", "進行中", "暫停":
		if u.Basis != "" {
			return InvalidInput("--basis 只用於已完成或已封存")
		}
	default:
		return InvalidInput("狀態只能是進行中、暫停、已完成或已封存")
	}
	for _, document := range u.Documents {
		if !isProjectDocument(p.Root, document) {
			return InvalidInput("找不到專案內的文件，請提供相對於專案根目錄的路徑：" + document)
		}
	}
	return nil
}

func isProjectDocument(root, document string) bool {
	document = filepath.FromSlash(document)
	path := filepath.Join(root, document)
	info, err := os.Stat(path)
	return filepath.IsLocal(document) && err == nil && info.Mode().IsRegular() && contains(root, path)
}

// resolveProject 依辨識結果與使用者的決定確定 p.ID，歸屬不明時不自行決定。
func (u *ProjectUpdate) resolveProject(access *Access, p *Project) error {
	switch {
	case u.ProjectID != "":
		if _, err := findIn(access.config, access.dataRoot, u.ProjectID); err != nil {
			return err
		}
		p.ID = u.ProjectID
	case u.New && p.mapped && p.Overview != nil:
		// 重跑同一命令不應多建專案，附上現有概覽的版本才視為要拆開。
		if u.Seen != p.Overview.Version() {
			return &NeedsConfirmation{fmt.Sprintf("此位置已登記為 %s，不重複建立。確定要拆成另一個專案時，加上 --new --seen %s",
				p.Overview.label(), p.Overview.Version())}
		}
		u.Seen = ""
		p.ID, p.mapped = NewID("p-"), false
	case u.New && !p.mapped:
		p.ID = NewID("p-")
	case p.ID != "":
		return nil
	case len(p.Candidates) > 0:
		return &NeedsConfirmation{p.Question()}
	default:
		p.ID = NewID("p-")
	}
	p.Overview = nil
	return nil
}

// Question 說明歸屬不明的原因與可能的專案。
func (p *Project) Question() string {
	return fmt.Sprintf("無法確定屬於哪個專案，不按資料夾名稱自行合併：%s\n可能是：\n  - %s\n%s。",
		p.Root, strings.Join(p.Candidates, "\n  - "), cmp.Or(p.next, "使用者決定後"+updateOwner))
}

const updateOwner = "執行 munin project-update，加上 --project <專案識別>（同一專案）或 --new（另一個專案）"

// apply 將更新套用到條目，保留使用者手寫的其他行。progressed 表示進度與先前不同。
func (u *ProjectUpdate) apply(p *Project, e *Entry) (progressed bool) {
	if u.Name != "" {
		e.Title = u.Name
	}
	if u.State != "" {
		e.Status = "active"
		if strings.HasPrefix(u.State, "已封存") {
			e.Status = "archived"
		}
	}
	e.Body = setField(e.Body, "簡介", u.Summary)
	e.Body = setField(e.Body, "狀態", u.State)
	body := setField(e.Body, "進度", u.Progress)
	progressed = body != e.Body
	e.Body = body

	sources := p.evidence()
	for _, document := range projectDocuments {
		if isProjectDocument(p.Root, document) {
			u.Documents = append(u.Documents, document)
		}
	}
	for _, document := range u.Documents {
		sources = append(sources, scopeProject+p.ID+"/"+filepath.ToSlash(filepath.Clean(filepath.FromSlash(document))))
	}
	e.Sources = slices.Clone(e.Sources)
	for _, source := range sources {
		if !slices.Contains(e.Sources, source) {
			e.Sources = append(e.Sources, source)
		}
	}
	return progressed
}

func setField(body, label, value string) string {
	if value == "" {
		return body
	}
	prefix := "- " + label + "："
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, prefix) {
			lines[i] = prefix + value
			return strings.Join(lines, "\n")
		}
	}
	return strings.TrimLeft(body+"\n"+prefix+value, "\n")
}

// dailyPath 是當日摘要的位置，本機限定的概覽，摘要也留在本機。
func dailyPath(dataRoot, overview string, now time.Time) string {
	base := dataRoot
	if private := filepath.Join(dataRoot, "private"); contains(private, overview) {
		base = private
	}
	return filepath.Join(base, "daily", now.Format(time.DateOnly)+".md")
}

// dailyChange 將有變化的進度併入當日摘要，同日同專案合為一筆。只在確有進度時呼叫，摘要已有這項進度時不需改寫。
// 只加在仍屬 Munin 的一筆，沒有時另建，不寫進使用者的條目。遺忘概覽時才能整筆移出而不動到使用者的內容。
func dailyChange(dataRoot, path, id, title, progress string) (change fileChange, err error) {
	entry := Entry{ID: NewID("m-"), Title: title, Kind: "daily", Scope: []string{scopeProject + id}, Sources: []string{scopeProject + id}, Status: "active"}
	file, err := fileAt(dataRoot, path)
	if err != nil {
		return change, err
	}
	data, err := readRegular(path)
	if err != nil && !os.IsNotExist(err) {
		return change, err
	}
	doc, err := parseText(path, data)
	if err != nil {
		return change, err
	}
	line := "- " + progress
	for _, e := range doc.Entries() {
		if e = judge(file, e); e.Kind != "daily" || e.deep() || len(e.Scope) != 1 || projectOf(e) != id {
			continue
		}
		if err := explicitSecret(e.plain()+"\n"+e.raw, ""); err != nil { // 不在含憑證的摘要旁繼續寫入，等使用者移除
			return change, err
		}
		if slices.Contains(strings.Split(e.Body, "\n"), line) { // 已有相同的一行，不論是誰寫的都不重複
			return change, nil
		}
		if entry.raw == "" && e.automatic() {
			entry = e
		}
	}
	entry.Body = strings.TrimLeft(entry.Body+"\n"+line, "\n")
	entry.Sum = entry.sum()
	return entryChange(dataRoot, path, entry.Version(), entry)
}
