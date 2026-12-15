package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// makeCorpusLock makes the corpus folder of the Git node at paths and its
// .lock, as the first build does: it makes the index folder, then takes and
// frees the build lock (lockBuild). Then the next git status of the node uses
// a private index copy. It returns the corpus folder.
func makeCorpusLock(t *testing.T, paths gitPaths) string {
	t.Helper()
	plan, err := buildGitCorpusPlan(paths.RepoDir, paths.CommonDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(plan.indexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	unlock, _, acquired, err := plan.lockBuild(t.Context(), nil)
	if err != nil || !acquired {
		t.Fatalf("build lock: acquired=%t err=%v", acquired, err)
	}
	unlock()
	return plan.cacheDir
}

// indexCopies returns the names of the private index copies in cacheDir, and
// not their walk locks or temporary files.
func indexCopies(t *testing.T, cacheDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if isGitIndexCopyName(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	return names
}

// copyPrefixNames returns the names in cacheDir that start with the copy
// prefix: the copies, walk locks, and walked markers.
func copyPrefixNames(t *testing.T, cacheDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), gitIndexCopyPrefix) {
			names = append(names, entry.Name())
		}
	}
	return names
}

// TestGitIndexCopyWarmAfterAWalkThatSavesNothing checks the walked marker. Git
// saves a copy only when the status changes it, so a walk can leave the seed as
// it was. A capture that walks a seed marks it. The cold check reads a seed
// with the marker as warm, so the next captures take no walk lock.
func TestGitIndexCopyWarmAfterAWalkThatSavesNothing(t *testing.T) {
	requireTools(t)
	repo := resolvedPath(t, initGitRepo(t, "a.txt", "zqwalked\n"))
	setTestUserCache(t)
	paths, err := resolveGitPaths(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := makeCorpusLock(t, paths)
	first, _, err := gitRepoStateOnCopy(t.Context(), paths)
	if err != nil {
		t.Fatal(err)
	}
	index, ok := lstatRegular(paths.IndexFile)
	if !ok {
		t.Fatal("no index")
	}
	marker := filepath.Join(cacheDir, indexCopyWalkedName(indexCopyName(index)))
	if _, ok := lstatRegular(marker); !ok {
		t.Fatal("the capture that walked the seed left no walked marker")
	}
	second, _, err := gitRepoStateOnCopy(t.Context(), paths)
	if err != nil || !slices.Equal(first.Files, second.Files) {
		t.Fatalf("second capture: files=%q err=%v, want %q", second.Files, err, first.Files)
	}

	// A seed, as Git leaves it when it saves nothing: cold with no marker,
	// warm with one.
	if _, err := seedIndexCopy(t.Context(), cacheDir, paths.IndexFile, publishReplace); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if _, cold, err := indexCopyCold(cacheDir, paths.IndexFile); err != nil || !cold {
		t.Fatalf("seed with no marker: cold=%v err=%v, want cold", cold, err)
	}
	writeFixtureFile(t, marker, "")
	if _, cold, err := indexCopyCold(cacheDir, paths.IndexFile); err != nil || cold {
		t.Fatalf("seed with a walked marker: cold=%v err=%v, want warm", cold, err)
	}
}

// TestGitIndexCopyFollowsIndexAndTree captures one repository in steps. A
// capture and a full search after a touch of a tracked file leave .git/index
// as it was. The capture runs git status on one private copy that holds the
// untracked cache. A change of the index (git add -f of an ignored file) gives
// a new copy, and the old copy goes. A new untracked file in a known folder
// shows on the warm copy. With no corpus .lock, the status runs on .git/index,
// which also stays as it was.
func TestGitIndexCopyFollowsIndexAndTree(t *testing.T) {
	requireTools(t)
	repo := initGitRepo(t, "a.txt", "zqindexcopy\n")
	writeTrackedFile(t, repo, ".gitignore", "ignored.txt\n")
	writeTrackedFile(t, repo, "sub/s.txt", "s\n")
	writeFileAt(t, repo, "ignored.txt", "i\n")
	setTestUserCache(t)
	cacheDir := makeCorpusLock(t, gitPaths{RepoDir: repo, CommonDir: filepath.Join(repo, ".git")})
	index := filepath.Join(repo, ".git", "index")
	capture := func(want ...string) {
		t.Helper()
		plans, err := planCorpora(t.Context(), []string{repo})
		if err != nil || len(plans) != 1 {
			t.Fatalf("plans=%d err=%v", len(plans), err)
		}
		state, _ := plans[0].gitState.current()
		if got := slices.Sorted(slices.Values(state.Files)); !slices.Equal(got, want) {
			t.Fatalf("files=%q, want %q", got, want)
		}
	}
	// touchAndCapture gives a.txt an older time, so its stat data no longer
	// matches .git/index. git status with optional locks on would write it.
	// After the capture, one full search builds and publishes the node.
	touchAndCapture := func(step string, age time.Duration, afterCapture func(), want ...string) {
		t.Helper()
		old := time.Now().Add(-age)
		if err := os.Chtimes(filepath.Join(repo, "a.txt"), old, old); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(index)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(index)
		if err != nil {
			t.Fatal(err)
		}
		capture(want...)
		if afterCapture != nil {
			afterCapture()
		}
		if out, err := seek(t, "--lexical-only", "zqindexcopy", repo); err != nil || !strings.Contains(out, "zqindexcopy") {
			t.Fatalf("%s: search: %v\n%s", step, err, out)
		}
		after, err := os.Stat(index)
		if err != nil {
			t.Fatal(err)
		}
		if again, _ := os.ReadFile(index); !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) || !bytes.Equal(data, again) {
			t.Fatalf("%s: the search changed .git/index", step)
		}
	}

	touchAndCapture("touch", time.Hour, nil)
	first := indexCopies(t, cacheDir)
	if len(first) != 1 {
		t.Fatalf("copies=%q, want one", first)
	}
	if data, err := os.ReadFile(filepath.Join(cacheDir, first[0])); err != nil || !bytes.Contains(data, []byte("UNTR")) {
		t.Fatalf("the copy holds no untracked cache (err=%v)", err)
	}

	gitRunIn(t, repo, "add", "-f", "ignored.txt")
	capture("ignored.txt")
	second := indexCopies(t, cacheDir)
	if len(second) != 1 || second[0] == first[0] {
		t.Fatalf("copies=%q, want one new copy in place of %q", second, first)
	}
	// The new copy was cold, so its capture took the walk lock. The prune
	// removed the walk lock of the old stamp.
	if _, ok := lstatRegular(walkLock.key(first[0]).path(cacheDir)); ok {
		t.Fatalf("the walk lock of the old copy %s stays", first[0])
	}
	if _, ok := lstatRegular(walkLock.key(second[0]).path(cacheDir)); !ok {
		t.Fatalf("the walk lock of the new copy %s is missing", second[0])
	}
	names := copyPrefixNames(t, cacheDir)

	writeFileAt(t, repo, "sub/new.txt", "n\n")
	capture("ignored.txt", "sub/new.txt")
	if got := copyPrefixNames(t, cacheDir); !slices.Equal(got, names) {
		t.Fatalf("copy files=%q, want the files of the warm copy %q", got, names)
	}

	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatal(err)
	}
	// With no corpus .lock the capture makes no corpus folder.
	touchAndCapture("fallback", 2*time.Hour, func() {
		if _, err := os.Lstat(cacheDir); err == nil {
			t.Fatal("the fallback capture made the corpus folder")
		}
	}, "ignored.txt", "sub/new.txt")
}

