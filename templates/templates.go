// Package templates 收錄可公開的空白範本，不得包含任何個人內容。
package templates

import "embed"

// AgentsMemory 是新記憶庫的根文件，位於 agents-memory/ 之下。
//
//go:embed agents-memory/*.md
var AgentsMemory embed.FS

// MemoryGuidance 是平台接入放進全域指引 Munin 區段的記憶讀取規則。
//
//go:embed memory-guidance.md
var MemoryGuidance string
