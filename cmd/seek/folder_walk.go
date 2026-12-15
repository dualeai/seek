package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// gitEntryName is the name of the Git entry that no folder walk indexes. A Git
// directory holds Git internals, and a `.git` file only points to one. Names
// compare without case: on a case-insensitive file system Git finds ".GIT".
const gitEntryName = ".git"

// folderCapture is what the graph expansion's walk of a folder node found. The
// state and the files serve every preparation of the command until a route
// sees the tree change. The skip set serves every walk of the node. The graph
// expansion warns about the unreadable folders of a kept node only.
type folderCapture struct {
	capture[folderWalk]
	// skipDirs are the directories below the root that hold no content of
	// this node. They are Git nodes, failed nodes, bare repositories, and
	// directories that the walk could not read (recordUnreadable). They are
	// never stale.
	skipDirs map[string]struct{}
}

// current returns the captured walk while no route has seen a change; a nil
// capture has none.
func (c *folderCapture) current() (folderWalk, bool) {
	if c == nil {
		return folderWalk{}, false
	}
	return c.capture.current()
}

// invalidate marks the capture stale once a route sees the tree change; a nil
// capture does nothing.
func (c *folderCapture) invalidate() {
	if c != nil {
		c.capture.invalidate()
	}
}

// warnUnreadableFolders writes the one unreadable-folder warning of a kept
// folder node.
func warnUnreadableFolders(plan node) {
	if plan.folder == nil || plan.folder.value.unreadable == 0 {
		return
	}
	slog.Warn("Some folders could not be read; their files are not searched",
		"root", plan.displayRoot, "folders", plan.folder.value.unreadable, "first", plan.folder.value.firstUnreadable)
}

// captureFolderNode walks a folder node once for the graph expansion and
// returns the capture. It passes each Git root below the node to gitRoot as
// soon as the walk finds it (folderBoundaries).
func captureFolderNode(ctx context.Context, plan node, gitRoot func(gitPaths)) (*folderCapture, error) {
	found := &folderBoundaries{skipDirs: make(map[string]struct{}), gitRoot: gitRoot}
	walk, err := walkFolderNode(ctx, plan, true, found)
	if err != nil {
		return nil, err
	}
	return &folderCapture{capture: capture[folderWalk]{value: walk}, skipDirs: found.skipDirs}, nil
}

// folderSkipDirs returns the directories that the walk of plan does not enter.
func folderSkipDirs(plan node) map[string]struct{} {
	if plan.folder == nil {
		return nil
	}
	return plan.folder.skipDirs
}

// folderCorpusState walks the node and returns its state and its files,
// sorted by name.
func folderCorpusState(ctx context.Context, plan node) (string, []folderCandidate, error) {
	walk, err := walkFolderNode(ctx, plan, true, nil)
	return walk.stateHash, walk.selected, err
}

// folderCorpusFingerprint walks the node and returns its state and its file
// count, with no file list.
func folderCorpusFingerprint(ctx context.Context, plan node) (string, int, error) {
	walk, err := walkFolderNode(ctx, plan, false, nil)
	return walk.stateHash, walk.selectedCount, err
}

// folderWalk is the result of one walk of a folder node.
type folderWalk struct {
	stateHash     string
	selectedCount int
	// selected are the files, sorted by name; set when the walk collects them.
	selected        []folderCandidate
	unreadable      int
	firstUnreadable string
}

// dirIdentity is the file identity of a directory.
type dirIdentity struct {
	dev, ino uint64
}

// folderDirIdentity reads the identity of an open directory. Tests replace it
// to give two directories one identity, as a bind mount of a directory does.
// Only root can make a bind mount, so a test cannot make that tree on disk.
var folderDirIdentity = func(f *os.File) (dirIdentity, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return dirIdentity{}, err
	}
	return dirIdentity{dev: uint64(st.Dev), ino: st.Ino}, nil
}