// TestGitIndexCopyHeldDuringStatus holds the first git status of a capture,
// the one on the private index copy. While it runs, the GC cannot evict the
// corpus: Seek and Git (file descriptor 3) hold its .lock shared. A removal by
// hand of the corpus folder while Git runs gives no wrong capture. The check
// after the run sends the status to .git/index. The test compares inode
// numbers: on macOS a stat of /dev/fd/3 gives another device number, so the
// shell test -ef fails there.
func TestGitIndexCopyHeldDuringStatus(t *testing.T) {
	requireGit(t)
	for _, row := range []string{"gc", "removed by hand"} {
		t.Run(row, func(t *testing.T) {
			repo := initGitRepo(t, "a.txt", "a\n")
			setTestUserCache(t)
			cacheDir := makeCorpusLock(t, gitPaths{RepoDir: repo, CommonDir: filepath.Join(repo, ".git")})
			marks := t.TempDir()
			t.Setenv("SEEK_TEST_MARKS", marks)
			t.Setenv("SEEK_TEST_LOCK", corpusLock.path(cacheDir))
			installGitShim(t, `if [ "$subcommand" = status ] && mkdir "$SEEK_TEST_MARKS/held" 2>/dev/null; then
  ls -iL /dev/fd/3 > "$SEEK_TEST_MARKS/fd3" 2>&1
  touch "$SEEK_TEST_MARKS/started"
  seek_test_hold "$SEEK_TEST_MARKS/go" "$SEEK_TEST_MARKS/late"
fi
exec "$SEEK_TEST_REAL_GIT" "$@"
`)
			type result struct {
				plans []node
				err   error
			}
			done := make(chan result, 1)
			go func() {
				plans, err := planCorpora(t.Context(), []string{repo})
				done <- result{plans, err}
			}()
			waitForFile(t, filepath.Join(marks, "started"))
			if row == "gc" {
				trash := filepath.Join(filepath.Dir(cacheDir), gcTrashDir)
				if err := os.MkdirAll(trash, 0o755); err != nil {
					t.Fatal(err)
				}
				if got := evictCorpus(corpusDirEntry{path: cacheDir, usedAt: time.Now()}, trash); got.action != actionLocked {
					t.Errorf("eviction during git status: %s, want locked", got.String())
				}
				lock, err := os.Stat(corpusLock.path(cacheDir))
				if err != nil {
					t.Fatal(err)
				}
				_, inode, _ := fileInfoIdentity(lock)
				fd3, _ := os.ReadFile(filepath.Join(marks, "fd3"))
				if fields := strings.Fields(string(fd3)); len(fields) == 0 || fields[0] != strconv.FormatUint(inode, 10) {
					t.Errorf("git status did not hold the corpus .lock as file descriptor 3: %q", fd3)
				}
			} else if err := os.RemoveAll(cacheDir); err != nil {
				t.Fatal(err)
			}
			writeFixtureFile(t, filepath.Join(marks, "go"), "")
			got := <-done
			if _, err := os.Stat(filepath.Join(marks, "late")); err == nil {
				t.Fatal("the held git status ran out of time")
			}
			if got.err != nil || len(got.plans) != 1 {
				t.Fatalf("plans=%d err=%v, want one node", len(got.plans), got.err)
			}
			if state, _ := got.plans[0].gitState.current(); len(state.Files) != 0 {
				t.Fatalf("files=%q, want a clean node", state.Files)
			}
		})
	}
}

