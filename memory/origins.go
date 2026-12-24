package memory

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// 一筆內容受到的限制，是它自己的加上每個來源的，一路傳到底。
// 這裡只看條目，不依賴 Git，保存、讀取與同步都能使用。

// limit 由寬到嚴。
type limit int

const (
	unlimited limit = iota
	localOnly       // 只能留在這台電腦
	forbidden       // 授權不允許，也不能說出位置
)

// origin 是可以被引用的一筆內容。own 是它自己的限制，尚未加上來源的。
type origin struct {
	path, id string
	sources  []string
	own      limit
}

// origins 是受限的識別與檔案，都已由 plainSource 整理。零值表示沒有任何限制。
type origins struct {
	limits  map[string]limit
	longest int
}

// ownLimit 是條目自己的範圍，以及來源直接寫出的專案、帳號、AI 與環境的限制。Sync 與 Read 只需要可讀，Write 需要可寫。
func (a *Access) ownLimit(op Operation, e Entry) limit {
	need := ReadOnly
	if op == Write {
		need = ReadWrite
	}
	scope := slices.Clone(e.Scope)
	for _, source := range e.Sources {
		scope = append(scope, sourceOwners(source)...)
	}
	if a.scopeLevel(scope) < need {
		return forbidden
	}
	return unlimited
}

// traceOrigins 沿著來源把限制傳到底，不限層數，互相引用也會結束。seen 須包含這台看得到的全部內容，含 private/。
func traceOrigins(seen []origin) origins {
	known, longest := map[string]bool{}, 0
	names := make([][]string, len(seen))
	for i, one := range seen {
		for _, name := range []string{one.path, one.id} {
			if name = plainSource(name); name != "" {
				names[i], known[name], longest = append(names[i], name), true, max(longest, len(name))
			}
		}
	}
	found := map[string]limit{}
	cited := make([][]string, len(seen))
	for i, one := range seen {
		for _, source := range one.sources {
			for name := range phrases(source, longest) {
				if known[name] {
					cited[i] = append(cited[i], name)
				}
			}
		}
	}
	for again := true; again; { // 限制只會變嚴，因此一定會停
		again = false
		for i, one := range seen {
			level := one.own
			for _, name := range cited[i] {
				level = max(level, found[name])
			}
			for _, name := range names[i] {
				if level > found[name] {
					found[name], again = level, true
				}
			}
		}
	}
	return origins{found, longest}
}

// of 是這些來源加起來的限制。
func (o origins) of(sources []string) (level limit) {
	if len(o.limits) == 0 {
		return unlimited
	}
	for _, source := range sources {
		for name := range phrases(source, o.longest) {
			level = max(level, o.limits[name])
		}
	}
	return level
}

// plainSource 讓同一個識別或位置的不同寫法相同：全形、大小寫、反斜線與重複的斜線。
func plainSource(text string) string {
	return plainReference(strings.TrimSpace(normalizeWidth(text)))
}

// sourceForms 是一個來源整理後的文字。另有一份解開 ./、../ 與結尾的斜線，原本的也保留，因為無法得知路徑到哪裡為止。
func sourceForms(source string) []string {
	text := plainSource(source)
	kind, target, found := strings.Cut(text, ":")
	if !found {
		kind, target = "", text
	}
	target, _, _ = strings.Cut(target, "#")
	return []string{text, kind + ":" + path.Clean(strings.TrimSpace(target))}
}

// phrases 列出來源中可能是識別或檔案的每一段文字，前後都不是英數字、- 或 _，長度不超過 longest。
func phrases(source string, longest int) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		word := func(c byte) bool {
			return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
		}
		for _, text := range sourceForms(source) {
			for start := range text {
				if start > 0 && word(text[start-1]) {
					continue
				}
				for end := start + 1; end <= min(len(text), start+longest); end++ {
					if (end == len(text) || !word(text[end])) && !yield(text[start:end]) {
						return
					}
				}
			}
		}
	}
}

var (
	projectMention = regexp.MustCompile(`p-[0-9a-f]{16}`)
	ownerMention   = regexp.MustCompile(`\b(` + strings.Join(limitKinds, "|") + `)\s*:\s*`)
)

// mentionedProjects 是文字中出現的專案識別，寫成範圍標籤。
func mentionedProjects(text string) (tags []string) {
	for _, id := range projectMention.FindAllString(strings.ToLower(text), -1) {
		tags = append(tags, scopeProject+id)
	}
	return tags
}

// sourceOwners 列出一個來源可能屬於的對象，寫成範圍標籤，供 scopeLevel 以相同的規則核對。
// 識別本身可以含 /，無法得知到哪裡為止，因此每個可能的結尾都列入，寧可多擋。
func sourceOwners(source string) (tags []string) {
	for _, text := range append(sourceForms(source), foldTag(source)) {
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
