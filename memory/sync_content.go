package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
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
	classOther    syncClass = iota // 不認得的檔案，Munin 不提交，也不移除使用者自己的追蹤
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

// syncPolicy 是一次同步的授權與內容選擇，提交前與推送前使用同一份檢查。
type syncPolicy struct {
	access        *Access
	content       string
	memoryEnabled bool
	private       []string        // 本機限定條目的識別，以及本機限定檔案相對於記憶庫的路徑
	privateIDs    map[string]bool // 其中的識別
	local         []string        // 這台電腦的路徑
}

func openSyncPolicy(runtimeRoot, dataRoot string, access *Access) (*syncPolicy, error) {
	p := &syncPolicy{access: access, privateIDs: map[string]bool{}}
	var err error
	if p.content, _, err = access.Preference("sync_content", contentStandard); err != nil {
		return nil, err
	}
	if !slices.Contains([]string{contentStandard, contentMemoryOnly, contentWithHistory}, p.content) {
		return nil, InvalidInput(fmt.Sprintf("同步內容 %q 無效，須為 standard、memory-only 或 with-history", p.content)) // 不退回較寬的預設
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
	// 最上層目錄（例如 /tmp）不足以識別這台電腦。
	p.local = slices.DeleteFunc(p.local, func(dir string) bool {
		return dir == "" || filepath.Dir(filepath.Dir(dir)) == filepath.Dir(dir)
	})

	files, _, _ := markdownFiles(dataRoot)
	for _, f := range files {
		if !namedPrivate(f.name) && !namedPrivate(f.real) {
			continue
		}
		if namedPrivate(f.name) {
			p.private = append(p.private, f.name)
		}
		data, err := os.ReadFile(filepath.Join(dataRoot, filepath.FromSlash(f.name)))
		if err != nil {
			return nil, fmt.Errorf("無法讀取本機限定的內容，不能確認可同步的檔案是否引用它：%w", err)
		}
		for _, e := range ParseDocument(data).Entries() {
			if !p.privateIDs[e.ID] {
				p.private, p.privateIDs[e.ID] = append(p.private, e.ID), true
			}
		}
	}
	return p, nil
}

// includes 判斷這類內容是否在使用者選擇的同步內容內。
func (p *syncPolicy) includes(name string, data []byte) bool {
	switch class := classify(name); class {
	case classIgnore:
		return true
	case classPortable:
		return p.content != contentMemoryOnly
	case classFormal:
		return p.memoryEnabled
	case classDaily:
		return p.memoryEnabled && p.content != contentMemoryOnly
	case classHistory:
		return p.memoryEnabled && (p.content == contentWithHistory || p.content == contentStandard && isHistoryIndex(data))
	}
	return false
}

// isHistoryIndex 表示檔案只含 history 條目與檔案標題。其他內容視為歷史原文，須使用者另外選擇才同步。
func isHistoryIndex(data []byte) bool {
	for _, s := range ParseDocument(data).sections {
		if s.entry != nil && foldTag(s.entry.Kind) == "history" {
			continue
		}
		if _, _, body := handwritten(s.raw); s.entry != nil || s.broken || body != "" {
			return false
		}
	}
	return true
}

// heldReason 是一個檔案不能提交的原因。
type heldReason struct {
	text       string
	leak       bool // 內容不得離開這台電腦。其他原因只是無法核對
	restricted bool // 授權限制，不列出檔名
}

var (
	// homePath 是任何電腦的使用者目錄，涵蓋 Linux、macOS、Windows 與 WSL 的寫法。
	homePath      = regexp.MustCompile(`(?:^|[^\w.~-])(?:/(?:home|Users)/|/mnt/[a-z]/(?i:users)/|[A-Za-z]:[\\/]+(?i:users)[\\/]+)[\p{L}\w]`)
	conflictMarks = regexp.MustCompile(`(?m)^(<<<<<<<|>>>>>>>) `)
)

// problem 檢查一個檔案的內容能否離開這台電腦，可以時為 nil。任一筆條目不允許，整個檔案就不能提交。
func (p *syncPolicy) problem(name string, data []byte) *heldReason {
	text, class := string(data), classify(name)
	leak := func(text string) *heldReason { return &heldReason{text: text, leak: true} }
	switch {
	case class == classNever:
		return leak("屬於本機限定、執行狀態或憑證檔")
	case explicitSecret(name, "") != nil || explicitSecret(text, "") != nil:
		return leak("疑似含憑證")
	case homePath.MatchString(name+"\n"+text) || slices.ContainsFunc(p.local, func(dir string) bool {
		return strings.Contains(text, dir) || strings.Contains(text, strings.ReplaceAll(dir, `\`, `\\`)) // JSON 會跳脫反斜線
	}):
		return leak("含這台電腦或使用者目錄的路徑")
	case class == classOther:
		return nil
	case !utf8.Valid(data):
		return leak("不是 UTF-8 文字，無法檢查")
	case slices.ContainsFunc(p.private, func(ref string) bool { return strings.Contains(text, ref) }):
		return leak("引用本機限定的內容")
	case conflictMarks.MatchString(text):
		return &heldReason{text: "含未處理的 Git 衝突標記"}
	}
	restricted := func(scope []string) *heldReason {
		if err := p.access.Check(Sync, Resource{Path: filepath.FromSlash(name), Scope: scope}); err != nil {
			return &heldReason{err.Error(), true, true}
		}
		return nil
	}
	if class.markdown() {
		file, doc := markdown{name, name}, ParseDocument(data)
		for _, s := range doc.sections {
			e := placeOf(file)
			if s.entry != nil {
				e = judge(file, *s.entry)
				if (StoredEntry{e, name}).Withheld() != "" {
					return leak("疑似含憑證")
				}
			}
			if held := restricted(e.Scope); held != nil {
				return held
			}
		}
		if doc.Broken() {
			return &heldReason{text: "條目註解無法解析，不能核對授權範圍"}
		}
		return nil
	}
	if held := restricted(nil); held != nil {
		return held
	}
	switch path.Ext(name) {
	case ".json":
		var file map[string]json.RawMessage
		var projects map[string]json.RawMessage
		if err := json.Unmarshal(data, &file); err != nil || decodeKey(file, keyProjectPreferences, &projects) != nil {
			return &heldReason{text: "格式無法解析"}
		}
		if name == settingsFile {
			for id := range projects {
				if held := restricted([]string{scopeProject + id}); held != nil {
					return held
				}
			}
		}
	case ".yaml":
		var file map[string]any
		if yaml.Unmarshal(data, &file) != nil {
			return &heldReason{text: "格式無法解析"}
		}
	}
	return nil
}

// blocks 是一個檔案的某個版本不能推送的原因，包含提交之後才改窄的同步內容。
func (p *syncPolicy) blocks(name string, data []byte) *heldReason {
	if reason := p.problem(name, data); reason != nil && reason.leak {
		return reason
	}
	if classify(name).syncable() && !p.includes(name, data) {
		return &heldReason{text: "不在目前選擇的同步內容內"}
	}
	return nil
}

// workFile 是記憶庫中可能同步的一個檔案。
type workFile struct {
	data []byte
	held *heldReason // 無法讀取或不是一般檔案
}

// readWork 讀取記憶庫目前的內容。tracked 中讀不到的檔案不會被當成已刪除。others 是不認得的檔案數。
func readWork(root string, tracked gitTree) (files map[string]workFile, others int, err error) {
	files = map[string]workFile{}
	unreadable, link := &heldReason{text: "無法讀取"}, &heldReason{text: "是連結，只同步實際的檔案"}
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
		case class == classNever && (err != nil || d.IsDir()):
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
