package memory

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const keyImportSources = "import_sources"

// ImportRange 是匯入的範圍，空的欄位表示不限。
type ImportRange struct {
	Since    string   `json:"since,omitempty"` // YYYY-MM-DD，包含當日
	Until    string   `json:"until,omitempty"`
	Projects []string `json:"projects,omitempty"`
}

// ImportSource 是使用者授權讀取的一個來源與範圍，只存在這台電腦的 config.json。
type ImportSource struct {
	Format  string `json:"format"`
	Path    string `json:"path"`
	Account string `json:"account,omitempty"` // 使用者指明的帳號識別，位於已接入的設定目錄時以登記為準
	ImportRange
}

// ID 只供在這台電腦指明來源。
func (s ImportSource) ID() string { return shortHash(s.Format, s.Path)[:8] }

// Chats 表示這個來源提供對話，只有對話有主題。
func (s ImportSource) Chats() bool { return importFormats[s.Format].chats }

// Name 是來源種類的顯示名稱。
func (s ImportSource) Name() string { return cmp.Or(importFormats[s.Format].name, s.Format) }

// importFormat 是一種可讀取的來源。各格式依公開說明推定，有沒有以真實資料驗證見 docs/memory-import.md。
type importFormat struct {
	name, ai string
	chats    bool     // 歷史對話，依歷史設定處理。其他是原生記憶或文件
	folders  []string // 平台設定目錄內的標準位置，供偵測使用
	read     func(*sourceReader) error
}

// importFormats 是讀取來源的接縫，新增來源只需加上一列。
var importFormats map[string]importFormat

func init() {
	importFormats = map[string]importFormat{
		"claude-memory":   {"Claude Code 原生記憶", "claude", false, []string{"projects"}, readClaudeMemory},
		"codex-memory":    {"Codex 原生記憶", "codex", false, []string{"memories", "memories_v2"}, readCodexMemory},
		"claude-sessions": {"Claude Code 對話", "claude", true, []string{"projects"}, readClaudeSessions},
		"codex-sessions":  {"Codex 對話", "codex", true, []string{"sessions", "archived_sessions"}, readCodexSessions},
		"orca-claude":     {"ORCA 管理的 Claude Code 對話", "claude", true, nil, readClaudeSessions},
		"orca-codex":      {"ORCA 管理的 Codex 對話", "codex", true, nil, readCodexSessions},
		"chatgpt-export":  {"ChatGPT 匯出檔", "chatgpt", true, nil, readChatGPTExport},
		"claude-export":   {"Claude 匯出檔", "claude", true, nil, readClaudeExport},
		"document":        {"指定文件", None, false, nil, readDocument},
	}
}