// fileIsDataless reports a cloud-only file (SF_DATALESS). Tests replace it to
// mark a file as cloud-only. Only the macOS file provider sets that flag: the
// kernel drops it from a chflags call, and Linux has no such flag.
var fileIsDataless = func(_ string, st *unix.Stat_t) bool {
	return statDataless(st)
}

// walkFolderNode walks one folder node. Directories go through one shared
// queue that every worker takes from (GOMAXPROCS workers). Each directory gets
// its own digest. The state hash combines the digests in the order of their
// relative paths, so worker timing never changes it. found is set only
// for the graph expansion's walk, which records the boundaries; every later
// walk skips the recorded directories. The root is a file or a directory
// (planFolderCorpus).
func walkFolderNode(ctx context.Context, plan node, collect bool, found *folderBoundaries) (folderWalk, error) {
	if plan.rootType == rootTypeFile {
		return walkFolderFileRoot(plan, collect)
	}
	w := &folderWalker{
		ctx:      ctx,
		collect:  collect,
		found:    found,
		skipDirs: folderSkipDirs(plan),
		visited:  make(map[dirIdentity]string),
	}
	w.cond = sync.NewCond(&w.mu)
	w.push(plan.root, "")
	var workers sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		workers.Go(w.work)
	}
	workers.Wait()
	if w.err != nil {
		return folderWalk{}, w.err
	}
	if err := ctx.Err(); err != nil {
		return folderWalk{}, err
	}
	return w.result(plan), nil
}

// walkFolderFileRoot captures a single-file node.
func walkFolderFileRoot(plan node, collect bool) (folderWalk, error) {
	candidate, regular, err := lstatFolderCandidate(filepath.Base(plan.root), plan.root)
	if err != nil {
		return folderWalk{}, fmt.Errorf("read file root: %w", err)
	}
	if !regular {
		return folderWalk{}, fmt.Errorf("unsupported file root: %s", plan.root)
	}
	h := newFolderStateHasher(plan)
	appendFolderCandidateHash(h, candidate)
	walk := folderWalk{stateHash: finishFolderStateHash(h), selectedCount: 1}
	if collect {
		walk.selected = []folderCandidate{candidate}
	}
	return walk, nil
}

// folderWalker is the shared state of one directory walk.
type folderWalker struct {
	ctx      context.Context
	collect  bool
	found    *folderBoundaries
	skipDirs map[string]struct{}

	mu      sync.Mutex
	cond    *sync.Cond
	queue   []folderDirJob
	pending int // queued and running jobs
	err     error
	// visited maps each directory identity to the smallest relative path
	// that reached it. The walk cuts a loop at its inner path, because it
	// always walks an ancestor before its descendants. Of two other paths to
	// one directory, it keeps the smallest, so timing does not change the
	// result.
	visited map[dirIdentity]string
	dirs    []folderDirResult

	unreadable      int
	firstUnreadable string
}

// folderDirJob is one directory to visit: its path and its path below the
// root.
type folderDirJob struct {
	path, rel string
}

// folderDirResult is one directory's share of the state.
type folderDirResult struct {
	rel        string
	identity   dirIdentity
	digest     uint64
	files      int
	candidates []folderCandidate
}

// push queues one directory and wakes one waiting worker.
func (w *folderWalker) push(path, rel string) {
	w.mu.Lock()
	w.queue = append(w.queue, folderDirJob{path: path, rel: rel})
	w.pending++
	w.mu.Unlock()
	w.cond.Signal()
}

// next returns the next job. It returns false when the walk is over: every
// job ran, or one failed.
func (w *folderWalker) next() (folderDirJob, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(w.queue) == 0 && w.pending > 0 && w.err == nil {
		w.cond.Wait()
	}
	if len(w.queue) == 0 || w.err != nil {
		return folderDirJob{}, false
	}
	job := w.queue[len(w.queue)-1]
	w.queue = w.queue[:len(w.queue)-1]
	return job, true
}

