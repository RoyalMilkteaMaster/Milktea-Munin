package main

import (
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"milktea-munin/memory"
)

func init() {
	commands["memory-archive"] = command{"依使用者要求封存一筆記憶，或恢復使用", runMemoryArchive}
	commands["memory-forget"] = command{"依使用者要求遺忘一筆記憶，30 天內可復原", runMemoryForget}
	commands["memory-restore"] = command{"列出或復原 30 天內遺忘的記憶", runMemoryRestore}
	commands["memory-purge"] = command{"列出徹底刪除的範圍，由使用者確認後清除 Munin 能處理的副本，或移除一筆讀不懂的復原紀錄", runMemoryPurge}
}

const archivedText = "已封存（%s），退出日常讀取，以 munin memory-search --deep 可查到"

// lifecycleFlags 登記封存、遺忘與徹底刪除共用的參數。
func lifecycleFlags(name string) (flags *flag.FlagSet, r *memory.LifecycleRequest, context *memory.Context) {
	r = &memory.LifecycleRequest{Now: now()}
	r.Device = func() string {
		sync, _ := syncRequest(r.RuntimeRoot, *context, memory.SyncChange) // 取不到識別時當成由另一個環境負責，輸出會說明
		return sync.Device
	}
	flags = flag.NewFlagSet(name, flag.ContinueOnError)
	context = contextFlags(flags)
	flags.StringVar(&r.ID, "id", "", "條目`識別`")
	return flags, r, context
}

func seenFlags(flags *flag.FlagSet, r *memory.LifecycleRequest) {
	flags.StringVar(&r.Seen, "seen", "", "所見的`版本`，可由 munin memory-search 取得")
	flags.BoolVar(&r.Confirmed, "confirm", false, "使用者本人已確認")
}

func runMemoryArchive(args []string, stdout, stderr io.Writer) int {
	flags, r, context := lifecycleFlags("memory-archive")
	seenFlags(flags, r)
	undo := flags.Bool("undo", false, "恢復使用已封存的條目")
	if err := parseFlags(flags, args, stderr); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || r.ID == "" || r.Seen == "" {
		fmt.Fprintln(stderr, "用法：munin memory-archive --id <識別> --seen <版本> [--undo] [--confirm]")
		return exitUsage
	}
	r.Context = *context
	var err error
	if _, r.RuntimeRoot, err = localRoots(); err != nil {
		return writeFailure(err, stdout, stderr)
	}
	change, done := memory.Archive, archivedText
	if *undo {
		change, done = memory.Unarchive, "已恢復使用（%s）"
	}
	result, err := change(*r)
	if err != nil {
		return writeFailure(err, stdout, stderr)
	}
	code := printArchived(stdout, result, done)
	syncChange(stdout, r.RuntimeRoot, r.Context)
	return code
}

func printArchived(w io.Writer, r *memory.WriteResult, done string) int {
	if r.State == memory.Saved {
		fmt.Fprintf(w, "本機："+done+"\n", visible(r.Current.Path, false))
	} else {
		fmt.Fprintf(w, "本機：無變化，已是這個狀態（%s）\n", visible(r.Current.Path, false))
	}
	fmt.Fprintf(w, "識別：%s\n版本：%s\n遠端：%s\n", visible(r.Current.ID, false), r.Current.Version(), r.Remote)
	for _, note := range r.Notes {
		fmt.Fprintf(w, "注意：%s\n", visible(note, false))
	}
	return exitOK
}

func runMemoryForget(args []string, stdout, stderr io.Writer) int {
	flags, r, context := lifecycleFlags("memory-forget")
	seenFlags(flags, r)
	action := flags.String("action", "", "這次的`處理方式`：forget（停止使用，30 天內可復原）或 archive（封存），省略時依設定")
	if err := parseFlags(flags, args, stderr); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || r.ID == "" || r.Seen == "" {
		fmt.Fprintln(stderr, "用法：munin memory-forget --id <識別> --seen <版本> [--action forget|archive] [--confirm]")
		return exitUsage
	}
	r.Context = *context
	var err error
	if _, r.RuntimeRoot, err = localRoots(); err != nil {
		return writeFailure(err, stdout, stderr)
	}
	result, err := memory.Forget(*r, *action)
	if err != nil {
		return writeFailure(err, stdout, stderr)
	}
	if result.Archived != nil {
		code := printArchived(stdout, result.Archived, archivedText)
		if *action == "" {
			fmt.Fprintln(stdout, "目前設定為以封存代替遺忘。使用者要停止使用並移除內容時，以輸出的版本加上 --action forget 執行")
		}
		syncChange(stdout, r.RuntimeRoot, r.Context)
		return code
	}
	printForgotten(stdout, result)
	syncChange(stdout, r.RuntimeRoot, r.Context)
	return exitOK
}

