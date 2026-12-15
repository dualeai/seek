package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
)

// The graph expansion turns the resolved operands into the final nodes of a
// search before any index build or route decision. A node is a folder root or
// a Git work tree. The expansion runs once per search, in parallel, and finds
// each node once, keyed by the file identity of its root.
// Each edge kind follows one rule:
//
//   - Folder -> Folder: the walk descends into each subdirectory. A folder
//     belongs to the node whose walk reaches it.
//   - Folder -> Git: a subdirectory whose `.git` entry belongs to it
//     (detectGitBoundary). That is a `.git` directory that holds HEAD,
//     objects, and refs, or a `.git` file that points to a Git directory of
//     that subdirectory. Git decides any other `.git` entry.
//   - Git -> Git: an untracked nested repository (Git lists it as one
//     "? dir/" entry) and a checked-out gitlink (index mode 160000).
//   - A folder inside a Git node belongs to that node.
//   - Git -> Git-ignored folder: no edge. Name the folder as an operand to
//     search it.
//   - Symlink: no edge. Seek resolves a symlink only in an operand.
//   - Bare repository: no edge, no content, and no Git process.
//   - Mount point: crossed.
//
// A directory whose `.git` entry Git cannot use (unreadable, dubious owner,
// corrupt, or a broken `gitdir:` line) is a failed node. A `.git` entry that
// names the Git directory of another work tree (foreignGitDir) also makes a
// failed node. A failed node gives one warning, and no other node indexes its
// files. A stray `.git` entry that names no repository (strayGitEntry) is not
// a boundary. No walk indexes a `.git` entry. A child that git ls-files lists
// stays a node when the git status of its parent fails (expandGitNode).

// graphExpansion holds the nodes that the expansion found. Every task runs on
// one errgroup; slots bounds the tasks that run Git or walk at the same time.
type graphExpansion struct {
	ctx     context.Context
	group   *errgroup.Group
	slots   chan struct{}
	mu      sync.Mutex
	git     map[string]*externalGitRoot // by root identity
	folders map[corpusID]*node
}

