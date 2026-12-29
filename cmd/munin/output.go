package main

import (
	"cmp"
	"errors"
	"io"
	"strings"

	"milktea-munin/ai-platforms/claude"
	"milktea-munin/memory"
)

// maskedOutput 是記憶、專案與設定命令，以及啟動 Hook 唯一的輸出出口。命令結束後才遮蔽明確的憑證，並依原本的順序寫出，
// 標示詞與值分在不同次寫入時也能認出。各命令只需決定顯示什麼，新增的輸出不需另外處理。
type maskedOutput struct {
	to   []io.Writer
	text []string
	err  error // 第一次無法送出的原因
}

// maskSecrets 表示命令的輸出須經過 maskedOutput，未知命令的提示也算。
// 其他命令不輸出記憶內容，由各自的模組處理。
func maskSecrets(name string) bool {
	_, known := commands[name]
	return !known || strings.HasPrefix(name, "memory-") || strings.HasPrefix(name, "project-") ||
		name == "settings" || name == "keeper-status" || name == "keeper-done" || name == claude.SessionCommand // 後者轉送 memory-read 的輸出
}

func (m *maskedOutput) stream(to io.Writer) io.Writer { return maskedStream{m, to} }

// flush 遮蔽並送出目前的輸出，回傳確實送到 seen 的文字與這一次的錯誤。之後的輸出另外遮蔽。
func (m *maskedOutput) flush(seen io.Writer) (sent string, err error) {
	for i, text := range m.text {
		text = memory.MaskSecrets(text)
		if _, failed := io.WriteString(m.to[i], text); failed != nil {
			err = errors.Join(err, failed)
		} else if m.to[i] == seen {
			sent += text
		}
	}
	m.to, m.text, m.err = nil, nil, cmp.Or(m.err, err)
	return sent, err
}

// deliver 寫入 text，連同先前暫存的內容一起送出，回傳使用者實際看得到的文字。寫入 maskedStream 成功只表示已暫存，
// 送出後也可能已被前面的內容連帶遮蔽。因此要記下「已告知」的命令，只能記通知的文字完整出現在 sent 的項目。
func deliver(w io.Writer, text string) (sent string, err error) {
	if text != "" {
		if _, err = io.WriteString(w, text); err != nil {
			return "", err
		}
	}
	if s, ok := w.(maskedStream); ok {
		return s.flush(s.target)
	}
	return text, nil
}

type maskedStream struct {
	*maskedOutput
	target io.Writer
}

func (s maskedStream) Write(p []byte) (int, error) {
	if last := len(s.to) - 1; last >= 0 && s.to[last] == s.target {
		s.text[last] += string(p)
	} else {
		s.to, s.text = append(s.to, s.target), append(s.text, string(p))
	}
	return len(p), nil
}
