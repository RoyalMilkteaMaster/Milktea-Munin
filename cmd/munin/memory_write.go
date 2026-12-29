package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"

	"milktea-munin/memory"
)

func init() {
	commands["memory-write"] = command{"記住或更正一筆記憶，不覆蓋未看過的修改", runMemoryWrite}
	commands["memory-pending"] = command{"列出待確認的記憶，由使用者決定採用或捨棄", runMemoryPending}
	commands["memory-policy"] = command{"查看或調整記憶的寫入策略與保存密度", runMemoryPolicy}
}

const notSecretUsage = "使用者本人看過待確認訊息指出的內容，確認不是憑證。只對 --seen 與 --current 的版本有效，不能放行明確的憑證"

// parseFlags 與 flags.Parse 相同，但錯誤訊息引用的參數含憑證時不輸出。
func parseFlags(flags *flag.FlagSet, args []string, stderr io.Writer) error {
	var out strings.Builder
	flags.SetOutput(&out)
	err := flags.Parse(args)
	if err != nil && !errors.Is(err, flag.ErrHelp) && memory.CheckSecret(err.Error(), false) != nil {
		fmt.Fprintln(stderr, "參數格式不符，內容疑似含憑證，未顯示")
		return err
	}
	io.WriteString(stderr, out.String())
	return err
}

// visible 在內容提到標示詞、尚待使用者確認時改為說明。明確的憑證另由 maskedOutput 統一遮蔽。
func visible(text string, notSecret bool) string {
	if memory.CheckSecret(text, notSecret) != nil {
		return memory.Hidden
	}
	return text
}

func runMemoryWrite(args []string, stdout, stderr io.Writer) int {
	r := memory.WriteRequest{Now: now()}
	flags := flag.NewFlagSet("memory-write", flag.ContinueOnError)
	context := contextFlags(flags)
	list := func(target *[]string) func(string) error {
		return func(value string) error {
			*target = append(*target, value)
			return nil
		}
	}
	flags.StringVar((*string)(&r.Basis), "basis", "", "寫入`依據`：requested（使用者明確要求）、confirmed（使用者已確認）、handoff（必要交接）或 inferred（推測）")
	flags.BoolVar(&r.Confirmed, "confirm", false, "使用者本人已確認這份內容")
	flags.BoolVar(&r.NotSecret, "not-secret", false, notSecretUsage)
	flags.StringVar(&r.Entry.ID, "id", "", "要更正的條目識別，省略時為新增")
	flags.StringVar(&r.Seen, "seen", "", "更正時所見的版本")
	flags.StringVar(&r.Entry.Kind, "kind", "", "profile、preference、rule、decision、lesson 或 daily。重大禁止請用 lesson 加上 --level red")
	flags.StringVar(&r.Entry.Title, "title", "", "主題，單行")
	flags.StringVar(&r.Entry.Body, "body", "", "正文")
	flags.Func("scope", "適用`範圍`，global 或 project:、domain:、environment:、ai: 加識別，須全部符合，可重複", list(&r.Entry.Scope))
	flags.Func("source", "`類型:識別` 格式的來源，可重複", list(&r.Entry.Sources))
	flags.StringVar(&r.Entry.Level, "level", "", "教訓等級：red、orange 或 yellow")
	flags.StringVar(&r.Entry.Reason, "reason", "", "教訓的原因")
	flags.StringVar(&r.Entry.Time, "time", "", "教訓的日期，預設為今天")
	flags.Func("exception", "教訓的`例外`，可重複，更正時取代原有例外，空字串表示清空", list(&r.Entry.Exceptions))
	flags.BoolVar(&r.Private, "private", false, "只留在這台電腦，不同步")
	if err := parseFlags(flags, args, stderr); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 {
		fmt.Fprintln(stderr, "用法：munin memory-write --basis <依據> --kind <種類> --scope <範圍> --title <主題> --body <正文>\n"+
			"更正：munin memory-write --basis <依據> --id <識別> --seen <版本> [要變更的欄位]")
		return exitUsage
	}
	r.Context = *context
	var err error
	if _, r.RuntimeRoot, err = localRoots(); err != nil {
		return writeFailure(err, stdout, stderr)
	}
	result, err := memory.Remember(r)
	if err != nil {
		return writeFailure(err, stdout, stderr)
	}
	code := printWriteResult(stdout, result, r.NotSecret)
	printSavedNotice(stdout, r.RuntimeRoot, r.Context, r.Basis == memory.Requested, result.State == memory.Saved)
	if code == exitOK {
		syncChange(stdout, r.RuntimeRoot, r.Context)
	}
	return code
}