// TestGitIndexCopyLinkedWorktree stages a file only in a linked worktree. The
// worktree keeps its index in its own Git directory. Both ways to find the
// index (detectGitBoundary, resolveGitPaths) give that path. The status on the
// copy of the worktree index shows the staged file, and the status of the main
// worktree does not. Each status runs on one private copy.
func TestGitIndexCopyLinkedWorktree(t *testing.T) {
	requireGit(t)
	repo, wt := initGitWorktree(t, "a.txt", "a\n")
	setTestUserCache(t)
	writeFileAt(t, wt, "staged.txt", "s\n")
	gitRunIn(t, wt, "add", "staged.txt")
	want := filepath.Join(repo, ".git", "worktrees", filepath.Base(wt), "index")
	detected, status := detectGitBoundary(wt)
	resolved, err := resolveGitPaths(t.Context(), wt)
	if status != boundaryConfirmed || err != nil || !sameFile(detected.IndexFile, want) || !sameFile(resolved.IndexFile, want) {
		t.Fatalf("index %q (status %v), %q (err %v), want %s", detected.IndexFile, status, resolved.IndexFile, err, want)
	}
	for _, tc := range []struct {
		dir    string
		staged bool
	}{{wt, true}, {repo, false}} {
		paths, _ := detectGitBoundary(tc.dir)
		cacheDir := makeCorpusLock(t, paths)
		state, err := gitRepoState(t.Context(), paths)
		if err != nil || slices.Contains(state.Files, "staged.txt") != tc.staged {
			t.Fatalf("%s: files=%q err=%v, want staged.txt=%t", tc.dir, state.Files, err, tc.staged)
		}
		// The index of the worktree holds staged.txt as added. The index of
		// the main work tree does not, so a copy of it would give an
		// untracked record ("? staged.txt") in place of "1 A.".
		if added := strings.Contains(state.RawOutput, "1 A. ") && strings.Contains(state.RawOutput, "staged.txt"); added != tc.staged {
			t.Fatalf("%s: added record of staged.txt=%t, want %t:\n%q", tc.dir, added, tc.staged, state.RawOutput)
		}
		if copies := indexCopies(t, cacheDir); len(copies) != 1 {
			t.Fatalf("%s: copies=%q, want the status on one private copy", tc.dir, copies)
		}
	}
}
