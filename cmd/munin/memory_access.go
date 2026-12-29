package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"milktea-munin/environment"
	"milktea-munin/memory"
)

func init() {
	commands["memory-access"] = command{"查看目前對話的記憶授權，或限制帳號、專案、環境與隨拋聊天", runMemoryAccess}
}

// detectPlatforms 依環境變數列出這個命令所在的 AI 平台。由另一個 AI 啟動時可能不只一個。
func detectPlatforms() (found []memory.Context) {
	if c, ok := claudeContext(); ok {
		found = append(found, c)
	}
	if c, ok := codexContext(); ok {
		found = append(found, c)
	}
	return found
}

// contextFlags 登記平台提供的存取情境，讀寫記憶與專案資料的命令共用同一組參數。
// 宣告的值只在環境判斷不出來時採用，不能比偵測到的更寬。工作目錄、環境與隨拋標識直接取自環境。
// 命令已自行登記同名參數時不重複登記，例如 project-show 的 --project 是查詢的對象。
func contextFlags(flags *flag.FlagSet) *memory.Context {
	c := &memory.Context{Environment: environment.Current(), Ephemeral: os.Getenv(memory.EphemeralEnv)}
	var err error
	if c.Dir, err = os.Getwd(); err != nil {
		c.Dir = "." // 不是完整路徑，核心會視為無法辨識並從嚴處理。留空則表示沒有工作目錄
	}
	said, detected := *c, detectPlatforms()
	// 參數順序不固定，每讀到一項就重新合併。偵測到的識別優先，自稱其他平台時仍受 Via 限制。
	merge := func() {
		*c = said
		if len(detected) == 0 {
			return
		}
		i := slices.IndexFunc(detected, func(d memory.Context) bool {
			return said.AI == "" || strings.EqualFold(strings.TrimSpace(said.AI), d.AI)
		})
		if i >= 0 {
			c.AI, c.Account = detected[i].AI, detected[i].Account
			c.Conversation = cmp.Or(detected[i].Conversation, said.Conversation)
		}
		c.Via = detected
	}
	merge()
	const ignored = "。能由環境判斷時不採用這個值"
	for _, f := range []struct {
		name, usage string
		target      *string
	}{
		{"ai", "`平台`，例如 codex、claude", &said.AI},
		{"account", "平台接入時設定的`帳號識別`" + ignored, &said.Account},
		{"project", "`專案識別`，確認不屬於任何專案時為 none。工作目錄屬於已登記的專案或歸屬不明時不採用這個值", &said.Project},
		{"environment", "`環境識別`，例如 wsl" + ignored, new(string)},
		{"conversation", "平台提供的`對話識別`" + ignored, &said.Conversation},
	} {
		if flags.Lookup(f.name) != nil {
			continue
		}
		flags.Func(f.name, f.usage, func(value string) error {
			*f.target = value
			merge()
			return nil
		})
	}
	return c
}

