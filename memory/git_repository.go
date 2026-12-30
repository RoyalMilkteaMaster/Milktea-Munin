package memory

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// repository 只用 Git 的底層命令。提交的內容因此就是檢查過的位元組，不經過 git add、過濾器或自動合併。
type repository struct {
	ctx       context.Context
	root, dir string // 記憶庫的實際位置，以及它的 Git 目錄
	env       []string
	remote    string             // 使用者確認過的遠端，空字串時拒絕任何連線命令
	deadline  time.Time          // 連線命令的期限，本機命令不受影響
	contents  map[string][]byte  // 讀過的 blob，內容由雜湊決定，不會改變
	trees     map[string]gitTree // 見 states
	warning   string             // 最近一次成功的命令寫在標準錯誤的訊息
}

// gitTree 是提交中的檔案，以 / 分隔的路徑對應內容。
type gitTree map[string]gitFile

type gitFile struct{ mode, id string }

// 提交者固定，避免 Git 以主機名稱與登入帳號自行組成身分，也不需使用者先設定。
const syncIdentity, syncEmail = "Munin", "munin@localhost"

func openRepository(ctx context.Context, dataRoot string) *repository {
	root := realPath(dataRoot)
	r := &repository{ctx: ctx, root: root, dir: gitDir(root), contents: map[string][]byte{}}
	sshCommand := os.Getenv("GIT_SSH_COMMAND")
	r.env = append(slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") }),
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(root), "LC_ALL=C",
		// 排程與啟動時沒有人能回答，登入由使用者本人完成。
		"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "GCM_INTERACTIVE=never",
		"GIT_AUTHOR_NAME="+syncIdentity, "GIT_AUTHOR_EMAIL="+syncEmail, "GIT_COMMITTER_NAME="+syncIdentity, "GIT_COMMITTER_EMAIL="+syncEmail)
	if out, _ := r.run(nil, "config", "core.sshCommand"); sshCommand == "" && len(out) == 0 {
		sshCommand = "ssh -o BatchMode=yes -o ConnectTimeout=10"
	}
	if sshCommand != "" {
		r.env = append(r.env, "GIT_SSH_COMMAND="+sshCommand)
	}
	return r
}

// gitDir 回傳記憶庫自己的 Git 目錄。.git 是檔案時（工作樹）依其內容取得。
func gitDir(root string) string {
	dir := filepath.Join(root, ".git")
	if data, err := readRegular(dir); err == nil {
		if target, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: "); ok {
			if dir = filepath.FromSlash(target); !filepath.IsAbs(dir) {
				dir = filepath.Join(root, dir)
			}
		}
	}
	return dir
}

// commonDir 是各工作樹共用的 Git 目錄，設定與分支都在那裡。dir 不是附加的工作樹時就是它自己。
func commonDir(dir string) (string, error) {
	data, found, err := readState(filepath.Join(dir, "commondir"), readRegular)
	if err != nil || !found {
		return dir, err
	}
	common := filepath.FromSlash(strings.TrimSpace(string(data)))
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	return common, nil
}

// HasRepository 表示記憶庫有自己的 Git，不含上層目錄的儲存庫。
func HasRepository(dataRoot string) bool { return dataRoot != "" && hasGit(realPath(dataRoot)) }

type gitError struct {
	command, detail string
	err             error
}

func (e *gitError) Error() string {
	return fmt.Sprintf("git %s 失敗：%s", e.command, strings.TrimSpace(e.detail+" "+e.err.Error()))
}
func (e *gitError) Unwrap() error { return e.err }

var networkCommands = []string{"ls-remote", "fetch", "push"}

var urlUser = regexp.MustCompile(`://[^/\s@]+@`)

func (r *repository) run(input []byte, args ...string) ([]byte, error) {
	return r.runWith(nil, input, args...)
}

func (r *repository) runWith(env []string, input []byte, args ...string) ([]byte, error) {
	ctx := r.ctx
	if slices.Contains(networkCommands, args[0]) {
		if r.remote == "" {
			return nil, &gitError{args[0], "", errors.New("遠端尚未確認，沒有連線")}
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, r.deadline)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = r.root, append(slices.Clone(r.env), env...), 2*time.Second
	cmd.Stdin = bytes.NewReader(input)
	var out, problem bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &problem
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		detail := urlUser.ReplaceAllString(strings.TrimSpace(problem.String()+"\n"+pushStatus(out.String())), "://")
		return out.Bytes(), &gitError{args[0], detail, err}
	}
	r.warning = problem.String()
	return out.Bytes(), nil
}

