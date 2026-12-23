package memory

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// machinePath 是只在特定電腦成立的絕對路徑，涵蓋 Linux、macOS、Windows、WSL 與網路分享。
var machinePath = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_.~/\\-]|\p{Han})(?:file:/|/(?:home|users|root|mnt|tmp)/|[a-z]:[\\/]|\\\\[\w.$-]+\\)`)

// HasMachinePath 表示文字含機器路徑，或含 local 中的目錄。記憶、可攜需求與同步共用這一份規則。
func HasMachinePath(text string, local ...string) bool {
	return machinePath.MatchString(text) || slices.ContainsFunc(local, func(dir string) bool {
		// 最上層目錄（例如 /tmp）不足以識別這台電腦。
		return dir != "" && filepath.Dir(filepath.Dir(dir)) != filepath.Dir(dir) && strings.Contains(text, dir)
	})
}