func printForgotten(w io.Writer, r *memory.ForgetResult) {
	fmt.Fprintf(w, "本機：已停止使用（%s）\n", visible(r.Entry.Path, false))
	if r.Proposals+r.Indexes+len(r.Dailies) > 0 {
		fmt.Fprintf(w, "一併停用：待確認內容 %d 筆、歷史索引 %d 筆、含目前進度的每日摘要 %d 筆\n", r.Proposals, r.Indexes, len(r.Dailies))
	}
	printDailies(w, "一併停用的每日摘要由 Munin 寫入，整筆移出，同一天較早的進度也一起停用。完整內容：", r.Dailies)
	first := ""
	if r.Waits != "" {
		first = "這筆衍生自仍在遺忘中的" + visible(r.Waits, false) + "，須先復原那一筆。"
	}
	fmt.Fprintf(w, "復原：%s%s 以前可執行 munin memory-restore --id %s，期滿移除內容\n", first, localTime(r.Until, ""), visible(r.Entry.ID, false))
	if r.Partly {
		fmt.Fprintln(w, "注意：一併停用的索引或摘要也來自另一筆仍在遺忘中的內容，到那一筆也復原時才放回")
	}
	if r.Sources > 0 {
		fmt.Fprintf(w, "來源：%d 個來源項目不再匯入，同一來源的其他項目不受影響。項目是整個對話時，之後的新訊息也不匯入\n", r.Sources)
	}
	printUnmarked(w, r.Unmarked)
	fmt.Fprintf(w, "遠端：%s\n", r.Remote)
	if r.Restricted {
		fmt.Fprintln(w, "注意：有候選、索引或摘要因授權限制而沒有停用，在允許的對話仍可能出現")
	}
	fmt.Fprintf(w, "注意：其他獨立來源若記載相同資訊，仍可能再次匯入。原始來源、Git 歷史與其他設備的副本沒有變更，要徹底刪除先執行 munin memory-purge --id %s 查看範圍\n", visible(r.Entry.ID, false))
	printRemaining(w, r.Remaining)
}

func printUnmarked(w io.Writer, why string) {
	if why != "" {
		fmt.Fprintf(w, "注意：%s，因此沒有為其他設備留下排除標記。已同步的部分會從 Git 移除，但其他設備仍可能再次匯入同一個對話\n", why)
	}
}

// printDailies 逐行列出隨概覽整筆移出的每日摘要，使用者才看得到其中較早的進度。
func printDailies(w io.Writer, heading string, dailies []memory.StoredEntry) {
	if len(dailies) == 0 {
		return
	}
	fmt.Fprintln(w, heading)
	for _, e := range dailies {
		fmt.Fprintf(w, "  - %s（%s，識別 %s）\n", shownTitle(e), visible(e.Path, false), visible(e.ID, false))
		for line := range strings.SplitSeq(e.Body, "\n") {
			if e.Barred() != "" {
				line = memory.Hidden
			}
			fmt.Fprintf(w, "      %s\n", visible(line, false))
		}
	}
}

func printRemaining(w io.Writer, r memory.Remaining) {
	if len(r.Readable) > 0 {
		fmt.Fprintln(w, "仍讀得到這份進度，沒有變更。這些每日摘要或待確認更正有使用者的改動，整筆保留。要清除時，請自行刪除那一行，或以識別遺忘整筆（munin memory-forget）：")
		for _, e := range r.Readable {
			kind := ""
			if e.Status == "pending" {
				kind = "，待確認內容"
			}
			fmt.Fprintf(w, "  - %s（%s%s）：--id %s --seen %s\n", shownTitle(e), visible(e.Path, false), kind, visible(e.ID, false), e.Version())
		}
	}
	if len(r.Entries)+len(r.Files) == 0 {
		return
	}
	fmt.Fprintln(w, "仍可能含相同資訊，沒有變更，由使用者決定是否處理：")
	for _, e := range r.Entries {
		fmt.Fprintf(w, "  - %s（%s）：--id %s --seen %s\n", shownTitle(e), visible(e.Path, false), visible(e.ID, false), e.Version())
	}
	for _, file := range r.Files {
		fmt.Fprintf(w, "  - %s：手寫內容或其他檔案，Munin 不改寫，請使用者自行編輯\n", visible(file, false))
	}
}