// pushStatus 取出 push --porcelain 寫在標準輸出的拒絕原因。
func pushStatus(out string) string {
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "!") {
			return line
		}
	}
	return ""
}

func (r *repository) line(args ...string) (string, error) {
	out, err := r.run(nil, args...)
	return strings.TrimSpace(string(out)), err
}

// commit 解析一個名稱，不存在時為空字串。
func (r *repository) commit(name string) string {
	id, err := r.line("rev-parse", "--verify", "--quiet", "--end-of-options", name+"^{commit}")
	if err != nil {
		return ""
	}
	return id
}

// branches 是 HEAD 與全部分支的提交，包含已取得、還沒合併的。還沒有任何提交時 head 為空字串。
// Git 列舉時略過讀不到或不見的分支而不回報錯誤，看起來與沒有相同，因此另外核對。
func (r *repository) branches() (head string, tips []string, err error) {
	head, err = r.line("rev-parse", "--verify", "--quiet", "HEAD")
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 1 {
		head, err = "", nil
	}
	if err != nil {
		return "", nil, err
	}
	common, err := commonDir(r.dir)
	if err != nil {
		return "", nil, err
	}
	refs, err := r.line("for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/", "refs/remotes/")
	if err != nil {
		return "", nil, err
	}
	var names []string
	for line := range strings.Lines(refs) {
		id, name, _ := strings.Cut(strings.TrimSpace(line), " ")
		tips, names = append(tips, id), append(names, name)
	}
	lost := strings.Contains(r.warning, "ignoring broken ref")
	for _, kind := range []string{"refs/heads", "refs/remotes"} {
		complete, err := refsListed(common, kind, names)
		if err != nil {
			return "", nil, err
		}
		lost = lost || !complete
	}
	packed, _, err := readState(filepath.Join(common, "packed-refs"), os.Stat)
	if err != nil {
		return "", nil, err
	}
	log, _, err := readState(filepath.Join(r.dir, "logs", "HEAD"), os.Stat)
	if err != nil {
		return "", nil, err
	}
	if lost || packed != nil && packed.Size() == 0 || head == "" && log != nil && log.Size() > 0 {
		return "", nil, &gitError{"for-each-ref", "分支的紀錄損壞或不見", errors.New("Git 沒有列出全部分支")}
	}
	slices.Sort(tips)
	return head, slices.Compact(tips), nil
}

// refsListed 核對 dir 中的 name 以下沒有 Git 略過而不回報的分支，names 是 Git 列出的。讀不到的資料夾是錯誤。
// 只看資料夾的名單，不開啟檔案，Git 讀不到檔案時會自己警告。連結不跟隨，Git 沒有由它列出任何分支時無法確認。
// 名稱以句點開頭或 .lock 結尾的不是分支，Git 也不看。
func refsListed(dir, name string, names []string) (bool, error) {
	path := filepath.Join(dir, filepath.FromSlash(name))
	info, found, err := readState(path, os.Lstat)
	switch {
	case !found || err != nil:
		return true, err
	case info.Mode().IsRegular():
		return true, nil
	case !info.IsDir():
		return slices.ContainsFunc(names, func(ref string) bool { return ref == name || strings.HasPrefix(ref, name+"/") }), nil
	}
	inside, _, err := readState(path, os.ReadDir)
	if err != nil {
		return false, err
	}
	for _, one := range inside {
		if strings.HasPrefix(one.Name(), ".") || strings.HasSuffix(one.Name(), ".lock") || one.Type().IsRegular() {
			continue
		}
		if ok, err := refsListed(dir, name+"/"+one.Name(), names); !ok || err != nil {
			return false, err
		}
	}
	return true, nil
}

func (r *repository) tree(commit string) (gitTree, error) {
	tree := gitTree{}
	if commit == "" {
		return tree, nil
	}
	out, err := r.run(nil, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	for item := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		about, path, ok := strings.Cut(item, "\t")
		if fields := strings.Fields(about); ok && len(fields) == 3 {
			tree[path] = gitFile{fields[0], fields[2]}
		}
	}
	return tree, nil
}

