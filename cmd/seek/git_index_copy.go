package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// gitIndexCopyPrefix starts the name of each private index copy in a corpus
// folder (indexCopyName). The walk lock of a copy (walkLock) and the temporary
// file of a seed start with it too. So do the lock files that Git makes for a
// copy (<copy>.lock, <copy>~pid.lock). Then pruneIndexCopies can find every
// file that a copy can leave. No other file of a corpus folder starts with it.
const gitIndexCopyPrefix = "git-index-"

// gitIndexWalkSuffix ends the name of the walk lock of a copy: <copy>.walk.
// The lock files of Git end in .lock, so the names never meet.
const gitIndexWalkSuffix = ".walk"

// gitIndexWalkedSuffix ends the name of the empty marker of a seed that a walk
// holder ran git status on: <copy>.walked (indexCopyCold).
const gitIndexWalkedSuffix = ".walked"

// gitIndexCopyArgs make git status keep the untracked cache of Git in the
// private copy, so a warm status opens only the folders that changed. With
// --untracked-files=all, Git uses the cache only when
// status.showUntrackedFiles is all. Git saves the cache only when it can lock
// and write the index, so the cache needs an index that Seek owns.
// core.splitIndex=false keeps the copy whole: a split index writes its shared
// part into the Git directory of the user. Command-line pairs win over every
// config file, and none of them names a program.
var gitIndexCopyArgs = []string{
	"-c", "core.untrackedCache=true",
	"-c", "status.showUntrackedFiles=all",
	"-c", "core.splitIndex=false",
}

// isGitIndexCopyName reports the name of a private index copy: the prefix and
// a stamp (fileStampName), which has the hex form of a corpus ID. The GC keeps
// a copy of any stamp (corpusCacheNode). The corpus folder holds no path of
// the index, so only pruneIndexCopies can tell an old stamp.
func isGitIndexCopyName(name string) bool {
	stamp, ok := strings.CutPrefix(name, gitIndexCopyPrefix)
	return ok && isCorpusHashName(stamp)
}

// gitRepoState runs one git status for the Git node at paths. It runs on the
// private index copy of the node when it can (gitRepoStateOnCopy). So Seek
// never takes index.lock or writes the index of the user. Else, and when the
// status on the copy fails, it runs on the index of the work tree with no
// lock and no write (gitRepoStateIn). So a broken copy never fails a node, and
// the error of a broken repository names the index of the work tree. A user's
// interrupt that ends a lock wait also takes this way, so the node keeps its
// results. An error that ends the command (commandStop) returns at once.
func gitRepoState(ctx context.Context, paths gitPaths) (repoState, error) {
	state, index, err := gitRepoStateOnCopy(ctx, paths)
	if err == nil {
		slog.Debug("Read the Git status", "root", paths.RepoDir, "index", index)
		return state, nil
	}
	if commandStop(ctx, err) != nil {
		return repoState{}, err
	}
	slog.Debug("Read the Git status", "root", paths.RepoDir, "index", "user index", "error", err)
	return gitRepoStateIn(ctx, paths.RepoDir)
}

