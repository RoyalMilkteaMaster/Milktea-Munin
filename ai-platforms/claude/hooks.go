package claude

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// SessionCommand 是啟動 Hook 執行的 munin 命令，也用來辨認哪些 Hook 屬於 Munin。
const SessionCommand = "claude-session-start"

// muninPath 讓其他程式的同名子命令不被當成 Munin 的 Hook。程式搬移過時仍認得舊位置。
var muninPath = regexp.MustCompile(`(^|[/\\])munin(\.exe)?$`)

type hook struct {
	Type    string   `json:"type"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Timeout int      `json:"timeout,omitempty"`
	Async   bool     `json:"async,omitempty"`
}

type hookGroup struct {
	Matcher string `json:"matcher"`
	Hooks   []hook `json:"hooks"`
}

// object 是保留鍵順序的 JSON 物件，改寫時不重排使用者的設定。
type object []member

type member struct {
	key   string
	value json.RawMessage
}

func (o *object) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return errors.New("不是 JSON 物件")
	}
	*o = nil
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		m := member{key: key.(string)} // 物件的鍵一定是字串
		if err := decoder.Decode(&m.value); err != nil {
			return err
		}
		*o = append(*o, m)
	}
	return nil
}

// bytes 不經 json.Marshal，避免把使用者內容中的 & 與 < 改寫成跳脫字元。
func (o object) bytes() []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		key, _ := json.Marshal(m.key)
		b.Write(key)
		b.WriteByte(':')
		b.Write(m.value)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// get 把一個鍵讀入 into，沒有該鍵時不變更 into。
func (o object) get(key string, into any) error {
	i := slices.IndexFunc(o, func(m member) bool { return m.key == key })
	if i < 0 {
		return nil
	}
	if err := json.Unmarshal(o[i].value, into); err != nil {
		return fmt.Errorf("%s 的格式不符，未變更：%w", key, err)
	}
	return nil
}

func (o *object) set(key string, value json.RawMessage) {
	if i := slices.IndexFunc(*o, func(m member) bool { return m.key == key }); i >= 0 {
		(*o)[i].value = value
		return
	}
	*o = append(*o, member{key, value})
}

// addHooks 加入或更新 Munin 的啟動 Hook，已是最新時原樣回傳。
func addHooks(current []byte, munin string) (data []byte, disabled bool, err error) {
	var settings, hooks object
	var groups []json.RawMessage
	if len(bytes.TrimSpace(current)) > 0 {
		if err := json.Unmarshal(current, &settings); err != nil {
			return nil, false, fmt.Errorf("設定無法解析，未變更：%w", err)
		}
	}
	if err := errors.Join(settings.get("disableAllHooks", &disabled), settings.get("hooks", &hooks), hooks.get("SessionStart", &groups)); err != nil {
		return nil, false, err
	}

	// 恢復、壓縮與分支的對話已有背景，不重送。版本檢查在背景執行，不延後對話。
	wanted, err := json.Marshal(hookGroup{"startup|clear", []hook{
		{Type: "command", Command: munin, Args: []string{SessionCommand}, Timeout: 20},
		{Type: "command", Command: munin, Args: []string{SessionCommand, "--check-update"}, Async: true},
	}})
	if err != nil {
		return nil, false, err
	}
	var kept []json.RawMessage
	found, same := 0, false
	for _, raw := range groups {
		rest, mine, err := withoutOurs(raw)
		if err != nil {
			return nil, false, err
		}
		if !mine {
			kept = append(kept, raw)
			continue
		}
		var compact bytes.Buffer
		found, same = found+1, json.Compact(&compact, raw) == nil && bytes.Equal(compact.Bytes(), wanted)
		if rest != nil {
			kept = append(kept, rest)
		}
	}
	if found == 1 && same {
		return current, disabled, nil
	}
	hooks.set("SessionStart", array(append(kept, wanted)))
	settings.set("hooks", hooks.bytes())
	var out bytes.Buffer
	if err := json.Indent(&out, settings.bytes(), "", "  "); err != nil {
		return nil, false, err
	}
	out.WriteByte('\n')
	return out.Bytes(), disabled, nil
}

// withoutOurs 移除一組 Hook 中屬於 Munin 的項目，沒有其他項目時 rest 為 nil。
func withoutOurs(raw json.RawMessage) (rest json.RawMessage, mine bool, err error) {
	var group object
	var entries, others []json.RawMessage
	if err := json.Unmarshal(raw, &group); err != nil {
		return nil, false, fmt.Errorf("SessionStart 的格式不符，未變更：%w", err)
	}
	if err := group.get("hooks", &entries); err != nil {
		return nil, false, err
	}
	for _, entry := range entries {
		var h hook
		if json.Unmarshal(entry, &h) == nil && len(h.Args) > 0 && h.Args[0] == SessionCommand && muninPath.MatchString(h.Command) {
			mine = true
		} else {
			others = append(others, entry)
		}
	}
	if len(others) == 0 {
		return nil, mine, nil
	}
	group.set("hooks", array(others))
	return group.bytes(), mine, nil
}

// array 與 object.bytes 相同，不改寫使用者內容的跳脫方式。
func array(items []json.RawMessage) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(item)
	}
	b.WriteByte(']')
	return b.Bytes()
}