func runMemoryPending(args []string, stdout, stderr io.Writer) int {
	d := memory.Decision{Now: now()}
	flags := flag.NewFlagSet("memory-pending", flag.ContinueOnError)
	context := contextFlags(flags)
	flags.StringVar(&d.ID, "id", "", "待確認內容的識別")
	flags.StringVar(&d.Seen, "seen", "", "待確認內容的版本")
	flags.StringVar(&d.Current, "current", "", "採用時，所見現值的版本")
	flags.BoolVar(&d.Accept, "accept", false, "使用者本人決定採用")
	flags.BoolVar(&d.NotSecret, "not-secret", false, notSecretUsage)
	discard := flags.Bool("discard", false, "使用者本人決定捨棄")
	if err := parseFlags(flags, args, stderr); err != nil {
		return exitUsage
	}
	deciding := d.Accept || *discard
	named := deciding || d.ID != "" || d.Seen != "" || d.Current != "" || d.NotSecret
	if flags.NArg() > 0 || d.Accept && *discard || named && (d.ID == "" || d.Seen == "") {
		fmt.Fprintln(stderr, "用法：munin memory-pending [--id <識別> --seen <版本> [--current <現值版本>] [--accept | --discard] [--not-secret]]")
		return exitUsage
	}
	d.Context = *context
	var err error
	if _, d.RuntimeRoot, err = localRoots(); err != nil {
		return writeFailure(err, stdout, stderr)
	}
	if deciding {
		result, err := memory.Decide(d)
		if err != nil {
			return writeFailure(err, stdout, stderr)
		}
		saved := result.State == memory.Saved                           // 捨棄不是保存
		code := printWriteResult(stdout, result, d.NotSecret && saved)  // 其他結果的雙方不一定是所見的版本
		printSavedNotice(stdout, d.RuntimeRoot, d.Context, true, saved) // 採用由使用者本人決定，視為明確要求
		if code == exitOK {
			syncChange(stdout, d.RuntimeRoot, d.Context)
		}
		return code
	}
	pending, err := memory.Pending(d.RuntimeRoot, d.Context)
	if err != nil {
		return writeFailure(err, stdout, stderr)
	}
	if named {
		pending = slices.DeleteFunc(pending, func(p memory.PendingEntry) bool { return p.Proposal.ID != d.ID && p.Proposal.ID != "" })
	}
	fmt.Fprintf(stdout, "待確認：%d 項\n", len(pending))
	for _, p := range pending {
		// 只顯示使用者指定的版本，之後又改動的內容仍須重新確認。
		currentOK, proposalOK := d.NotSecret && p.Current != nil && d.Current == p.Current.Version(), d.NotSecret && d.Seen == p.Proposal.Version()
		if p.Locked == nil {
			printBothSides(stdout, p.Current, &p.Proposal, currentOK, proposalOK)
			continue
		}
		if p.Current != nil {
			printEntry(stdout, "現值", p.Current, currentOK)
		}
		printEntry(stdout, "待確認內容", &p.Proposal, proposalOK)
		fmt.Fprintln(stdout, "目前不能採用，也不能捨棄：", visible(p.Locked.Error(), false))
	}
	return exitOK
}