// expandGraph returns the nodes of a search: the seed nodes and every node
// below them, sorted by root. A failed node, a seed too, is one warning.
func expandGraph(ctx context.Context, seeds plannedExternalOperands) ([]node, error) {
	group, gctx := errgroup.WithContext(ctx)
	x := &graphExpansion{
		ctx:     gctx,
		group:   group,
		slots:   make(chan struct{}, runtime.GOMAXPROCS(0)),
		git:     make(map[string]*externalGitRoot),
		folders: make(map[corpusID]*node),
	}
	for _, root := range seeds.gitRoots {
		x.addGitNode(root.paths, root.operands)
	}
	for _, root := range seeds.roots {
		x.addFolderNode(root)
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Wait canceled the group context. The tasks are done, so the warnings of
	// the plan step use the search context.
	x.ctx = ctx
	return x.plans()
}

// run starts one expansion task. The task waits for a slot inside its own
// goroutine, so a running task can start more tasks without blocking.
func (x *graphExpansion) run(task func() error) {
	x.group.Go(func() error {
		select {
		case x.slots <- struct{}{}:
			defer func() { <-x.slots }()
		case <-x.ctx.Done():
			return x.ctx.Err()
		}
		return task()
	})
}

// nodeError skips a failed node, a seed node too, with one warning: the
// search goes on without it. A cancellation and an environment
// failure stop the expansion. node and root are as in warnSkippedNode.
func (x *graphExpansion) nodeError(node, root string, err error) error {
	if stop := commandStop(x.ctx, err); stop != nil {
		return stop
	}
	warnSkippedNode(x.ctx, node, root, err)
	return nil
}

// addGitNode adds a Git node, or widens the scope of a node already found.
// operands are the paths of the node that the search covers; the root path
// covers the whole node. A node reached through another spelling of its root
// (letter case, a symlink) keeps its first root: the operands move onto it.
func (x *graphExpansion) addGitNode(paths gitPaths, operands []gitScopeOperand) {
	root := canonicalCorpusPath(paths.RepoDir)
	key, err := filesystemIdentity(root)
	if err != nil {
		x.group.Go(func() error {
			return x.nodeError(root, root, fmt.Errorf("stat Git root: %w", err))
		})
		return
	}
	x.mu.Lock()
	gitRoot, found := x.git[key]
	if !found {
		gitRoot = &externalGitRoot{paths: paths}
		x.git[key] = gitRoot
	}
	nodeRoot := canonicalCorpusPath(gitRoot.paths.RepoDir)
	widened := false
	for _, operand := range operands {
		if rel, ok := relWithin(root, operand.path); ok {
			operand.path = filepath.Join(nodeRoot, rel)
		}
		if !slices.ContainsFunc(gitRoot.operands, func(covering gitScopeOperand) bool { return pathWithin(covering.path, operand.path) }) {
			gitRoot.operands = append(gitRoot.operands, operand)
			widened = true
		}
	}
	// Only a wider scope can hold a child that the expansion did not add yet.
	var children []string
	if widened {
		children = gitRoot.childrenInScope()
	}
	x.mu.Unlock()
	if !found {
		x.run(func() error { return x.expandGitNode(gitRoot) })
	}
	for _, child := range children {
		x.addGitChild(nodeRoot, child)
	}
}

// expandGitNode captures a Git node with one git status and one git ls-files.
// Then it adds the nested repositories inside its scope. They are the "? dir/"
// entries and changed gitlinks of git status, and the gitlinks of git
// ls-files. git status reads a private copy of the index when it can
// (gitRepoState). Neither command writes the index of the work tree, so git
// ls-files runs while git status runs.
//
// The gitlinks join the graph when git ls-files ends. git status walks the
// untracked files and takes most of the capture time. So the capture of a
// child runs while the git status of its parent runs. A child that joined
// stays a node when the git status of its parent fails, and gives its own
// warnings.
//
// This task builds the git ls-files command before git status starts. The
// build reads the repository config, so git status then finds the config in
// the memo (readRepoGitConfig). The git ls-files task takes no slot: this task
// holds a slot and waits for it. It is a group task, so the group counts it
// while it starts the tasks of the children.
//
// The task plans the corpus of the node once (buildGitCorpusPlan). git status
// reads the cache folder of that plan for its index copy, and the plan step
// completes the same plan (plans). A plan error leaves the status on the index
// of the work tree, and the plan step reports the error.
func (x *graphExpansion) expandGitNode(node *externalGitRoot) error {
	plan, planErr := buildGitCorpusPlan(node.paths.RepoDir, node.paths.CommonDir)
	root := plan.root
	if planErr != nil {
		root = canonicalCorpusPath(node.paths.RepoDir)
	}
	cmd := newGitCommand(x.ctx, node.paths.RepoDir, "ls-files", "-z", "--stage")
	listed := make(chan error, 1)
	x.group.Go(func() error {
		out, err := gitOutput(x.ctx, cmd, "git ls-files")
		if err == nil {
			var gitlinks []string
			for record := range strings.SplitSeq(string(out), "\x00") {
				if _, rel, ok := strings.Cut(record, "\t"); ok && rel != "" && strings.HasPrefix(record, gitlinkMode+" ") {
					gitlinks = append(gitlinks, filepath.Join(root, filepath.FromSlash(rel)))
				}
			}
			x.addChildren(node, root, func() { node.children = append(node.children, gitlinks...) })
		}
		listed <- err
		// The node gets the error: a failed node must not cancel the group.
		return nil
	})
	state, err := gitRepoState(x.ctx, node.paths, plan.cacheDir)
	// When both commands fail, the node reports the git status error.
	if listErr := <-listed; err == nil {
		err = listErr
	}
	if err != nil {
		// The error names the work tree and its index directory, as an index
		// failure does.
		return x.nodeError(node.paths.RepoDir, node.paths.RepoDir, newCorpusError(corpusKindGit, node.paths.RepoDir, plan.indexDir, err))
	}
	x.addChildren(node, root, func() {
		node.state, node.captured = state, true
		node.plan, node.planErr = plan, planErr
		for _, rel := range state.Children {
			if rel != "" {
				node.children = append(node.children, filepath.Join(root, filepath.FromSlash(rel)))
			}
		}
	})
	return nil
}

// addChildren runs update under the expansion lock. Then it adds the children
// of node inside its scope that it did not add before (childrenInScope).
func (x *graphExpansion) addChildren(node *externalGitRoot, root string, update func()) {
	x.mu.Lock()
	update()
	inScope := node.childrenInScope()
	x.mu.Unlock()
	for _, child := range inScope {
		x.addGitChild(root, child)
	}
}

// addGitChild adds the repository that Git listed at dir below parentRoot.
// A child is a real directory strictly below its parent. A symlink is no edge,
// and a gitlink replaced by a file is content of the parent.
func (x *graphExpansion) addGitChild(parentRoot, dir string) {
	x.run(func() error {
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return nil
		}
		paths, ok, err := classifyGitDir(x.ctx, dir)
		if err != nil {
			return x.nodeError(dir, dir, err)
		}
		childRoot := canonicalCorpusPath(paths.RepoDir)
		if !ok || childRoot == parentRoot || !pathWithin(parentRoot, childRoot) {
			return nil
		}
		x.addGitNode(paths, []gitScopeOperand{{path: childRoot, dir: true}})
		return nil
	})
}