// gitState 是某處現在的內容。commit 只在它是提交時有值。
type gitState struct {
	place, commit string
	tree          gitTree
}

// inProgress 是每個工作樹各自的 HEAD 與進行中的操作。合併與暫存的修改另外讀取。
var inProgress = []string{"HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD", "BISECT_HEAD", "AUTO_MERGE"}

// states 列出 Git 中每一處現在的內容：全部 ref、每一筆 stash，以及每一個工作樹的 HEAD、索引與進行中的操作。
// 其他只在操作紀錄中的提交，例如 ORIG_HEAD、FETCH_HEAD 與 reflog，是先前的內容，不列出。
func (r *repository) states() (list []gitState, err error) {
	common, err := r.line("rev-parse", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(r.root, common)
	}
	linked, err := os.ReadDir(filepath.Join(common, "worktrees")) // git worktree list 也依據它
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	folders := map[string]string{"main/": common}
	for _, folder := range linked {
		folders["worktrees/"+folder.Name()+"/"] = filepath.Join(common, "worktrees", folder.Name())
	}
	own := realPath(r.dir)
	for prefix, dir := range folders {
		if realPath(dir) == own {
			delete(folders, prefix)
		}
	}
	folders[""] = r.dir // 排在最前面，相同的內容記在這個工作樹
	for _, prefix := range slices.Sorted(maps.Keys(folders)) {
		found, err := r.statesIn(folders[prefix], prefix)
		if errors.Is(err, fs.ErrNotExist) {
			continue // 沒有清乾淨的工作樹，Git 也不列出
		}
		if err != nil {
			return nil, err
		}
		list = append(list, found...)
	}
	return list, nil
}