func runMemoryAccess(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("memory-access", flag.ContinueOnError)
	flags.SetOutput(stderr)
	context := contextFlags(flags)
	list := flags.Bool("list", false, "列出目前的授權設定")
	confirm := flags.Bool("confirm", false, "使用者本人已確認放寬授權")
	var changes []func(*memory.AccessSettings)
	flags.Func("limit", "`對象=等級`，對象為 account:、project:、environment: 或 ai: 加識別，等級為 isolated、read-only 或 read-write，可重複", func(value string) error {
		// 帳號識別可能含等號，以最後一個為準。
		i := strings.LastIndex(value, "=")
		if i < 0 {
			return errors.New("格式為 對象=等級")
		}
		target := value[:i]
		var level memory.Level
		if err := level.UnmarshalText([]byte(value[i+1:])); err != nil {
			return err
		}
		changes = append(changes, func(s *memory.AccessSettings) { s.SetLimit(target, level) })
		return nil
	})
	flags.Func("ephemeral", "隨拋聊天的`等級`", func(value string) error {
		var level memory.Level
		if err := level.UnmarshalText([]byte(value)); err != nil {
			return err
		}
		changes = append(changes, func(s *memory.AccessSettings) { s.Ephemeral = level })
		return nil
	})
	var refused error
	editDir := func(ephemeral bool) func(string) error {
		return func(value string) error {
			if value == "" || strings.HasPrefix(value, "~") {
				return errors.New("請提供完整路徑")
			}
			dir, err := filepath.Abs(value) // 取消時不檢查，既有的目錄才移除得掉
			if ephemeral {
				if dir, err = memory.EnteredPath("", value, "它在隨拋工作目錄的路徑中，請改用不含憑證的目錄"); err != nil {
					refused = err // 解析參數的錯誤會引用原值而整行不顯示，因此之後才說明
					return nil
				}
			}
			changes = append(changes, func(s *memory.AccessSettings) { s.SetEphemeralDir(dir, ephemeral) })
			return err
		}
	}
	flags.Func("ephemeral-dir", "把`目錄`內的對話都視為隨拋聊天，可重複", editDir(true))
	flags.Func("remove-ephemeral-dir", "不再把`目錄`視為隨拋聊天", editDir(false))
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || (*confirm && len(changes) == 0 && refused == nil) {
		fmt.Fprintln(stderr, "--confirm 只能與變更授權的參數一起使用，其他參數見 munin memory-access -h")
		return exitUsage
	}
	if refused != nil {
		fmt.Fprintln(stderr, "輸入不符，未變更授權：", refused)
		return exitUsage
	}

	_, runtimeRoot, err := localRoots()
	if err != nil {
		fmt.Fprintln(stderr, "失敗：", err)
		return exitFailed
	}
	if len(changes) > 0 {
		if code := changeAccess(runtimeRoot, changes, *confirm, stdout, stderr); code != exitOK || !*list {
			return code
		}
	}
	if *list {
		settings, err := memory.ReadAccessSettings(runtimeRoot)
		if err != nil {
			fmt.Fprintln(stderr, "失敗：", err)
			return exitFailed
		}
		printAccessSettings(stdout, settings)
		return exitOK
	}
	access, err := memory.OpenAccess(runtimeRoot, *context)
	if err != nil {
		fmt.Fprintln(stderr, "失敗：", err)
		return exitFailed
	}
	fmt.Fprintf(stdout, "%s\n目前授權：%s\n", access.ProjectNote(), access.Level)
	for _, gap := range access.Gaps {
		fmt.Fprintf(stdout, "  - %s\n", gap)
	}
	return exitOK
}

func changeAccess(runtimeRoot string, changes []func(*memory.AccessSettings), confirmed bool, stdout, stderr io.Writer) int {
	err := memory.UpdateAccessSettings(runtimeRoot, confirmed, func(s *memory.AccessSettings) {
		for _, change := range changes {
			change(s)
		}
	})
	var question *memory.NeedsConfirmation
	if errors.As(err, &question) {
		fmt.Fprintf(stdout, "需要確認，尚未變更任何資料\n%s\n本人確認後以相同參數加上 --confirm 執行。\n", question.Question)
		return exitNeedsConfirm
	}
	var secret *memory.SecretError
	if errors.As(err, &secret) {
		fmt.Fprintln(stderr, "輸入不符，未變更授權：", err)
		return exitUsage
	}
	if err != nil {
		fmt.Fprintln(stderr, "未變更授權：", err)
		return exitFailed
	}
	fmt.Fprintln(stdout, "已更新這台電腦的授權設定，之後每次存取都會套用。")
	fmt.Fprintln(stdout, "已送入既有對話的內容、Git 歷史與其他設備的副本不會因此收回。")
	fmt.Fprintln(stdout, "受限期間會記下而且不能清除，期間內的對話與原生記憶在放寬之後也不會匯入，以 --list 查看。")
	fmt.Fprintln(stdout, "只有環境標識而從未執行 munin 的隨拋對話沒有依據可以辨識，不在其內。")
	return exitOK
}

func printAccessSettings(w io.Writer, s memory.AccessSettings) {
	fmt.Fprintln(w, "未列出的帳號、專案與環境可讀寫")
	for _, target := range slices.Sorted(maps.Keys(s.Limits)) {
		fmt.Fprintf(w, "  %s=%s\n", target, s.Limits[target])
	}
	if len(s.Periods) > 0 {
		fmt.Fprintln(w, "受限期間，其中的對話與原生記憶不會匯入，不能清除，專案與帳號之後換了識別仍適用：")
	}
	for _, p := range s.Periods {
		from, to := "開始時間不明", "仍受限"
		if !p.From.IsZero() {
			from = p.From.Local().Format(time.DateTime)
		}
		if !p.To.IsZero() {
			to = p.To.Local().Format(time.DateTime)
		}
		fmt.Fprintf(w, "  %s：%s 至 %s\n", p.Name(), from, to)
	}
	fmt.Fprintf(w, "隨拋聊天：%s\n", s.Ephemeral)
	fmt.Fprintf(w, "隨拋工作目錄：%s\n", listOrNone(s.EphemeralDirs))
}
