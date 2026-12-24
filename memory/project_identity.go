package memory

import (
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

	at     location // 目前位置，尚未寫入設定
	mapped bool     // ID 來自本機對照

	settings AccessSettings // 只供決定怎麼說出位置
	dataRoot string
}

// OverviewPlace 是供顯示的概覽位置，見 AccessSettings.known。
func (p *Project) OverviewPlace() string {
	if name, err := filepath.Rel(p.dataRoot, p.Overview.Path); err == nil && p.settings.names(name) {
		return p.settings.place(name)
	}
	return p.Overview.Path
}

// IdentifyProject 判斷 dir 屬於哪個專案，不變更任何資料，不判斷存取授權。
// 其他模組一律由此取得專案識別。名稱與位置都由路徑衍生，拆開後就認不出憑證，因此路徑含明確的憑證時為 *SecretError。
func IdentifyProject(runtimeRoot, dir string) (_ *Project, err error) {
	defer conceal(runtimeRoot, &err)
	const next = "它在專案目錄的路徑中，請使用者更改目錄名稱後再執行"
	entered, err := EnteredPath("", dir, next)
	if err != nil {
		return nil, err
	}
	p, err := identifyProject(runtimeRoot, entered)
	if err != nil {
		return nil, err
	}
	// 工作樹的主要位置由 Git 提供，不在輸入的路徑中。
	if err := explicitSecret(p.at.Git, next); err != nil {
		return nil, err
	}
	return p, nil
}

// identifyProject 不檢查路徑，只供不使用名稱與位置的讀取，必讀的規則才不會因目錄名稱而缺少。
func identifyProject(runtimeRoot, dir string) (*Project, error) {
	config, dataRoot, err := openLibrary(runtimeRoot)
	if err != nil {
		return nil, err
	}
	locations, err := projectLocations(config)
	if err != nil {
		return nil, err
	}
	settings := strictSettings(config)
	overviews, broken, err := loadOverviews(dataRoot)
	if err != nil {
		return nil, settings.unreadableOverview(dataRoot, err)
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
		return nil, fmt.Errorf("%s 不是目錄", dir)
	}

	p := &Project{settings: settings, dataRoot: dataRoot}
	if p.Root, p.at, err = findRoot(dir, locations); err != nil {
		return nil, err
	}
	p.Name = filepath.Base(p.at.Root)

	previous := ""
	if i := slices.IndexFunc(locations, p.at.matches); i >= 0 {
		previous = locations[i].Project
		if o := overviewOf(overviews, previous); o == nil || p.agreesWith(o.Sources) {
			p.ID, p.Overview, p.mapped = previous, o, true
			return p, nil
		}
	}

	current := p.evidence()
	var matches []string
	for _, o := range overviews {
		if o.afterPEM {
			p.Candidates = append(p.Candidates, "檔案內有 PEM 的起始標記，不能排除標記之後是同一專案。"+maskedAdvice+"："+settings.file(dataRoot, o.Path))
			continue
		}
		id := projectOf(o.Entry)
		reason := ""
		evidence := compareEvidence(o.Sources, current)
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
		if id == previous {
			reason = "此位置先前屬於它，但 Git 紀錄已不同"
		}
		if reason != "" {
			p.Candidates = append(p.Candidates, reason+"："+o.label())
		}
	}
	if len(matches) == 1 {
		p.ID, p.Overview, p.Candidates = matches[0], overviewOf(overviews, matches[0]), nil
		return p, nil
	}
	for _, path := range broken {
		p.Candidates = append(p.Candidates, "概覽無法讀取或註解無法解析，不能排除是同一專案："+settings.file(dataRoot, path))
	}
	return p, nil
}