// finish ends one job and keeps the first error. The last job, or an error,
// wakes every waiting worker.
func (w *folderWalker) finish(err error) {
	w.mu.Lock()
	w.pending--
	if err != nil && w.err == nil {
		w.err = err
	}
	done := w.pending == 0 || w.err != nil
	w.mu.Unlock()
	if done {
		w.cond.Broadcast()
	}
}

// work runs jobs until the walk is over. A canceled context fails the next
// job.
func (w *folderWalker) work() {
	for {
		job, ok := w.next()
		if !ok {
			return
		}
		err := w.ctx.Err()
		if err == nil {
			err = w.visit(job)
		}
		w.finish(err)
	}
}

// claim records the identity of a directory and reports whether the walk
// enters it.
func (w *folderWalker) claim(id dirIdentity, rel string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if previous, seen := w.visited[id]; seen && comparePaths(rel, previous) >= 0 {
		// A loop back to an ancestor, or a larger path to a directory
		// already reached.
		return false
	}
	w.visited[id] = rel
	return true
}

// comparePaths orders relative paths by their components: "a/s" sorts before
// "a-b/s" because "a" sorts before "a-b". The order is the same for every
// pair of twin paths below two directories, so the smallest-path rule picks
// the same directory every run.
func comparePaths(a, b string) int {
	return strings.Compare(strings.ReplaceAll(a, "/", "\x00"), strings.ReplaceAll(b, "/", "\x00"))
}

// visit reads one directory: its files go into its digest, and its
// subdirectories into the queue.
func (w *folderWalker) visit(job folderDirJob) error {
	dirFile, entries, err := openSortedDirectory(job.path)
	if err != nil {
		if job.rel == "" {
			return fmt.Errorf("read folder root: %w", err)
		}
		if outOfFileDescriptors(err) {
			// Out of file descriptors is no property of the folder: a walk
			// that went on would publish a partial state.
			return fmt.Errorf("read folder %s: %w", job.path, err)
		}
		w.recordUnreadable(job.path)
		return nil
	}
	defer func() { _ = dirFile.Close() }()
	id, err := folderDirIdentity(dirFile)
	if err != nil {
		w.recordUnreadable(job.path)
		return nil
	}
	if !w.claim(id, job.rel) {
		return nil
	}
	if job.rel != "" && w.found != nil && w.found.claim(w.ctx, job.path, entries) {
		return nil
	}
	result := folderDirResult{rel: job.rel, identity: id}
	h := newStateHash("seek-folder-dir-v1")
	dirFD := int(dirFile.Fd())
	for _, entry := range entries {
		name := entry.Name()
		if isGitEntry(job.path, name) || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		rel := name
		if job.rel != "" {
			rel = job.rel + "/" + name
		}
		path := job.path + string(filepath.Separator) + name
		if entry.IsDir() {
			if _, skip := w.skipDirs[path]; !skip {
				w.push(path, rel)
			}
			continue
		}
		candidate, ok := fstatatRegularFile(dirFD, name)
		if !ok {
			continue
		}
		candidate.name, candidate.path = rel, path
		appendFolderCandidateHash(h, candidate)
		result.files++
		if w.collect {
			result.candidates = append(result.candidates, candidate)
		}
	}
	result.digest = h.sum64()
	w.mu.Lock()
	w.dirs = append(w.dirs, result)
	w.mu.Unlock()
	return nil
}

// recordUnreadable counts a directory that the walk cannot read. The graph
// expansion's walk also records it as not entered, so a seed below it stays
// its own node.
func (w *folderWalker) recordUnreadable(path string) {
	w.mu.Lock()
	w.unreadable++
	if w.unreadable == 1 || path < w.firstUnreadable {
		w.firstUnreadable = path
	}
	w.mu.Unlock()
	if w.found != nil {
		w.found.mu.Lock()
		w.found.skipDirs[path] = struct{}{}
		w.found.mu.Unlock()
	}
}