// ImportFormats 依名稱列出可用的來源種類。
func ImportFormats() []string {
	var names []string
	for name := range importFormats {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// ImportSources 列出已授權的來源，以及在平台標準位置偵測到、尚未授權的來源。後者只確認目錄存在，不讀取內容。
func ImportSources(home, runtimeRoot string) (allowed, found []ImportSource, err error) {
	config, err := readConfig(runtimeRoot)
	if err != nil {
		return nil, nil, err
	}
	if allowed, err = importSources(config); err != nil {
		return nil, nil, err
	}
	var accounts map[string]string
	if err := decodeKey(config, keyConnectedAccounts, &accounts); err != nil {
		return nil, nil, err
	}
	for _, format := range ImportFormats() {
		f := importFormats[format]
		if len(f.folders) == 0 {
			continue
		}
		platform := platforms[slices.IndexFunc(platforms, func(p platform) bool { return strings.TrimPrefix(p.folder, ".") == f.ai })]
		folders := []string{filepath.Join(home, platform.folder)}
		if custom := os.Getenv(platform.homeVar); filepath.IsAbs(custom) {
			folders = append(folders, custom)
		}
		for folder := range accounts {
			if hasMarker(filepath.Join(folder, platform.guidance)) {
				folders = append(folders, folder)
			}
		}
		slices.Sort(folders)
		for _, folder := range folders {
			for _, sub := range f.folders {
				s := ImportSource{Format: format, Path: filepath.Join(folder, sub)}
				same := func(other ImportSource) bool { return other.Format == format && samePath(other.Path, s.Path) }
				if info, err := os.Stat(s.Path); err == nil && info.IsDir() && !slices.ContainsFunc(allowed, same) && !slices.ContainsFunc(found, same) {
					found = append(found, s)
				}
			}
		}
	}
	return allowed, found, nil
}

func importSources(config map[string]json.RawMessage) (sources []ImportSource, err error) {
	return sources, decodeKey(config, keyImportSources, &sources)
}

// AllowImportSource 授權一個來源或改變它的範圍，須由使用者本人確認。
func AllowImportSource(runtimeRoot string, s ImportSource, confirmed bool) (err error) {
	defer conceal(runtimeRoot, &err)
	if _, _, err := openLibrary(runtimeRoot); err != nil {
		return err
	}
	if _, ok := importFormats[s.Format]; !ok {
		return InvalidInput("來源種類須為 " + strings.Join(ImportFormats(), "、"))
	}
	if err := s.validate(); err != nil {
		return err
	}
	// 整理路徑可能拆開或去除憑證，因此先檢查原值。
	const next = "它在來源位置或帳號中，請改用不含憑證的名稱"
	if err := explicitSecret(s.Path+"\n"+s.Account, next); err != nil {
		return err
	}
	if !filepath.IsAbs(s.Path) {
		return InvalidInput("來源位置須為完整路徑")
	}
	path, err := EnteredPath("", s.Path, next)
	if err != nil {
		return err
	}
	s.Path = path
	if _, err := os.Stat(s.Path); err != nil {
		return InvalidInput("找不到或無法讀取這個來源位置")
	}
	for _, id := range s.Projects {
		if _, err := FindProject(runtimeRoot, id); err != nil {
			return err
		}
	}
	return UpdateConfig(runtimeRoot, func(config map[string]json.RawMessage) error {
		var dataRoot string
		if err := decodeKey(config, keyDataRoot, &dataRoot); err != nil {
			return err
		}
		if contains(dataRoot, s.Path) || contains(runtimeRoot, s.Path) {
			return InvalidInput("這是 Munin 自己的資料，不能當成匯入來源")
		}
		sources, err := importSources(config)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(sources, func(other ImportSource) bool { return other.ID() == s.ID() })
		if i >= 0 && sources[i].Account == s.Account && sources[i].ImportRange.equal(s.ImportRange) {
			return nil
		}
		if !confirmed {
			question := fmt.Sprintf("是否由你本人授權 Munin 讀取%s？範圍：%s。\n位置：%s", s.Name(), s.ImportRange, strictSettings(config).entered(s.Path))
			if s.Format != "document" {
				question += "\n注意：隨拋聊天只依環境標識、指定的工作目錄與 Munin 的紀錄辨識，沒有這些依據的隨拋內容無法辨識，會一併讀取"
			}
			return &NeedsConfirmation{question}
		}
		account := sourceAccount(runtimeRoot, s)
		for _, other := range sources { // 同一個位置先前以另一個帳號或帳號不明授權，也可能是另一種來源
			if was := sourceAccount(runtimeRoot, other); was != account && importFormats[other.Format].ai == importFormats[s.Format].ai {
				path := s.Path
				if contains(s.Path, other.Path) {
					path = other.Path
				} else if !contains(other.Path, s.Path) {
					continue
				}
				if err := keepAccount(config, path, was, account); err != nil {
					return err
				}
			}
		}
		if i >= 0 {
			sources[i] = s
		} else {
			sources = append(sources, s)
		}
		config[keyImportSources], err = json.Marshal(sources)
		return err
	})
}

// RemoveImportSource 撤回授權，之後不再讀取。已匯入的記憶與索引不受影響。
func RemoveImportSource(runtimeRoot, id string) (err error) {
	defer conceal(runtimeRoot, &err)
	return UpdateConfig(runtimeRoot, func(config map[string]json.RawMessage) error {
		sources, err := importSources(config)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(sources, func(s ImportSource) bool { return s.ID() == id })
		if i < 0 {
			return InvalidInput("沒有這個已授權的來源，執行 munin memory-import-source 可查看識別")
		}
		if importFormats[sources[i].Format].ai != None { // 之後可能以另一個帳號重新授權
			if err := keepAccount(config, sources[i].Path, sourceAccount(runtimeRoot, sources[i]), ""); err != nil {
				return err
			}
		}
		rest := slices.Delete(sources, i, i+1)
		config[keyImportSources], err = json.Marshal(rest)
		return err
	})
}

func (r ImportRange) equal(other ImportRange) bool {
	return r.Since == other.Since && r.Until == other.Until && slices.Equal(r.Projects, other.Projects)
}

func (r ImportRange) validate() error {
	for _, day := range []string{r.Since, r.Until} {
		if _, err := time.Parse(time.DateOnly, day); day != "" && err != nil {
			return InvalidInput("日期格式為 YYYY-MM-DD")
		}
	}
	return nil
}

// covers 判斷時間是否在範圍內。限定日期時，時間不明的內容不算在內。
func (r ImportRange) covers(t time.Time) bool {
	if t.IsZero() {
		return r.Since == "" && r.Until == ""
	}
	day := t.Local().Format(time.DateOnly)
	return day >= r.Since && (r.Until == "" || day <= r.Until)
}

// coversProjects 要求來源涉及的每個專案都在範圍內。
func (r ImportRange) coversProjects(projects []string) bool {
	return len(r.Projects) == 0 || !slices.ContainsFunc(projects, func(id string) bool { return !slices.Contains(r.Projects, id) })
}

func (r ImportRange) String() string {
	var parts []string
	if r.Since != "" {
		parts = append(parts, r.Since+" 起")
	}
	if r.Until != "" {
		parts = append(parts, "到 "+r.Until)
	}
	if len(r.Projects) > 0 {
		parts = append(parts, "專案 "+strings.Join(r.Projects, "、"))
	}
	return cmp.Or(strings.Join(parts, "，"), "全部日期與專案")
}

// sourceAccount 回傳來源所屬的帳號識別，無法確認時為空字串，會套用最嚴的帳號限制。
func sourceAccount(runtimeRoot string, s ImportSource) string {
	ai := importFormats[s.Format].ai
	if ai == None {
		return None
	}
	for _, p := range platforms {
		if strings.TrimPrefix(p.folder, ".") != ai {
			continue
		}
		for folder := realPath(s.Path); folder != filepath.Dir(folder); folder = filepath.Dir(folder) {
			if account := ConnectedAccount(runtimeRoot, filepath.Join(folder, p.guidance)); account != "" {
				return account
			}
		}
	}
	return s.Account
}