func runMemoryPolicy(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("memory-policy", flag.ContinueOnError)
	context := contextFlags(flags)
	strategy := flags.String("strategy", "", "mixed（預設）、manual（只保存明確要求）或 auto（規則內自動）")
	density := flags.String("density", "", "minimal（預設）、balanced 或 full")
	layer := flags.String("layer", string(memory.GlobalPreference), "套用層級：project、local 或 global")
	if err := parseFlags(flags, args, stderr); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 {
		fmt.Fprintln(stderr, "用法：munin memory-policy [--strategy <策略>] [--density <密度>] [--layer <層級>]")
		return exitUsage
	}
	_, runtimeRoot, err := localRoots()
	if err != nil {
		return writeFailure(err, stdout, stderr)
	}
	access, err := memory.OpenAccess(runtimeRoot, *context)
	if err == nil && (*strategy != "" || *density != "") {
		err = access.SetWritePolicy(memory.PreferenceLayer(*layer), *strategy, *density)
	}
	if err != nil {
		return writeFailure(err, stdout, stderr)
	}
	policy, err := access.WritePolicy()
	if err != nil {
		return writeFailure(err, stdout, stderr)
	}
	fmt.Fprintf(stdout, "%s\n目前生效的寫入策略：%s（%s）\n目前生效的保存密度：%s（%s）\n", access.ProjectNote(), policy.Strategy, policy.StrategyLayer, policy.Density, policy.DensityLayer)
	return exitOK
}

func writeFailure(err error, stdout, stderr io.Writer) int {
	var restricted *memory.Restricted
	var invalid memory.InvalidInput
	var question *memory.NeedsConfirmation
	var secret *memory.SecretError
	switch {
	case errors.As(err, &question):
		fmt.Fprintln(stdout, "待確認：", err)
	case errors.As(err, &secret):
		fmt.Fprintln(stderr, "輸入不符：", err)
	case errors.As(err, &restricted):
		fmt.Fprintln(stdout, err)
	case errors.As(err, &invalid):
		fmt.Fprintln(stderr, "輸入不符：", visible(err.Error(), false))
	default:
		fmt.Fprintln(stderr, "失敗：", visible(err.Error(), false))
	}
	state := "未保存，既有內容未變更"
	if errors.Is(err, memory.ErrNotRestored) {
		state = "未保存，部分檔案可能已變更"
	}
	fmt.Fprintf(stdout, "本機：%s\n遠端：本次未執行同步\n", state)
	switch {
	case question != nil:
		return exitNeedsConfirm
	case secret != nil, errors.As(err, &invalid):
		return exitUsage
	}
	return exitFailed
}

// printWriteResult 的 notSecret 只及於使用者確認過的內容，衝突時的現值不在其中。
func printWriteResult(w io.Writer, r *memory.WriteResult, notSecret bool) int {
	code := exitOK
	switch r.State {
	case memory.Saved:
		fmt.Fprintf(w, "本機：已保存（%s）\n", visible(r.Current.Path, notSecret))
	case memory.Discarded:
		fmt.Fprintln(w, "本機：已捨棄待確認內容，有效內容未變更")
	case memory.Unchanged:
		fmt.Fprintf(w, "本機：無變化，沒有另外寫入（%s）\n", visible(r.Current.Path, notSecret))
	case memory.Undecided:
		code = exitNeedsConfirm
		fmt.Fprintf(w, "待確認：%s\n", r.Reason)
		if r.Proposal.ID == "" {
			fmt.Fprintln(w, "本機：未保存，既有內容未變更")
		} else {
			fmt.Fprintln(w, "本機：既有內容未變更，新內容已另存為待確認")
		}
	}
	fmt.Fprintf(w, "遠端：%s\n", r.Remote)
	for _, note := range r.Notes {
		fmt.Fprintf(w, "注意：%s\n", visible(note, notSecret))
	}
	if r.State == memory.Undecided {
		printBothSides(w, r.Current, r.Proposal, false, notSecret)
	} else if r.Current != nil {
		printEntry(w, "有效內容", r.Current, notSecret)
	}
	return code
}