// gitRepoStateOnCopy runs git status with GIT_INDEX_FILE set to the private
// index copy in the corpus folder of the node. index is "warm copy" when the
// copy was there, and "new copy" when this call made it.
//
// Git reads a missing GIT_INDEX_FILE as an empty index and exits 0: every
// tracked file reads as deleted, with no error. So no copy may go away while
// a Git can read it. The capture holds the corpus lock shared from the copy
// check until Git exits. It gives that lock to Git (passTo), so a kill of Seek
// leaves no gap. Each removal of a copy, or of the corpus folder, holds the
// corpus lock exclusive: the GC (evictCorpus, sweepCorpus) and
// pruneIndexCopies. A removal that takes no lock is caught after the run.
//
// The copy serves only when three rules hold. The corpus .lock exists, the
// cache is on no network file system, and the work tree and the cache are on
// one file system. The capture opens .lock with no create (waitExisting), so a
// search makes no corpus folder before a build does. On a network file system,
// flock and rename give no guarantee and folder times can skew. Git trusts an
// index entry whose time is before the time of the index file. The untracked
// cache trusts folder times. So a copy on a file system with finer times than
// the work tree could make a same-second edit read as clean. The device check
// reads only the work-tree root. So a mount inside the work tree whose folder
// times do not change can hide a new untracked file from the untracked cache.
// Git has the same gap when a user turns that cache on.
func gitRepoStateOnCopy(ctx context.Context, paths gitPaths) (repoState, string, error) {
	if paths.IndexFile == "" || cacheOnNetworkFS() {
		return repoState{}, "", errors.New("no index path, or the cache is on a network file system")
	}
	plan, err := buildGitCorpusPlan(paths.RepoDir, paths.CommonDir)
	if err != nil {
		return repoState{}, "", err
	}
	cacheDir := plan.cacheDir
	lockInfo, err := os.Stat(corpusLock.path(cacheDir))
	if err != nil {
		return repoState{}, "", err
	}
	tree, err := os.Stat(paths.RepoDir)
	if err != nil {
		return repoState{}, "", err
	}
	lockDev, _, _ := fileInfoIdentity(lockInfo)
	treeDev, _, _ := fileInfoIdentity(tree)
	if lockDev != treeDev {
		return repoState{}, "", errors.New("the work tree is on another file system")
	}
	index, walk, ctx, err := lockIndexWalk(ctx, cacheDir, paths.IndexFile)
	if err != nil {
		return repoState{}, "", err
	}
	defer walk.release()
	read, ctx, err := corpusLock.waitExisting(ctx, cacheDir, lockShared)
	if err != nil {
		return repoState{}, "", err
	}
	defer read.release()
	name, seeded := indexCopyName(index), false
	if _, ok := lstatRegular(filepath.Join(cacheDir, name)); !ok {
		seed, err := seedIndexCopy(ctx, cacheDir, paths.IndexFile, publishIfAbsent)
		switch {
		case err == nil:
			name, seeded = seed, true
		case errors.Is(err, fs.ErrExist):
			name = seed // another seed or Git made the copy: use it
		default:
			return repoState{}, "", err
		}
	}
	copyPath := filepath.Join(cacheDir, name)
	cmd := newGitCommand(ctx, paths.RepoDir, slices.Concat(gitIndexCopyArgs, gitStatusArgs)...)
	// The last value of a name wins: Git saves the untracked cache only when
	// it can lock the copy.
	cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+copyPath, "GIT_OPTIONAL_LOCKS=1")
	if _, err := read.passTo(cmd); err != nil {
		return repoState{}, "", err
	}
	state, err := runGitStatus(ctx, paths.RepoDir, cmd)
	if err != nil {
		return repoState{}, "", err
	}
	if walk != nil {
		// Git saves the copy only when the status changes it. A seed that
		// it left as it was stays warm through the marker, so the next
		// captures take no walk lock.
		_ = touchCacheMarker(filepath.Join(cacheDir, indexCopyWalkedName(name)))
	}
	// A removal that takes no lock, such as one by hand, can remove the
	// folder or the copy while Git runs. Git then reads an empty index. A new
	// copy replaces the file at the path (publishReplace: Git can have
	// written that empty index there). The caller then reads the status from
	// the index of the work tree.
	if _, ok := lstatRegular(copyPath); read.checkPath() != nil || !ok {
		_, _ = seedIndexCopy(ctx, cacheDir, paths.IndexFile, publishReplace)
		return repoState{}, "", fmt.Errorf("%s went away while git status ran", copyPath)
	}
	if !seeded {
		return state, "warm copy", nil
	}
	read.release()
	pruneIndexCopies(ctx, cacheDir, paths.IndexFile)
	return state, "new copy", nil
}

// lockIndexWalk returns the stat of the index at indexFile. When its copy in
// cacheDir is cold (indexCopyCold), it also returns the walk lock of the copy
// (walkLock) and ctx marked with it. A status on a cold copy opens every
// folder of the work tree. Git saves the untracked cache and the new stat data
// only into a copy that it locks. It takes that lock before the walk, and it
// goes on without it. So N captures of one new index would walk N times, and
// only one would save. With the walk lock, one capture walks and saves. The
// others wait, then run on the saved copy, which opens only the folders that
// changed. A warm copy takes no walk lock, and two stamps have two locks: such
// a wait would only delay the same work. After the lock it checks the copy
// again. A holder that it waited for saved the copy or failed, and the index
// can have changed.
func lockIndexWalk(ctx context.Context, cacheDir, indexFile string) (os.FileInfo, *lockHold, context.Context, error) {
	for {
		index, cold, err := indexCopyCold(cacheDir, indexFile)
		if err != nil || !cold {
			return index, nil, ctx, err
		}
		name := indexCopyName(index)
		walk, held, err := walkLock.key(name).wait(ctx, cacheDir, lockExclusive)
		if err != nil {
			return nil, nil, ctx, err
		}
		index, cold, err = indexCopyCold(cacheDir, indexFile)
		if err == nil && cold && indexCopyName(index) == name {
			return index, walk, held, nil
		}
		walk.release()
		if err != nil {
			return nil, nil, ctx, err
		}
	}
}