// result combines the directory digests in path order. A directory that lost
// its identity to a smaller path is dropped with its files.
func (w *folderWalker) result(plan node) folderWalk {
	dirs := slices.DeleteFunc(w.dirs, func(d folderDirResult) bool {
		return w.visited[d.identity] != d.rel
	})
	slices.SortFunc(dirs, func(a, b folderDirResult) int { return strings.Compare(a.rel, b.rel) })
	h := newFolderStateHasher(plan)
	walk := folderWalk{
		unreadable:      w.unreadable,
		firstUnreadable: w.firstUnreadable,
	}
	for _, dir := range dirs {
		if dir.files == 0 {
			continue
		}
		h.add("dir", dir.rel).addUint(dir.digest)
		walk.selectedCount += dir.files
		if w.collect {
			walk.selected = append(walk.selected, dir.candidates...)
		}
	}
	slices.SortFunc(walk.selected, func(a, b folderCandidate) int { return strings.Compare(a.name, b.name) })
	walk.stateHash = finishFolderStateHash(h)
	return walk
}

// openSortedDirectory opens dir and lists its entries in name order.
//
// NOTE: the walk makes an open, a directory read and an fstat for each folder,
// and an fstatat for each file (fstatatRegularFile). On macOS this took 52.6%
// of the CPU of BenchmarkFolderCorpus_WarmSearch. getattrlistbulk(2) returns
// the same fields for a whole folder in a few calls. golang.org/x/sys/unix has
// no wrapper for it, so it needs platform code of its own. The owner decides.
func openSortedDirectory(dir string) (*os.File, []os.DirEntry, error) {
	dirFile, err := os.Open(dir)
	if err != nil {
		return nil, nil, err
	}
	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		_ = dirFile.Close()
		return nil, nil, err
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return dirFile, entries, nil
}

// fstatatRegularFile stats name in the open directory dirFD, with no symlink
// follow and no open of the file. It returns a candidate with the stat fields
// set (folderCandidateOf), and reports false for any other file type.
func fstatatRegularFile(dirFD int, name string) (folderCandidate, bool) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return folderCandidate{}, false
	}
	return folderCandidateOf(name, &st)
}

// lstatFolderCandidate stats path with no symlink follow (lstatWorkTreeFile)
// and returns its candidate named name (folderCandidateOf). ok is false for a
// file that is not regular.
func lstatFolderCandidate(name, path string) (candidate folderCandidate, ok bool, err error) {
	var st unix.Stat_t
	if err := lstatWorkTreeFile(path, &st); err != nil {
		return folderCandidate{}, false, err
	}
	candidate, ok = folderCandidateOf(filepath.Base(path), &st)
	candidate.name, candidate.path = name, path
	return candidate, ok, nil
}

// folderCandidateOf returns the stat fields of the regular file that st
// describes, with no name and no path. It reports false for any other file
// type. entry is the directory entry name that fileIsDataless reads. The walk
// and each later check of one file make the candidate here, so two candidates
// of one file differ only when the file changed.
func folderCandidateOf(entry string, st *unix.Stat_t) (folderCandidate, bool) {
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return folderCandidate{}, false
	}
	return folderCandidate{
		mode:     regularFileMode(uint32(st.Mode)),
		size:     st.Size,
		mtime:    st.Mtim.Nano(),
		ctime:    st.Ctim.Nano(),
		dev:      uint64(st.Dev),
		ino:      st.Ino,
		dataless: fileIsDataless(entry, st),
	}, true
}

func regularFileMode(mode uint32) os.FileMode {
	out := os.FileMode(mode & 0o777)
	if mode&unix.S_ISUID != 0 {
		out |= os.ModeSetuid
	}
	if mode&unix.S_ISGID != 0 {
		out |= os.ModeSetgid
	}
	if mode&unix.S_ISVTX != 0 {
		out |= os.ModeSticky
	}
	return out
}