// printBothSides 列出雙方內容，並指出使用者決定後要執行的命令。兩個布林值表示使用者已確認該方不是憑證。
func printBothSides(w io.Writer, current, proposal *memory.StoredEntry, currentOK, proposalOK bool) {
	unclear := false
	if current != nil {
		unclear = printEntry(w, "現值", current, currentOK)
	}
	unclear = printEntry(w, "待確認內容", proposal, proposalOK) || unclear
	refused := memory.CheckAccept(current, proposal)
	var duplicated memory.InvalidInput
	reason := "檔案內的整個 PEM 區塊移除以前不能採用"
	if errors.As(refused, &duplicated) {
		reason = "目前不能採用：" + visible(refused.Error(), false)
	} else if refused != nil && proposal.ID == "" {
		fmt.Fprintln(w, "其中可能有待確認內容。整個 PEM 區塊移除以前不能採用，也不能以命令捨棄。")
		return
	}
	if proposal.ID == "" {
		fmt.Fprintln(w, "使用者確認後，以相同參數加上 --confirm 執行。")
		return
	}
	unsafe := func(c rune) bool {
		return !unicode.IsLetter(c) && !unicode.IsDigit(c) && !strings.ContainsRune("-_.:", c)
	}
	if memory.CheckSecret(proposal.ID, false) != nil || strings.ContainsFunc(proposal.ID, unsafe) { // 手動改過的識別不能直接寫進命令
		fmt.Fprintln(w, "識別疑似含憑證或含有特殊字元，無法以命令決定。請使用者自行開啟檔案，將識別改為其他不重複的文字，再執行 munin memory-pending。")
		return
	}
	base := fmt.Sprintf("munin memory-pending --id %s --seen %s", proposal.ID, proposal.Version())
	both := base
	if current != nil {
		both += " --current " + current.Version()
	}
	if refused != nil {
		fmt.Fprintf(w, "%s。使用者決定捨棄時執行下列命令，並加上這次對話的存取情境參數：\n  捨棄：%s --discard\n", reason, base)
	} else {
		fmt.Fprintf(w, "使用者決定後執行其中一項，並加上這次對話的存取情境參數：\n  採用：%s --accept\n  捨棄：%s --discard\n", both, base)
	}
	if unclear {
		fmt.Fprintf(w, "  查看：%s --not-secret\n", both)
	}
}

// printEntry 以整筆內容判斷是否顯示，標示詞與值可能分在不同欄位。unclear 表示因無法判斷而未顯示。
func printEntry(w io.Writer, label string, e *memory.StoredEntry, notSecret bool) (unclear bool) {
	all := strings.Join(append([]string{e.Title, e.Body, e.Level, e.Reason}, e.Exceptions...), "\n")
	withheld := e.Barred()
	unclear = withheld == "" && memory.CheckSecret(all, notSecret) != nil
	title := e.Title
	if withheld != "" || unclear {
		title = memory.Hidden
	}
	fmt.Fprintf(w, "%s：%s（%s）\n", label, title, visible(e.Path, notSecret))
	if e.ID != "" {
		fmt.Fprintf(w, "識別：%s\n版本：%s\n", visible(e.ID, notSecret), e.Version())
	}
	switch {
	case withheld != "":
		fmt.Fprintf(w, "未顯示原因：%s\n", withheld)
		return false
	case unclear:
		fmt.Fprintf(w, "未顯示原因：提到%s，無法確認是否含有憑證。請使用者以識別在記憶庫中找到這一筆查看。\n", memory.SecretWords(all))
		return true
	}
	if e.Level != "" {
		fmt.Fprintf(w, "等級：%s，原因：%s，例外：%s\n", e.Level, e.Reason, listOrNone(e.Exceptions))
	}
	fmt.Fprintf(w, "%s\n", e.Body)
	return false
}