// indexCopyCold returns the stat of the index at indexFile and whether its copy
// in cacheDir is cold. A cold copy is missing, or a seed that no walk ran on. A
// seed has a modification time before the one of the index (seedIndexCopy). Git
// writes a saved copy as a new file with the time of that write, which is not
// before the time of the index. Git does not save a status that changes
// nothing, so the walk holder marks such a seed (gitIndexWalkedSuffix). A later
// time on the seed itself could make Git trust a same-second edit. An index
// that is not a regular file gets no copy. A symlink gives the stamp of the
// link, and an open of a FIFO blocks.
func indexCopyCold(cacheDir, indexFile string) (os.FileInfo, bool, error) {
	index, ok := lstatRegular(indexFile)
	if !ok {
		return nil, false, fmt.Errorf("%s is missing or not a regular file", indexFile)
	}
	copyPath := filepath.Join(cacheDir, indexCopyName(index))
	saved, ok := lstatRegular(copyPath)
	if !ok {
		return index, true, nil
	}
	if !saved.ModTime().Before(index.ModTime()) {
		return index, false, nil
	}
	_, walked := lstatRegular(indexCopyWalkedName(copyPath))
	return index, !walked, nil
}

// indexCopyName names the copy of an index by the stamp of its file
// (fileStampName). Git writes each new index to a new file and renames it, so
// each write gives a new stamp. The checksum trailer is no stamp:
// index.skipHash writes zeros.
func indexCopyName(info os.FileInfo) string {
	return gitIndexCopyPrefix + fileStampName(info)
}

// indexCopyWalkedName names the walked marker of the copy name. A path of a
// copy gives the path of its marker. The capture, the cold check, and the
// prune use it, so they agree on one name.
func indexCopyWalkedName(name string) string { return name + gitIndexWalkedSuffix }

// seedIndexCopy copies the index at indexFile into cacheDir and returns the
// name of the copy. It reads one open file (openWorkTreeFile refuses a symlink
// and a FIFO). Git replaces an index only by a rename. So the bytes are the
// version of that file, and the name comes from the stamp of that open file.
// A writer that changes the file in place changes the stamp during the copy,
// and the seed fails. The copy gets a modification time 1 ns before the one of
// the index. An earlier time only makes Git check more entries by content. A
// later time could make Git trust a same-second edit. The earlier time also
// marks a seed (indexCopyCold), on a file system with whole-second times too.
// The seed does not sync: Git does not sync its own index by default. A torn
// copy fails the read of Git, which sends the node to the index of the work
// tree. mode is publishIfAbsent for a seed, so a late seed never drops an
// untracked cache that Git saved: the error then wraps fs.ErrExist. mode is
// publishReplace for the repair after a run.
func seedIndexCopy(ctx context.Context, cacheDir, indexFile string, mode publishMode) (string, error) {
	src, err := openWorkTreeFile(ctx, indexFile)
	if err != nil {
		return "", err
	}
	defer func() { _ = src.Close() }()
	before, err := src.Stat()
	if err != nil {
		return "", err
	}
	name := indexCopyName(before)
	return name, writeCacheFileAtomic(cacheDir, name, 0o600, mode, func(tmp *os.File) error {
		if _, err := io.Copy(tmp, src); err != nil {
			return err
		}
		after, err := src.Stat()
		if err != nil {
			return err
		}
		if indexCopyName(after) != name {
			return fmt.Errorf("%s changed during the copy", indexFile)
		}
		return os.Chtimes(tmp.Name(), time.Time{}, before.ModTime().Add(-time.Nanosecond))
	})
}

// pruneIndexCopies removes every other file of the copy prefix in cacheDir.
// These are the copies, walk locks, and walked markers of older stamps. They
// are also the temporary files and lock files that a killed seed or Git left.
// It keeps the copy, the walk lock, and the walked marker of the current stamp
// of indexFile: another process can use them now. It also keeps a young temporary file of
// that copy (sweepCacheDir). The temp rule of the sweep also removes an aged
// temporary file of another name: it is a leftover (cacheTempMaxAge). It takes
// the corpus lock exclusive with no wait, so no Git reads a copy while it
// removes. A held lock skips the prune, and the next new copy prunes. The node
// of the sweep names no lock folder, so the walk locks of older stamps go too.
// A late capture that holds one walks once more, and no more.
func pruneIndexCopies(ctx context.Context, cacheDir, indexFile string) {
	prune, ok, err := corpusLock.try(cacheDir, lockExclusive)
	if err != nil || !ok {
		return
	}
	defer prune.release()
	keep := ""
	if info, ok := lstatRegular(indexFile); ok {
		keep = indexCopyName(info)
	}
	sweepCacheDir(ctx, cacheDir, &cacheNode{
		names: map[string]*cacheNode{keep: nil, walkLock.key(keep).name: nil, indexCopyWalkedName(keep): nil},
		allow: func(_, name string) bool { return !strings.HasPrefix(name, gitIndexCopyPrefix) },
	}, time.Now(), func(path string) { _ = os.Remove(path) })
}