// shownTitle 不顯示歷史索引的標題，它可能是對話的原文。
func shownTitle(e memory.StoredEntry) string {
	if e.Kind == "history" {
		return "歷史索引，標題取自對話，未顯示"
	}
	if e.Barred() != "" {
		return memory.Hidden
	}
	return visible(e.Title, false)
}

func runMemoryRestore(args []string, stdout, stderr io.Writer) int {
	flags, r, context := lifecycleFlags("memory-restore")
	flags.BoolVar(&r.Confirmed, "confirm", false, "使用者本人已確認")
	if err := parseFlags(flags, args, stderr); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || r.ID == "" && r.Confirmed {
		fmt.Fprintln(stderr, "用法：munin memory-restore [--id <識別> [--confirm]]")
		return exitUsage
	}
	r.Context = *context
	var err error
	if _, r.RuntimeRoot, err = localRoots(); err != nil {
		return writeFailure(err, stdout, stderr)
	}
	if r.ID != "" { // 成功時一併移除期滿的內容，失敗時不變更任何資料
		result, err := memory.Restore(*r)
		if err != nil {
			return writeFailure(err, stdout, stderr)
		}
		code := printArchived(stdout, result, "已復原（%s）")
		syncChange(stdout, r.RuntimeRoot, r.Context)
		return code
	}
	// 先確認可以列出才清理期滿的內容：被拒絕時不變更任何資料。期限內的內容與清理的先後無關。
	found, damaged, err := memory.Recoverables(r.RuntimeRoot, r.Context, r.Now)
	if err == nil {
		err = memory.RemoveExpired(r.RuntimeRoot, r.Now)
	}
	if err != nil {
		return writeFailure(err, stdout, stderr)
	}
	show := func(heading string, blocked bool) {
		some := slices.DeleteFunc(slices.Clone(found), func(f memory.Recoverable) bool { return f.Blocked != blocked })
		if blocked && len(some) == 0 {
			return
		}
		fmt.Fprintf(stdout, "%s：%d 筆\n", heading, len(some))
		for _, f := range some {
			waits := ""
			if f.Waits {
				waits = "，須先復原它所依據的另一筆"
			}
			fmt.Fprintf(stdout, "  - %s（%s）：--id %s，%s 期滿%s\n", shownTitle(f.StoredEntry), visible(f.Path, false), visible(f.ID, false), localTime(f.Until, ""), waits)
		}
	}
	show("可復原", false)
	show("因為另有損壞的復原紀錄，目前不能復原", true)
	if len(damaged) > 0 {
		fmt.Fprintf(stdout, "另有 %d 筆的復原紀錄已損壞，不能復原也不會自動移除。%s\n", len(damaged), memory.DamagedHelp)
		for _, u := range damaged {
			switch u.Level {
			case memory.Isolated:
				fmt.Fprintln(stdout, "  - 有一筆因授權限制不能顯示")
			case memory.ReadOnly:
				fmt.Fprintf(stdout, "  - 代號 %s，目前的授權不允許移除\n", describeRecord(u))
			default:
				fmt.Fprintf(stdout, "  - 代號 %s\n", describeRecord(u))
			}
		}
	}
	return exitOK
}

func describeRecord(u memory.Unreadable) string {
	return fmt.Sprintf("%s（%d 位元組，%s）", u.Code, u.Size, u.Reason)
}

// removeExpired 在平常就會執行的命令中移除期滿的復原內容，不需另設排程。失敗不影響原本的命令。
func removeExpired(runtimeRoot string, stderr io.Writer) {
	if err := memory.RemoveExpired(runtimeRoot, now()); err != nil {
		fmt.Fprintln(stderr, "期滿的復原內容未能移除，執行 munin memory-restore 可查看原因")
	}
}

