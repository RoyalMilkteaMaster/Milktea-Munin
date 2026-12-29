package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"milktea-munin/memory"
)

const (
	stateDir  = "keeper"
	stateFile = "state.json"

	logRetention = 180 * 24 * time.Hour
	logMaxBytes  = 256 << 10
)

// 維護工作的結果。
const (
	Idle    = "idle"     // 無待辦
	Done    = "done"     // 已完成
	Pending = "pending"  // 有事項待使用者決定
	NeedsAI = "needs-ai" // 程式無法判斷，等待 AI
	Failed  = "failed"   // 未完成，下次喚醒重試
)

var resultText = map[string]string{
	"": "尚未執行", Idle: "無待辦", Done: "已完成", Pending: "待決", NeedsAI: "待 AI 判斷", Failed: "未完成",
}

// ResultText 回傳結果的顯示文字，空字串表示尚未執行。
func ResultText(result string) string { return resultText[result] }

// TaskState 是一項工作在這台設備的執行結果。
type TaskState struct {
	LastRun     time.Time `json:"last_run,omitzero"` // 最近一次處理完畢，失敗時不更新
	Result      string    `json:"result,omitempty"`
	Error       string    `json:"error,omitempty"`      // 錯誤類別，不含錯誤原文
	Decisions   int       `json:"decisions,omitempty"`  // 待使用者決定的數量
	Unfinished  int       `json:"unfinished,omitempty"` // 沒有完成的安全核對
	AIRequested time.Time `json:"ai_requested,omitzero"`
	// Items 是待決事項的識別，用來分辨新舊。只有雜湊與盤點來源的種類，不含內容。只回報數量的工作沒有。
	Items []string `json:"items,omitempty"`
	// Judging 是交給 AI 判斷的這一批事項，喚醒時決定，回報完成時只結算這一批。
	Judging []string `json:"judging,omitempty"`
	// Undelivered 表示這一批因 AI 不獲准啟動，或未能完成啟動以前的核對而沒有交付，恢復後不等重試間隔。真正請求過 AI 時為 false。
	Undelivered bool `json:"undelivered,omitempty"`
	// Ignored 是使用者或 AI 決定不再詢問的事項。
	// shortcut: 只增不減，每項 16 個字元，造成負擔時再移除已不存在的事項。
	Ignored []string `json:"ignored,omitempty"`
}

type state struct {
	LastWake time.Time            `json:"last_wake,omitzero"`
	Refused  *refusal             `json:"refused,omitempty"`
	Tasks    map[string]TaskState `json:"tasks"`
}

// refusal 是最近一次喚醒時 AI 不獲准啟動的原因，不含對象識別。查詢者的環境可能與排程不同，因此只顯示喚醒時核對的結果。
type refusal struct {
	Agent  string `json:"agent"`
	Reason string `json:"reason"`
}

func (k *Keeper) statePath(name string) string { return filepath.Join(k.RuntimeRoot, stateDir, name) }

func (k *Keeper) readState() (state, error) {
	s := state{Tasks: map[string]TaskState{}}
	data, err := memory.ReadRegular(k.statePath(stateFile))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil || s.Tasks == nil {
		return s, fmt.Errorf("Keeper 狀態 %s 無法解析，未變更", k.statePath(stateFile))
	}
	return s, nil
}

// Task 回傳一項工作上次的結果，供執行模組分辨哪些事項是新的。
func (k *Keeper) Task(name string) (TaskState, error) {
	s, err := k.readState()
	return s.Tasks[name], err
}

// updateState 重新讀取後改寫，AI 可在喚醒程序等待期間回報結果。
func (k *Keeper) updateState(update func(*state) error) error {
	unlock, err := memory.Lock(k.statePath("state.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	s, err := k.readState()
	if err != nil {
		return err
	}
	if err := update(&s); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return memory.WriteFileAtomic(k.statePath(stateFile), append(data, '\n'))
}

// Failure 讓執行模組指明錯誤類別，日誌與狀態只記類別。
type Failure struct {
	Kind string // offline、auth、storage、timeout
	Err  error
}

func (f *Failure) Error() string { return f.Err.Error() }
func (f *Failure) Unwrap() error { return f.Err }

func errorKind(err error) string {
	var failure *Failure
	var path *fs.PathError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &failure):
		switch failure.Kind {
		case "offline", "auth", "storage", "timeout":
			return failure.Kind
		}
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &path):
		return "storage"
	}
	return "other"
}

type logEntry struct {
	Time   time.Time `json:"time"`
	Source string    `json:"source"`
	Event  string    `json:"event"`
	Result string    `json:"result"`
	Error  string    `json:"error,omitempty"`
}

// log 是執行紀錄的唯一寫入入口。event 只能是工作名稱或固定事件名稱。
func (k *Keeper) log(event, result, kind string) error {
	dir := filepath.Join(k.RuntimeRoot, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, "keeper.jsonl")
	unlock, err := memory.Lock(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	old, err := memory.ReadRegular(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	now := k.Now().UTC().Truncate(time.Second)
	line, err := json.Marshal(logEntry{now, "keeper", event, result, kind})
	if err != nil {
		return err
	}
	var kept []byte
	for _, l := range bytes.SplitAfter(old, []byte("\n")) {
		var e logEntry
		if json.Unmarshal(l, &e) == nil && now.Sub(e.Time) < logRetention {
			kept = append(kept, l...)
		}
	}
	kept = append(append(kept, line...), '\n')
	for len(kept) > logMaxBytes {
		_, kept, _ = bytes.Cut(kept, []byte("\n"))
	}
	return memory.WriteFileAtomic(path, kept)
}