// FindProject 以識別取得概覽，並找出它在本機的位置。
func FindProject(runtimeRoot, id string) (_ *Project, err error) {
	defer conceal(runtimeRoot, &err)
	config, dataRoot, err := openLibrary(runtimeRoot)
	if err != nil {
		return nil, err
	}
	locations, err := projectLocations(config)
	if err != nil {
		return nil, err
	}
	for _, l := range slices.Backward(locations) {
		if l.Project != id {
			continue
		}
		// 位置可能已換成別的專案，重新辨識後才採用。
		if p, err := IdentifyProject(runtimeRoot, l.Root); err == nil && p.ID == id {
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
	if dataRoot, err = ConnectedDataRoot(runtimeRoot); err != nil {
		return nil, "", err
	}
	if dataRoot == "" {
		return nil, "", errors.New("尚未接入記憶庫，請先執行 munin memory-init")
	}
	// Requirement 可只記錄位置而不啟用 Memory。
	var enabled bool
	if err := ReadConfigKey(runtimeRoot, keyMemoryEnabled, &enabled); err != nil {
		return nil, "", err
	}
	if !enabled {
		return nil, "", errors.New("尚未啟用 Memory，請先執行 munin memory-init")
	}
	if info, err := os.Stat(dataRoot); err != nil || !info.IsDir() {
		return nil, "", fmt.Errorf("記憶庫 %s 目前無法讀取", dataRoot)
	}
	config, err = readConfig(runtimeRoot)
	return config, dataRoot, err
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

// rememberLocation 記錄目前位置屬於 p.ID，取代同一位置的舊紀錄。
func (p *Project) rememberLocation(runtimeRoot string) error {
	p.at.Project = p.ID
	return UpdateConfig(runtimeRoot, func(config map[string]json.RawMessage) error {
		locations, err := projectLocations(config)
		if err != nil || slices.Contains(locations, p.at) {
			return err
		}
		locations = append(slices.DeleteFunc(locations, p.at.matches), p.at)
		config[keyProjectLocations], err = json.Marshal(locations)
		return err
	})
}

func (l location) matches(other location) bool {
	return l.Git != "" && other.Git != "" && samePath(l.Git, other.Git) || samePath(l.Root, other.Root)
}

func hasLocalRoot(locations []location, id string) bool {
	return slices.ContainsFunc(locations, func(l location) bool {
		_, err := os.Stat(l.Root)
		return l.Project == id && err == nil
	})
}

// hasMovedAway 表示本機登記過這個專案，但原位置已全部不存在。
func hasMovedAway(locations []location, id string) bool {
	known := slices.ContainsFunc(locations, func(l location) bool { return l.Project == id })
	return known && !hasLocalRoot(locations, id)
}

// findRoot 往上找最近的 Git 工作樹或已登記的目錄，都沒有時以 dir 本身為專案。
func findRoot(dir string, locations []location) (string, location, error) {
	for at := dir; ; at = filepath.Dir(at) {
		if hasGit(at) {
			out, err := git(at, "rev-parse", "--git-common-dir")
			if err != nil || len(out) != 1 {
				return "", location{}, fmt.Errorf("無法讀取 %s 的 Git 資料，不能辨識專案：%v", at, err)
			}
			common := filepath.FromSlash(out[0])
			if !filepath.IsAbs(common) {
				common = filepath.Join(at, common)
			}
			common = realPath(common)
			main := at
			if filepath.Base(common) == ".git" {
				main = filepath.Dir(common)
			}
			return at, location{Root: main, Git: common}, nil
		}
		if slices.ContainsFunc(locations, func(l location) bool { return samePath(l.Root, at) }) {
			return at, location{Root: at}, nil
		}
		if at == filepath.Dir(at) {
			return dir, location{Root: dir}, nil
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
		data, err := os.ReadFile(full(file.name))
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
			if e.Kind == "overview" && projectOf(e) != "" {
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
	cause := file.err
	if failed := (*fs.PathError)(nil); errors.As(cause, &failed) {
		cause = failed.Err // 原本的訊息含完整路徑
	}
	return fmt.Errorf("無法確認這個專案是否已有概覽，未變更任何資料。請使用者檢查下列檔案或目錄的讀取權限，修正後再執行：%s：%w",
		s.file(dataRoot, filepath.Join(dataRoot, filepath.FromSlash(file.name))), cause)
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
