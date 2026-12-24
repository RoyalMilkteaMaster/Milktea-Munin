package memory

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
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
	remote    string            // 使用者確認過的遠端，空字串時拒絕任何連線命令
	deadline  time.Time         // 連線命令的期限，本機命令不受影響
	contents  map[string][]byte // 讀過的 blob，內容由雜湊決定，不會改變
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
	if data, err := os.ReadFile(dir); err == nil {
		if target, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: "); ok {
			if dir = filepath.FromSlash(target); !filepath.IsAbs(dir) {
				dir = filepath.Join(root, dir)
			}
		}
	}
	return dir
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

// load 一次讀入多個 blob，之後以 content 取用。
func (r *repository) load(trees ...gitTree) error {
	missing := map[string]bool{}
	for _, tree := range trees {
		for _, file := range tree {
			if _, ok := r.contents[file.id]; !ok && file.regular() {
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

// texts 是 tree 中已載入的一般檔案。
func (r *repository) texts(tree gitTree) map[string][]byte {
	files := map[string][]byte{}
	for name, file := range tree {
		if file.regular() {
			files[name] = r.contents[file.id]
		}
	}
	return files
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
	var removed, added bytes.Buffer
	for path, file := range from {
		if _, kept := to[path]; !kept && index[path] == file {
			fmt.Fprintf(&removed, "0 %s\t%s\x00", strings.Repeat("0", len(file.id)), path)
		}
	}
	for path, file := range to {
		if from[path] != file && index[path] == from[path] {
			fmt.Fprintf(&added, "%s %s\t%s\x00", file.mode, file.id, path)
		}
	}
	if removed.Len()+added.Len() == 0 {
		return nil
	}
	_, err = r.run(append(removed.Bytes(), added.Bytes()...), "update-index", "-z", "--index-info")
	return err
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
	items := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(items); i++ {
		about := strings.TrimLeft(items[i], "\n")
		fields := strings.Fields(strings.TrimLeft(about, ":"))
		parents := len(about) - len(strings.TrimLeft(about, ":"))
		if parents == 0 {
			continue
		}
		if len(fields) != 2*parents+3 {
			return nil, &gitError{"log", "無法判讀尚未送出的歷史", errors.New(about)}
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
		files = append(files, file)
	}
	return files, nil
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