// addFolderNode adds a folder seed. The walk of a directory seed finds the Git
// nodes below it.
func (x *graphExpansion) addFolderNode(root externalRoot) {
	plan, err := planFolderCorpus(root.path, root.info)
	if err != nil {
		x.group.Go(func() error { return x.nodeError(root.path, root.path, err) })
		return
	}
	x.mu.Lock()
	_, found := x.folders[plan.id]
	if !found {
		x.folders[plan.id] = &plan
	}
	x.mu.Unlock()
	if found {
		return
	}
	// A file root is captured too: its read binds the vectors through the
	// capture's state. Each Git node that the walk finds starts its capture at
	// once, so its Git processes run during the rest of the walk.
	x.run(func() error {
		capture, err := captureFolderNode(x.ctx, plan, func(paths gitPaths) {
			x.addGitNode(paths, []gitScopeOperand{{path: canonicalCorpusPath(paths.RepoDir), dir: true}})
		})
		if err != nil {
			// A root that cannot be read fails its node: the expansion drops
			// the plan, and the search goes on with the other nodes.
			x.mu.Lock()
			delete(x.folders, plan.id)
			x.mu.Unlock()
			return x.nodeError(plan.root, plan.displayRoot, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, err))
		}
		x.mu.Lock()
		x.folders[plan.id].folder = capture
		x.mu.Unlock()
		return nil
	})
}

// plans builds one node per root. A folder seed that the walk of another
// folder seed reaches is part of that node, so plans drops it.
func (x *graphExpansion) plans() ([]node, error) {
	plans := make([]node, 0, len(x.git)+len(x.folders))
	for _, root := range x.git {
		if !root.captured {
			// The node failed: its capture gave one warning.
			continue
		}
		plan, err := root.plan, root.planErr
		if err == nil {
			plan, err = scopeGitPlan(plan, root.paths, root.operands)
		}
		if err != nil {
			if err := x.nodeError(root.paths.RepoDir, root.paths.RepoDir, err); err != nil {
				return nil, err
			}
			continue
		}
		plan.gitState = &capture[repoState]{value: root.state}
		plans = append(plans, plan)
	}
	byRoot := make(map[string][]*node, len(x.folders))
	for _, plan := range x.folders {
		if plan.folder != nil {
			byRoot[plan.root] = append(byRoot[plan.root], plan)
		}
	}
	for _, plan := range x.folders {
		if folderNodeCovered(plan, byRoot) {
			continue
		}
		warnUnreadableFolders(*plan)
		plans = append(plans, *plan)
	}
	sort.Slice(plans, func(i, j int) bool {
		if plans[i].root != plans[j].root {
			return plans[i].root < plans[j].root
		}
		return plans[i].kind < plans[j].kind
	})
	return plans, nil
}