func (r *repository) statesIn(dir, prefix string) (list []gitState, err error) {
	if _, err := os.Lstat(filepath.Join(dir, "HEAD")); err != nil {
		return nil, err
	}
	env := []string{"GIT_DIR=" + dir, "GIT_WORK_TREE=" + r.root} // 只讀取 Git 的紀錄，不看工作檔
	type name struct{ place, object string }
	var names []name
	for _, one := range inProgress {
		names = append(names, name{prefix + one, one})
	}
	// stash 形式的提交都由這裡加入：它自己是工作檔，第二、第三個 parent 是索引與未追蹤的檔案。第一個是暫存前的提交，屬於歷史。
	stash := func(place, object string) {
		names = append(names, name{place, object}, name{place, object + "^2"}, name{place, object + "^3"})
	}
	stash(prefix+"MERGE_AUTOSTASH", "MERGE_AUTOSTASH")
	for _, file := range []string{"MERGE_HEAD", "rebase-merge/autostash", "rebase-apply/autostash"} {
		ids, err := readRegular(filepath.Join(dir, filepath.FromSlash(file)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, id := range strings.Fields(string(ids)) {
			if file == "MERGE_HEAD" { // 一次合併多個分支時有多行
				names = append(names, name{prefix + file, id})
			} else {
				stash(prefix+file, id)
			}
		}
	}
	args := []string{"for-each-ref", "--format=%(refname)"}
	if prefix != "" { // 其他 ref 由各工作樹共用
		args = append(args, "refs/bisect/", "refs/worktree/", "refs/rewritten/")
	}
	refs, err := r.runWith(env, nil, args...)
	if err != nil {
		return nil, err
	}
	for _, ref := range strings.Fields(string(refs)) {
		names = append(names, name{ref, ref})
		if ref != "refs/stash" {
			continue
		}
		all, err := r.line("log", "-g", "--format=%H", ref) // ref 只指向最近的一筆
		if err != nil {
			return nil, err
		}
		for _, id := range strings.Fields(all) {
			stash("stash "+id, id)
		}
	}
	var wanted strings.Builder
	for _, one := range names {
		wanted.WriteString(one.object + "^{}\n")
	}
	out, err := r.runWith(env, []byte(wanted.String()), "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != len(names) {
		return nil, &gitError{"cat-file", "無法判讀儲存庫目前的內容", errors.New(lines[0])}
	}
	for i, one := range names {
		fields := strings.Fields(lines[i])
		if len(fields) != 3 || !slices.Contains([]string{"commit", "tree", "blob"}, fields[1]) {
			if strings.HasPrefix(one.object, "refs/") {
				return nil, &gitError{"cat-file", "無法讀取儲存庫的內容", errors.New(lines[i])}
			}
			continue // 沒有進行中的操作
		}
		state := gitState{place: one.place, tree: gitTree{"": {"100644", fields[0]}}} // 直接指向內容的 ref 沒有位置
		if fields[1] == "commit" {
			state.commit = fields[0]
		}
		if fields[1] != "blob" {
			if r.trees[fields[0]] == nil {
				tree, err := r.tree(fields[0])
				if err != nil {
					return nil, err
				}
				if r.trees == nil {
					r.trees = map[string]gitTree{}
				}
				r.trees[fields[0]] = tree
			}
			state.tree = r.trees[fields[0]]
		}
		list = append(list, state)
	}

	index, err := r.runWith(env, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	stages := map[string]gitTree{} // 衝突時同一個檔案有多個版本
	for item := range strings.SplitSeq(string(index), "\x00") {
		about, path, ok := strings.Cut(item, "\t")
		if fields := strings.Fields(about); ok && len(fields) == 3 {
			if stages[fields[2]] == nil {
				stages[fields[2]] = gitTree{}
			}
			stages[fields[2]][path] = gitFile{fields[0], fields[1]}
		}
	}
	for _, tree := range stages {
		list = append(list, gitState{place: prefix + "index", tree: tree})
	}
	return list, nil
}

// load 一次讀入多個 blob，之後以 content 取用。
func (r *repository) load(trees ...gitTree) error {
	missing := map[string]bool{}
	for _, tree := range trees {
		for _, file := range tree {
			if _, ok := r.contents[file.id]; !ok && (file.regular() || file.link()) {
				missing[file.id] = true
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	wanted := slices.Collect(maps.Keys(missing))
	out, err := r.run([]byte(strings.Join(wanted, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return err
	}
	for _, id := range wanted {
		header, rest, _ := bytes.Cut(out, []byte("\n"))
		fields := strings.Fields(string(header))
		if len(fields) != 3 || fields[0] != id || fields[1] != "blob" {
			return &gitError{"cat-file", "無法讀取儲存庫的內容", errors.New(string(header))}
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size+1 > len(rest) {
			return &gitError{"cat-file", "儲存庫的內容不完整", fmt.Errorf("%s", fields[2])}
		}
		r.contents[id], out = slices.Clone(rest[:size]), rest[size+1:]
	}
	return nil
}

// content 是 path 的內容，不存在時為 nil。呼叫前須先 load。
func (r *repository) content(tree gitTree, path string) []byte {
	file, ok := tree[path]
	if !ok {
		return nil
	}
	if data := r.contents[file.id]; data != nil {
		return data
	}
	return []byte{}
}

// regular 排除符號連結與子模組，它們沒有可檢查的正文。
func (f gitFile) regular() bool { return strings.HasPrefix(f.mode, "100") }

// link 是符號連結，內容是目標的路徑。
func (f gitFile) link() bool { return f.mode == "120000" }

func (r *repository) store(data []byte) (gitFile, error) {
	id, err := r.run(data, "hash-object", "-w", "--stdin")
	file := gitFile{"100644", strings.TrimSpace(string(id))}
	if err == nil {
		r.contents[file.id] = data
	}
	return file, err
}

// commitTree 建立提交但不移動分支。
func (r *repository) commitTree(tree gitTree, message string, parents ...string) (string, error) {
	index := filepath.Join(r.dir, "munin-index") // 不動使用者的索引
	os.Remove(index)
	defer os.Remove(index)
	env := []string{"GIT_INDEX_FILE=" + index}
	var list bytes.Buffer
	for path, file := range tree {
		fmt.Fprintf(&list, "%s %s\t%s\x00", file.mode, file.id, path)
	}
	if _, err := r.runWith(env, list.Bytes(), "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	id, err := r.runWith(env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	args := []string{"commit-tree", strings.TrimSpace(string(id)), "-m", message}
	for _, parent := range parents {
		if parent != "" {
			args = append(args, "-p", parent)
		}
	}
	return r.line(args...)
}

// receivedRef 記下其他設備的哪些變更還沒寫進工作檔，見 waiting。只在這台電腦。
const receivedRef = "refs/munin/received"

// waiting 列出 head 中尚未套用到工作檔的檔案，值是工作檔目前依據的版本，零值表示當時沒有這個檔案。
// 紀錄是一個提交：上一個提交是套用時的分支位置，兩者不同的檔案就是尚未套用的。
func (r *repository) waiting(head string) (map[string]gitFile, error) {
	list := map[string]gitFile{}
	record, parent := r.commit(receivedRef), r.commit(receivedRef+"^")
	if record == "" || parent == "" || head == "" {
		return list, nil
	}
	if base, _ := r.line("merge-base", parent, head); base != parent { // 分支沒有移到那裡，工作檔不受影響
		return list, nil
	}
	seen, err := r.tree(record)
	if err != nil {
		return nil, err
	}
	received, err := r.tree(parent)
	for name := range joinTrees(seen, received) {
		if seen[name] != received[name] {
			list[name] = seen[name]
		}
	}
	return list, err
}

// overlay 是工作檔實際依據的內容。
func overlay(tree gitTree, waiting map[string]gitFile) gitTree {
	seen := maps.Clone(tree)
	for name, file := range waiting {
		if delete(seen, name); file.id != "" {
			seen[name] = file
		}
	}
	return seen
}

// advance 將目前分支由 old 移到 commit，並記下尚未套用的檔案。索引只更新原本與 old 相同的項目。期間有其他提交時失敗，不覆蓋。
func (r *repository) advance(commit, old string, waiting map[string]gitFile) error {
	from, err := r.tree(old)
	if err != nil {
		return err
	}
	to, err := r.tree(commit)
	if err != nil {
		return err
	}
	record := strings.Repeat("0", len(commit)) // 沒有時一併移除
	if seen := overlay(to, waiting); !maps.Equal(seen, to) {
		if record, err = r.commitTree(seen, "munin: 尚未套用的變更", commit); err != nil {
			return err
		}
	}
	// 索引過時會讓使用者之後的手動提交還原其他設備的修改，因此先更新索引，失敗時再還原。
	if err := r.updateIndex(from, to); err != nil {
		return err
	}
	// 兩者一起更新，中斷時不會只剩其中一個。
	refs := "update " + receivedRef + " " + record + "\n"
	if commit != old {
		refs += "update HEAD " + commit + " " + cmp.Or(old, strings.Repeat("0", len(commit))) + "\n"
	}
	if _, err := r.run([]byte(refs), "update-ref", "-m", "munin", "--stdin"); err != nil {
		return errors.Join(err, r.updateIndex(to, from))
	}
	return nil
}

// updateIndex 把索引中與 from 相同的項目換成 to。其他項目是使用者自己暫存的內容，保留不動。
func (r *repository) updateIndex(from, to gitTree) error {
	out, err := r.run(nil, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	index := gitTree{}
	for item := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		about, path, ok := strings.Cut(item, "\t")
		if fields := strings.Fields(about); ok && len(fields) == 3 {
			if index[path] = (gitFile{fields[0], fields[1]}); fields[2] != "0" {
				index[path] = gitFile{"衝突", ""} // 使用者尚未處理完的合併
			}
		}
	}
	var removed, added, marks bytes.Buffer // 標記不在工作目錄，標明後 git status 與 git commit -a 才不會當成刪除
	for path, file := range from {
		if _, kept := to[path]; !kept && index[path] == file {
			fmt.Fprintf(&removed, "0 %s\t%s\x00", strings.Repeat("0", len(file.id)), path)
		}
	}
	for path, file := range to {
		if from[path] != file && index[path] == from[path] {
			fmt.Fprintf(&added, "%s %s\t%s\x00", file.mode, file.id, path)
			if classify(path) == classExcluded {
				marks.WriteString(path + "\x00")
			}
		}
	}
	if removed.Len()+added.Len() == 0 {
		return nil
	}
	if _, err = r.run(append(removed.Bytes(), added.Bytes()...), "update-index", "-z", "--index-info"); err != nil || marks.Len() == 0 {
		return err
	}
	_, _ = r.run(marks.Bytes(), "update-index", "-z", "--skip-worktree", "--stdin") // 只影響使用者看到的狀態，失敗時索引仍然正確
	return nil
}

type introducedFile struct {
	path    string
	gitFile           // 刪除時為零值
	before  []gitFile // 各個上一個提交中的版本
}

// introduced 列出 commits 的歷史中，尚未送到 remote 的提交各自加入、改動或刪除的檔案，合併提交只列與所有上一個提交都不同者。
func (r *repository) introduced(commits []string, remote string) (files []introducedFile, err error) {
	args := []string{"log", "-c", "--raw", "-z", "--no-abbrev", "--no-renames", "--root", "--no-show-signature", "--format="}
	args = append(args, commits...)
	if remote != "" {
		args = append(args, "--not", remote)
	}
	out, err := r.run(nil, args...)
	if err != nil {
		return nil, err
	}
	return files, rawLog(out, func(string) {}, func(file introducedFile) { files = append(files, file) })
}

// commitChange 是一個提交相對於它第一個上一個提交的變更，根提交是它的全部檔案。
type commitChange struct {
	id, parent string
	files      []introducedFile
}

// firstParentChanges 列出 commits 的全部歷史中每一個提交的 commitChange，沒有變更的提交也在內。
// 由任何一個根提交沿著它們重放，就得到每個提交完整的檔案清單，合併提交也一樣。
func (r *repository) firstParentChanges(commits []string) (list []commitChange, err error) {
	args := []string{"log", "--diff-merges=first-parent", "--raw", "-z", "--no-abbrev", "--no-renames", "--root", "--no-show-signature", "--format=%H %P"}
	out, err := r.run(nil, append(args, commits...)...)
	if err != nil {
		return nil, err
	}
	return list, rawLog(out, func(header string) {
		fields := append(strings.Fields(header), "")
		list = append(list, commitChange{id: fields[0], parent: fields[1]})
	}, func(file introducedFile) {
		list[len(list)-1].files = append(list[len(list)-1].files, file)
	})
}

// rawLog 判讀 git log --raw -z 的輸出：每個提交先是 --format 的那一行（空的不算），再是它的每個檔案。
func rawLog(out []byte, header func(line string), each func(file introducedFile)) error {
	items := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(items); i++ {
		about := strings.TrimLeft(items[i], "\n")
		fields := strings.Fields(strings.TrimLeft(about, ":"))
		parents := len(about) - len(strings.TrimLeft(about, ":"))
		if parents == 0 {
			if about != "" {
				header(about)
			}
			continue
		}
		if len(fields) != 2*parents+3 {
			return &gitError{"log", "無法判讀尚未送出的歷史", errors.New(about)}
		}
		i++
		file := introducedFile{path: items[i]}
		for n := range parents + 1 {
			version := gitFile{fields[n], fields[parents+1+n]}
			if strings.Trim(version.id, "0") == "" {
				version = gitFile{}
			}
			if n == parents {
				file.gitFile = version
			} else {
				file.before = append(file.before, version)
			}
		}
		each(file)
	}
	return nil
}

// failureKind 是 Keeper 與通知使用的錯誤類別。
func failureKind(err error) string {
	var git *gitError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case !errors.As(err, &git):
		return "storage"
	}
	has := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(git.detail, part) })
	}
	switch {
	case !slices.Contains(networkCommands, git.command):
		return "storage"
	case has("Authentication failed", "Permission denied", "could not read Username", "could not read Password", "terminal prompts disabled",
		"error: 401", "error: 403", "Repository not found", "Host key verification failed"):
		return "auth"
	case has("Could not resolve", "unable to access", "Connection refused", "Connection timed out", "Network is unreachable", "No route to host",
		"does not appear to be a git repository", "Could not read from remote repository", "Connection reset", "Connection closed", "early EOF"):
		return "offline"
	}
	return "other"
}

// overtaken 表示推送前另一台設備已先更新遠端，重新合併即可。
func overtaken(err error) bool {
	var git *gitError
	return errors.As(err, &git) && git.command == "push" && slices.ContainsFunc([]string{"(fetch first)", "(non-fast-forward)", "cannot lock ref",
		"failed to update ref", "incorrect old value"}, func(part string) bool { return strings.Contains(git.detail, part) })
}