// removeRecord 預覽或移除一筆讀不懂的復原紀錄，步驟與徹底刪除相同。
func removeRecord(r memory.LifecycleRequest, record, code string, stdout, stderr io.Writer) int {
	result, err := memory.RemoveRecord(r, record, code)
	if err != nil {
		return writeFailure(err, stdout, stderr)
	}
	fmt.Fprintf(stdout, "對象：讀不懂的復原紀錄 %s\n", describeRecord(result.Unreadable))
	if result.Done {
		if result.Expired {
			fmt.Fprintln(stdout, "已移除，無法復原。另有復原內容已滿 30 天，依期限一併移除。其他復原內容不變")
		} else {
			fmt.Fprintln(stdout, "已移除，無法復原。其他復原內容不變")
		}
		return exitOK
	}
	if result.Changed {
		fmt.Fprintln(stdout, "代碼與這一筆不符，請重新確認")
	}
	fmt.Fprintln(stdout, "尚未變更任何資料。移除後，這一筆的內容永遠無法復原。其他復原內容不變，但執行時已滿 30 天的會依期限一併移除")
	if result.Reason == memory.MismatchedKey {
		fmt.Fprintln(stdout, "若原因是金鑰遺失或換過，找回原本的 forgotten.key 放回本機狀態目錄（預設 ~/.munin），才是不失去內容的做法")
	}
	fmt.Fprintf(stdout, "範圍代碼：%s\n請使用者確認。本人同意後執行：munin memory-purge --record %s --confirm %s\n", result.Confirm, result.Code, result.Confirm)
	return exitNeedsConfirm
}

func runMemoryPurge(args []string, stdout, stderr io.Writer) int {
	flags, r, context := lifecycleFlags("memory-purge")
	code := flags.String("confirm", "", "使用者本人看過完整範圍後，填入輸出的`範圍代碼`")
	record := flags.String("record", "", "只移除一筆讀不懂的復原紀錄，`代號`由 munin memory-restore 列出")
	if err := parseFlags(flags, args, stderr); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 || (r.ID == "") == (*record == "") {
		fmt.Fprintln(stderr, "用法：munin memory-purge (--id <識別> | --record <代號>) [--confirm <範圍代碼>]")
		return exitUsage
	}
	r.Context = *context
	var err error
	if _, r.RuntimeRoot, err = localRoots(); err != nil {
		return writeFailure(err, stdout, stderr)
	}
	if *record != "" {
		return removeRecord(*r, *record, *code, stdout, stderr)
	}
	report, err := memory.Purge(*r, *code)
	if err != nil {
		return writeFailure(err, stdout, stderr)
	}
	list := func(title string, lines []string) {
		fmt.Fprintln(stdout, title)
		for _, line := range lines {
			kind, rest, _ := strings.Cut(line, "：") // 內容不能顯示時，仍要知道是哪一類副本
			fmt.Fprintf(stdout, "  - %s：%s\n", kind, visible(rest, false))
		}
	}
	fmt.Fprintf(stdout, "對象：%s（識別 %s）\n", shownTitle(report.Target), visible(report.Target.ID, false))
	fmt.Fprintf(stdout, "記憶庫位置：%s\n", visible(report.Library, false))
	if report.Done {
		list("已清除，無法復原：", report.Clear)
		fmt.Fprintf(stdout, "遠端：%s\n", report.Remote)
	} else {
		if report.Changed {
			fmt.Fprintln(stdout, "範圍已改變，請重新確認")
		}
		fmt.Fprintln(stdout, "徹底刪除的範圍，尚未變更任何資料")
		list("確認後清除，無法復原：", report.Clear)
		printDailies(stdout, "其中的每日摘要由 Munin 寫入，整筆清除，包含同一天較早的進度。完整內容：", report.Dailies)
	}
	list("無法由 Munin 清除或確認，須由使用者自行處理：", report.Keep)
	printRemaining(stdout, report.Remaining)
	if report.Done {
		printUnmarked(stdout, report.Unmarked)
		syncChange(stdout, r.RuntimeRoot, r.Context)
		return exitOK
	}
	fmt.Fprintf(stdout, "範圍代碼：%s\n請使用者逐項確認以上範圍，包含無法清除的部分。本人同意後執行：munin memory-purge --id %s --confirm %s\n", report.Code, visible(r.ID, false), report.Code)
	return exitNeedsConfirm
}