// folderNodeCovered reports whether the walk of another folder node reaches
// the root of plan. The root must be at or below the root of that node, and
// at or below no directory that its walk did not enter. byRoot holds the
// captured folder nodes by root. The check looks up only the paths that hold
// the root (pathHolders). So a search with many file operands does not
// compare each node with all others.
func folderNodeCovered(plan *node, byRoot map[string][]*node) bool {
	holders := pathHolders(plan.root)
	for _, root := range holders {
		for _, other := range byRoot[root] {
			if other.id == plan.id {
				continue
			}
			if !slices.ContainsFunc(holders, func(dir string) bool {
				_, skipped := other.folder.skipDirs[dir]
				return skipped
			}) {
				return true
			}
		}
	}
	return false
}

// pathHolders returns every root that holds path (pathWithin): path itself,
// each prefix of path that ends before a separator, and the root "/".
func pathHolders(path string) []string {
	holders := []string{path}
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == filepath.Separator {
			holders = append(holders, path[:i])
		}
	}
	if sep := string(filepath.Separator); path != sep && strings.HasPrefix(path, sep) {
		holders = append(holders, sep)
	}
	return holders
}

// childrenInScope returns the known children inside the operands of node that
// it did not return before. So the expansion adds each child once, also a
// child that node.children holds twice. The caller holds the expansion lock.
func (node *externalGitRoot) childrenInScope() []string {
	var out []string
	for _, child := range node.children {
		if _, done := node.emitted[child]; done {
			continue
		}
		if slices.ContainsFunc(node.operands, func(operand gitScopeOperand) bool { return pathWithin(operand.path, child) }) {
			if node.emitted == nil {
				node.emitted = make(map[string]struct{})
			}
			node.emitted[child] = struct{}{}
			out = append(out, child)
		}
	}
	return out
}

// classifyGitDir decides whether dir, which holds a `.git` entry, is the root
// of a Git node. It returns false and no error for a stray `.git` entry: dir
// is plain content. An error means that Git cannot use the `.git` entry for
// dir, or that the entry names the Git directory of another work tree
// (foreignGitDir).
func classifyGitDir(ctx context.Context, dir string) (gitPaths, bool, error) {
	paths, status := detectGitBoundary(dir)
	switch status {
	case boundaryConfirmed:
		return paths, true, nil
	case notBoundary:
		return gitPaths{}, false, nil
	}
	if strayGitEntry(dir) {
		return gitPaths{}, false, nil
	}
	if _, err := os.Lstat(filepath.Join(dir, gitEntryName)); errors.Is(err, fs.ErrPermission) {
		// Seek cannot read the directory: Git would fail on it too, and its
		// message would blame Git.
		return gitPaths{}, false, newPathOperandError(pathOperandRead, dir, err)
	}
	if owner, ok := foreignGitDir(dir); ok {
		return gitPaths{}, false, fmt.Errorf("%s points to the Git directory of %s", filepath.Join(dir, gitEntryName), owner)
	}
	paths, err := resolveGitPaths(ctx, dir)
	if err != nil {
		return gitPaths{}, false, err
	}
	if !sameFile(paths.RepoDir, dir) {
		return gitPaths{}, false, fmt.Errorf("git does not use %s", filepath.Join(dir, gitEntryName))
	}
	// Git prints the on-disk letter case; the node keeps the walked spelling,
	// so it stays below its parent by path.
	paths.RepoDir = dir
	return paths, true, nil
}

// strayGitEntry reports a `.git` entry that names no repository. That is a
// file without a `gitdir:` line, or a readable directory that Git's
// is_git_directory rejects. Git rejects a directory with no HEAD, or with no
// commondir file and no objects or no refs directory. Git ignores such a
// directory and goes on to the parent.
// Git's own message cannot tell these apart from an unreadable repository, so
// only a missing entry counts, never an unreadable one.
func strayGitEntry(dir string) bool {
	gitPath := filepath.Join(dir, ".git")
	info, err := os.Lstat(gitPath)
	if err != nil {
		return false
	}
	switch {
	case info.Mode().IsRegular():
		line, err := readFirstLineNoFollow(gitPath)
		return err == nil && !strings.HasPrefix(line, "gitdir:")
	case info.IsDir():
		missing := func(name string) bool {
			_, err := os.Lstat(filepath.Join(gitPath, name))
			return errors.Is(err, fs.ErrNotExist)
		}
		if missing("HEAD") {
			return true
		}
		return missing("commondir") && (missing("objects") || missing("refs"))
	default:
		return false
	}
}

// foreignGitDir reports a `.git` entry whose Git directory belongs to another
// work tree. That Git directory is one of these:
//
//   - the `.git` directory of another work tree;
//   - the admin directory of a linked worktree whose back-reference names
//     another `.git` file;
//   - a `.git` directory whose commondir names another repository.
//
// Git would accept it and make dir a second work tree of that repository,
// which shows that repository's files here and rewrites its index. It
// resolves the symlinks in the target first. A separate Git directory names no
// owner, so Git decides.
func foreignGitDir(dir string) (string, bool) {
	gitPath := filepath.Join(dir, gitEntryName)
	info, err := os.Lstat(gitPath)
	if err != nil {
		return "", false
	}
	target := gitPath
	switch {
	case info.Mode()&os.ModeSymlink != 0:
	case info.Mode().IsRegular():
		if target, err = parseGitFilePointer(gitPath); err != nil {
			return "", false
		}
	case info.IsDir():
		// A `.git` directory takes its objects and refs from its commondir:
		// a hand-made one would read another repository.
		if common := readCommonDir(gitPath); common != gitPath {
			return common, true
		}
		return "", false
	default:
		return "", false
	}
	real, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", false
	}
	if strings.EqualFold(filepath.Base(real), gitEntryName) {
		owner := filepath.Dir(real)
		return owner, ownsWorkTree(owner, dir)
	}
	if readCommonDir(real) != real {
		if owner, ok := worktreeAdminOwner(real); ok && !sameFile(owner, gitPath) {
			return filepath.Dir(owner), true
		}
	}
	return "", false
}

// ownsWorkTree reports an owner directory that is another work tree: outside
// dir, and holding more than its `.git` entry. A store of Git directories, or a
// Git directory kept inside dir, is no other work tree.
func ownsWorkTree(owner, dir string) bool {
	if sameFile(owner, dir) || pathWithin(canonicalCorpusPath(dir), canonicalCorpusPath(owner)) {
		return false
	}
	entries, err := os.ReadDir(owner)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !isGitEntry(owner, entry.Name()) {
			return true
		}
	}
	return false
}

// worktreeAdminOwner returns the `.git` file that the back-reference of a
// linked worktree's admin directory names, when that file exists.
func worktreeAdminOwner(admin string) (string, bool) {
	owner, ok := readGitPathFile(admin, "gitdir")
	if !ok {
		return "", false
	}
	if _, err := os.Stat(owner); err != nil {
		return "", false
	}
	return owner, true
}

// sameFile reports whether a and b, after symlinks, name the same file.
func sameFile(a, b string) bool {
	aInfo, err := os.Stat(a)
	if err != nil {
		return false
	}
	bInfo, err := os.Stat(b)
	return err == nil && os.SameFile(aInfo, bInfo)
}

// folderBoundaries records what the walk of a folder node found below its
// root. It passes each Git root to gitRoot, which the expansion sets to add the
// node (addGitNode).
type folderBoundaries struct {
	mu       sync.Mutex
	skipDirs map[string]struct{}
	gitRoot  func(gitPaths)
}

// claim reports whether dir, a directory below the walk root, is not content
// of the walked node. Such a directory is a Git node, a failed node, or a bare
// repository. It records each such directory, and passes a Git node to
// gitRoot. entries is the listing of dir.
func (b *folderBoundaries) claim(ctx context.Context, dir string, entries []os.DirEntry) bool {
	gitEntry, bare := gitListingMarks(dir, entries)
	// A HEAD file that names no ref and no commit makes a plain folder, as for
	// Git.
	bare = bare && validGitHead(filepath.Join(dir, "HEAD"))
	if !gitEntry && !bare {
		return false
	}
	var paths gitPaths
	isNode := false
	if gitEntry {
		var err error
		paths, isNode, err = classifyGitDir(ctx, dir)
		if err != nil {
			warnSkippedNode(ctx, dir, dir, err)
		} else if !isNode {
			return false
		}
	}
	b.mu.Lock()
	b.skipDirs[dir] = struct{}{}
	b.mu.Unlock()
	if isNode {
		b.gitRoot(paths)
	}
	return true
}

// gitListingMarks reads the Git marks in the listing of dir. The marks are a
// `.git` entry, and the HEAD file and objects and refs directories of a bare
// repository.
func gitListingMarks(dir string, entries []os.DirEntry) (gitEntry, bare bool) {
	var head, objects, refs bool
	for _, entry := range entries {
		switch name := entry.Name(); {
		case isGitEntry(dir, name):
			gitEntry = true
		case name == "HEAD":
			head = entry.Type().IsRegular() || entry.Type()&os.ModeSymlink != 0
		case name == "objects":
			objects = entry.IsDir()
		case name == "refs":
			refs = entry.IsDir()
		}
	}
	return gitEntry, !gitEntry && head && objects && refs
}

// validGitHead reports a HEAD file that Git accepts (validate_headref). Git
// accepts a symbolic ref below refs/, or a line that starts with an object ID
// in hex of either case. Text after the ID does not matter.
func validGitHead(path string) bool {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		// An old-style symbolic HEAD.
		target, err := os.Readlink(path)
		return err == nil && strings.HasPrefix(target, "refs/")
	}
	f, err := openNoFollow(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	// Git reads at most 255 bytes of HEAD, so a ref that ends after them is
	// not valid.
	var buf [255]byte
	n, _ := io.ReadFull(f, buf[:])
	line := string(buf[:n])
	if ref, ok := strings.CutPrefix(line, "ref:"); ok {
		// Git skips only spaces, tabs, and line ends after "ref:" (its
		// isspace). It rejects a HEAD with \v or \f there.
		return strings.HasPrefix(strings.TrimLeft(ref, " \t\r\n"), "refs/")
	}
	const sha1HexDigits = 40
	if len(line) < sha1HexDigits {
		return false
	}
	return strings.Trim(line[:sha1HexDigits], "0123456789abcdefABCDEF") == ""
}

// isGitEntry reports the Git entry of dir: ".git", or another spelling that
// the file system maps to it (a case-insensitive file system).
func isGitEntry(dir, name string) bool {
	if name == gitEntryName {
		return true
	}
	if !strings.EqualFold(name, gitEntryName) {
		return false
	}
	entry, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		return false
	}
	canonical, err := os.Lstat(filepath.Join(dir, gitEntryName))
	return err == nil && os.SameFile(entry, canonical)
}
