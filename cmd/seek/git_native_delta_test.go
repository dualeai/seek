package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
)

// TestReadNativeGitDiffFixedChanges commits an add, a deletion, an edit, a
// mode change, a type change and a rename. A rename reads as a deletion and
// an add. Each diff entry has the modes and the path of its change.
func TestReadNativeGitDiffFixedChanges(t *testing.T) {
	requireTools(t)
	repoDir := initEmptyGitRepo(t)
	for name := range map[string]struct{}{
		"delete.go":     {},
		"modify.go":     {},
		"mode.go":       {},
		"type.go":       {},
		"rename-old.go": {},
	} {
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte("package base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRunIn(t, repoDir, "add", ".")
	gitRunIn(t, repoDir, "commit", "-m", "diff base")
	base := gitObjectID(gitOutputIn(t, repoDir, "rev-parse", "HEAD"))

	if err := os.Remove(filepath.Join(repoDir, "delete.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "modify.go"), []byte("package modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(repoDir, "mode.go"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repoDir, "type.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("modify.go", filepath.Join(repoDir, "type.go")); err != nil {
		t.Fatal(err)
	}
	gitRunIn(t, repoDir, "mv", "rename-old.go", "rename-new.go")
	if err := os.WriteFile(filepath.Join(repoDir, "add.go"), []byte("package added\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRunIn(t, repoDir, "add", "-A")
	gitRunIn(t, repoDir, "commit", "-m", "all diff statuses")
	target := gitObjectID(gitOutputIn(t, repoDir, "rev-parse", "HEAD"))

	entries, err := readNativeGitDiff(t.Context(), repoDir, base, target, 20)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, fmt.Sprintf("%s>%s:%s", entry.oldMode, entry.newMode, entry.path))
	}
	sort.Strings(got)
	want := []string{
		"000000>100644:add.go",
		"000000>100644:rename-new.go",
		"100644>000000:delete.go",
		"100644>000000:rename-old.go",
		"100644>100644:modify.go",
		"100644>100755:mode.go",
		"100644>120000:type.go",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("diff=%v, want %v", got, want)
	}
}

// nativeVisibleDocument is one document that a search of an index sees, with
// the fields that a delta build and a full build must agree on.
type nativeVisibleDocument struct {
	name     string
	content  string
	branches string
	version  string
}

// nativeVisibleDocuments returns every document that a search of the shards
// in indexDir sees, after the tombstones, in a fixed order.
func nativeVisibleDocuments(t testing.TB, indexDir string) []nativeVisibleDocument {
	t.Helper()
	searchers, err := loadShards(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, searcher := range searchers {
			searcher.Close()
		}
	}()
	documents := make([]nativeVisibleDocument, 0)
	for _, searcher := range searchers {
		result, err := searcher.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{Whole: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range result.Files {
			documents = append(documents, nativeVisibleDocument{
				name:     file.FileName,
				content:  string(file.Content),
				branches: fmt.Sprint(file.Branches),
				version:  file.Version,
			})
		}
	}
	sort.Slice(documents, func(i, j int) bool {
		left, right := documents[i], documents[j]
		if left.name != right.name {
			return left.name < right.name
		}
		if left.version != right.version {
			return left.version < right.version
		}
		if left.content != right.content {
			return left.content < right.content
		}
		return left.branches < right.branches
	})
	return documents
}

// assertNativeRepositoryParity fails the test unless every committed shard of
// deltaDir and fullDir has the repository metadata of the first full shard,
// apart from the tombstones.
func assertNativeRepositoryParity(t testing.TB, deltaDir, fullDir string) {
	t.Helper()
	fullRepositories := zoektCommittedRepositoryMetadata(t, fullDir)
	deltaRepositories := zoektCommittedRepositoryMetadata(t, deltaDir)
	normalize := func(repository *zoekt.Repository) zoekt.Repository {
		result := *repository
		// Delta shards can store path tombstones that a clean full shard does
		// not need. The callers' document comparison tests their effect. All
		// other repository metadata must be equal.
		result.FileTombstones = nil
		return result
	}
	want := normalize(fullRepositories[0])
	for _, repositories := range [][]*zoekt.Repository{fullRepositories, deltaRepositories} {
		for _, repository := range repositories {
			got := normalize(repository)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("repository mismatch\ngot=%+v\nwant=%+v", got, want)
			}
		}
	}
}

// TestNativeGitDeltaMatchesCleanFull builds one base index. For each kind of
// change, it commits the change on the base commit and builds a delta onto the
// base index and a full index. Both must hold the same documents and the same
// metadata. A delta never writes its base, so every subtest uses the same one.
func TestNativeGitDeltaMatchesCleanFull(t *testing.T) {
	const (
		keepContent     = "package keep\n// DELTA_KEEP\n"
		baseContent     = "package change\n// DELTA_BASE\n"
		addedContent    = "package added\n// DELTA_ADDED\n"
		modifiedContent = "package changed\n// DELTA_MODIFIED\n"
	)
	mutations := []struct {
		name   string
		mutate func(*testing.T, string)
	}{
		{
			name: "add",
			mutate: func(t *testing.T, repoDir string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(repoDir, "added.go"), []byte(addedContent), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "delete",
			mutate: func(t *testing.T, repoDir string) {
				t.Helper()
				if err := os.Remove(filepath.Join(repoDir, "change.go")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "modify",
			mutate: func(t *testing.T, repoDir string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(repoDir, "change.go"), []byte(modifiedContent), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "type-change",
			mutate: func(t *testing.T, repoDir string) {
				t.Helper()
				if err := os.Remove(filepath.Join(repoDir, "change.go")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("keep.go", filepath.Join(repoDir, "change.go")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "mode-only",
			mutate: func(t *testing.T, repoDir string) {
				t.Helper()
				if err := os.Chmod(filepath.Join(repoDir, "change.go"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "rename",
			mutate: func(t *testing.T, repoDir string) {
				t.Helper()
				if err := os.Rename(filepath.Join(repoDir, "change.go"), filepath.Join(repoDir, "renamed.go")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "empty-diff",
			mutate: func(t *testing.T, repoDir string) {
				t.Helper()
			},
		},
	}

	requireTools(t)
	repoDir := initGitRepoFiles(t, map[string]string{"keep.go": keepContent, "change.go": baseContent})
	base := gitOutputIn(t, repoDir, "rev-parse", "HEAD")
	paths, plan := planGitTestCorpus(t, repoDir)
	reindexGit(t, context.Background(), paths, plan)

	for _, test := range mutations {
		t.Run(test.name, func(t *testing.T) {
			gitRunIn(t, repoDir, "checkout", "-q", "--detach", base)
			test.mutate(t, repoDir)
			gitRunIn(t, repoDir, "add", "-A")
			gitRunIn(t, repoDir, "commit", "--allow-empty", "-m", test.name)
			target := captureHeadForTest(t, paths.RepoDir)
			scan, err := scanFamily(plan.indexDir)
			if err != nil {
				t.Fatal(err)
			}
			delta, err := prepareNativeGitDelta(t.Context(), paths.RepoDir, plan.corpusStore, target, scan)
			if err != nil || delta == nil {
				t.Fatalf("prepare delta: eligible=%t error=%v", delta != nil, err)
			}
			if delta.nextState.head != target {
				t.Fatalf("delta head=%s, want %s", delta.nextState.head, target)
			}

			seedBytes := make(map[string][]byte)
			for _, path := range scan.paths(familyCommitted) {
				content, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				seedBytes[path] = content
			}
			deltaDir := t.TempDir()
			if err := indexNativeGitDelta(t.Context(), paths.RepoDir, deltaDir, scan.paths(familyCommitted), delta, runtime.GOMAXPROCS(0)); err != nil {
				t.Fatalf("build delta: %v", err)
			}
			for path, want := range seedBytes {
				got, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("live seed changed: path=%s error=%v", path, err)
				}
			}

			fullDir := t.TempDir()
			if _, err := indexNativeGitFull(t.Context(), paths.RepoDir, fullDir, target, 1, new([]missingBlob)); err != nil {
				t.Fatalf("build clean full: %v", err)
			}
			if got, want := nativeVisibleDocuments(t, deltaDir), nativeVisibleDocuments(t, fullDir); !slices.Equal(got, want) {
				t.Fatalf("visible documents differ\ndelta=%+v\nfull=%+v", got, want)
			}
			assertNativeRepositoryParity(t, deltaDir, fullDir)
		})
	}
}

// prepareNativeDeltaFixture commits base.go in a new repository and builds
// its index. It returns the repository, its paths and its plan.
func prepareNativeDeltaFixture(t *testing.T) (string, gitPaths, node) {
	t.Helper()
	repoDir := initEmptyGitRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "base.go"), []byte("package base\n// NATIVE_DELTA_BASE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRunIn(t, repoDir, "add", ".")
	gitRunIn(t, repoDir, "commit", "-m", "base")
	paths, plan := planGitTestCorpus(t, repoDir)
	reindexGit(t, context.Background(), paths, plan)
	return repoDir, paths, plan
}

// TestNativeGitIndexesFilesThatAnIgnoreFileNames commits a root
// .sourcegraph/ignore that names two files. Seek reads no ignore file: after
// the delta that adds it and the next delta, the named files match.
func TestNativeGitIndexesFilesThatAnIgnoreFileNames(t *testing.T) {
	requireTools(t)
	repoDir, paths, plan := prepareNativeDeltaFixture(t)
	for name, content := range map[string]string{
		".sourcegraph/ignore": "base.go\nnamed.go\n",
		"named.go":            "package named\n// IGNORE_NAMED_FIRST\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repoDir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRunIn(t, repoDir, "add", ".")
	gitRunIn(t, repoDir, "commit", "-m", "ignore file")
	reindexGit(t, t.Context(), paths, plan)
	if err := os.WriteFile(filepath.Join(repoDir, "named.go"), []byte("package named\n// IGNORE_NAMED_SECOND\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRunIn(t, repoDir, "commit", "-a", "-m", "named change")
	reindexGit(t, t.Context(), paths, plan)

	requireMatchedFiles(t, plan, "NATIVE_DELTA_BASE", "base.go")
	requireMatchedFiles(t, plan, "IGNORE_NAMED_FIRST")
	requireMatchedFiles(t, plan, "IGNORE_NAMED_SECOND", "named.go")
}

// TestNativeGitTombstonedBytesCompactTheFamily commits the removal of 2 of 6
// files of one size, then of 1 more. The first delta tombstones 2 files against
// 4 live ones and stays a delta. With the second, deltas tombstoned 3 files
// against 3 live ones, so the build replaces the family
// (deltaNeedsCompaction).
func TestNativeGitTombstonedBytesCompactTheFamily(t *testing.T) {
	requireTools(t)
	// A small shardMax puts the floor of deltaNeedsCompaction below the
	// byte counts of these files (634 bytes each).
	swapForTest(t, &shardMax, 1024)
	repoDir := t.TempDir()
	for i := range 6 {
		writeFileAt(t, repoDir, fmt.Sprintf("c%02d.go", i), compactionFixtureFile(i))
	}
	gitInitCommitAll(t, repoDir)
	paths, plan := planGitTestCorpus(t, repoDir)
	reindexGit(t, t.Context(), paths, plan)
	committed := func() shardFileState {
		t.Helper()
		return readShardFileState(t, plan.indexDir, fallbackGitRepositoryName(repoDir))
	}
	remove := func(files ...string) {
		t.Helper()
		gitRunIn(t, repoDir, append([]string{"rm", "-q"}, files...)...)
		gitRunIn(t, repoDir, "commit", "-m", "remove")
		reindexGit(t, t.Context(), paths, plan)
	}

	before := committed()
	remove("c00.go", "c01.go")
	requireTombstoneOnlyDelta(t, before, committed())

	before = committed()
	remove("c02.go")
	requireFullRebuild(t, before, committed())
	requireMatchedFiles(t, plan, "compact_marker_", "c03.go", "c04.go", "c05.go")
}

// TestNativeGitBinaryBlobsCountTheirMarker commits the removal of 3 of 4 text
// files. Beside them is a blob of about 10,000 bytes whose NUL byte comes after
// the probe of the reader. The reader sends its content, and Zoekt keeps it by
// name only. The full build counts the blob as its marker. So 3 dead text files
// against 1 live one and the marker make the build replace the family
// (deltaNeedsCompaction).
func TestNativeGitBinaryBlobsCountTheirMarker(t *testing.T) {
	requireTools(t)
	// A small shardMax puts the floor of deltaNeedsCompaction below the
	// byte counts of these files (634 bytes each).
	swapForTest(t, &shardMax, 1024)
	repoDir := t.TempDir()
	for i := range 4 {
		writeFileAt(t, repoDir, fmt.Sprintf("c%02d.go", i), compactionFixtureFile(i))
	}
	writeFileAt(t, repoDir, "blob.bin", strings.Repeat("binary filler\n", 700)+"\x00")
	gitInitCommitAll(t, repoDir)
	paths, plan := planGitTestCorpus(t, repoDir)
	reindexGit(t, t.Context(), paths, plan)
	before := readShardFileState(t, plan.indexDir, fallbackGitRepositoryName(repoDir))
	gitRunIn(t, repoDir, "rm", "-q", "c00.go", "c01.go", "c02.go")
	gitRunIn(t, repoDir, "commit", "-m", "remove")
	reindexGit(t, t.Context(), paths, plan)
	requireFullRebuild(t, before, readShardFileState(t, plan.indexDir, fallbackGitRepositoryName(repoDir)))
}

// TestNativeGitBinaryOnlyCommitsStayDeltas commits a new binary blob of 8,000
// bytes beside 3 text files, then 2 changes of only that blob. Every commit
// stays a delta. The delta admits a new blob at its size, but its read adds its
// 36-byte marker to the live bytes. The delta also reads each old blob, so each
// change tombstones that marker and not 8,000 bytes.
func TestNativeGitBinaryOnlyCommitsStayDeltas(t *testing.T) {
	requireTools(t)
	// A small shardMax puts the floor of deltaNeedsCompaction below the
	// byte counts of these files (634 bytes each).
	swapForTest(t, &shardMax, 1024)
	repoDir := initEmptyGitRepo(t)
	for i := range 3 {
		writeFileAt(t, repoDir, fmt.Sprintf("c%02d.go", i), compactionFixtureFile(i))
	}
	gitRunIn(t, repoDir, "add", ".")
	gitRunIn(t, repoDir, "commit", "-qm", "base")
	paths, plan := planGitTestCorpus(t, repoDir)
	reindexGit(t, t.Context(), paths, plan)
	base, ok := readCommittedGitState(plan.cacheDir)
	if !ok {
		t.Fatal("no committed state after the full build")
	}
	marker := int64(len("NOT-INDEXED: contains binary content"))
	for step := range 3 {
		writeTrackedFile(t, repoDir, "blob.bin", string(bytes.Repeat([]byte{0, byte(step + 10), 2, 3}, 2000)))
		before := readShardFileState(t, plan.indexDir, fallbackGitRepositoryName(repoDir))
		reindexGit(t, t.Context(), paths, plan)
		requireTombstoneOnlyDeltaOrNewShard(t, before, readShardFileState(t, plan.indexDir, fallbackGitRepositoryName(repoDir)))
		state, ok := readCommittedGitState(plan.cacheDir)
		if !ok || state.baseHead != base.baseHead {
			t.Fatalf("commit %d: state ok=%t base=%s, want the delta on base %s", step, ok, state.baseHead, base.baseHead)
		}
		if live, dead := state.liveBytes-base.liveBytes, marker*int64(step); live != marker || state.deadBytes != dead {
			t.Fatalf("commit %d: live bytes grew by %d, dead_bytes=%d, want %d and %d", step, live, state.deadBytes, marker, dead)
		}
	}
}

// TestPrepareNativeGitDeltaSelectsFull commits one change on a built base. Each
// subtest makes one cause of a full build. The causes are damage of a record
// that the delta needs, a missing base commit, and a change larger than the
// build window. The check then gives no delta and no error. Each subtest takes
// its damage back, and at the end the same commit is a delta again.
func TestPrepareNativeGitDeltaSelectsFull(t *testing.T) {
	requireTools(t)
	repoDir, paths, plan := prepareNativeDeltaFixture(t)
	base := captureHeadForTest(t, repoDir)
	writeTrackedFile(t, repoDir, "next.go", "package next\n")
	target := captureHeadForTest(t, repoDir)
	scan, err := scanFamily(plan.indexDir)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(plan.cacheDir, committedGitStateFile)
	// replace writes data to path until the subtest ends. No data removes the
	// file.
	replace := func(t *testing.T, path, data string) {
		t.Helper()
		old, readErr := os.ReadFile(path)
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Remove(path)
			if readErr == nil {
				writeFixtureFile(t, path, string(old))
			}
		})
		if data != "" {
			writeFixtureFile(t, path, data)
		}
	}
	// changeState writes the committed state with change applied.
	changeState := func(t *testing.T, change func(*committedGitState)) {
		t.Helper()
		state, ok := readCommittedGitState(plan.cacheDir)
		if !ok {
			t.Fatal("read committed state")
		}
		replace(t, statePath, "")
		change(&state)
		if err := writeCommittedGitState(plan.cacheDir, state); err != nil {
			t.Fatal(err)
		}
	}
	prepare := func(t *testing.T) (*nativeGitDelta, error) {
		t.Helper()
		// Zoekt's metadata reader panics on a null record. The read runs
		// through the shard-call guard, so the process keeps running.
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Fatalf("the delta check panicked: %v", recovered)
			}
		}()
		return prepareNativeGitDelta(t.Context(), paths.RepoDir, plan.corpusStore, target, scan)
	}

	for _, tc := range []struct {
		name  string
		cause func(*testing.T)
	}{
		{"state missing", func(t *testing.T) { replace(t, statePath, "") }},
		{"state malformed", func(t *testing.T) { replace(t, statePath, "not state\n") }},
		{"state of another head", func(t *testing.T) {
			changeState(t, func(state *committedGitState) { state.head = target })
		}},
		{"state with more base shards than the family", func(t *testing.T) {
			changeState(t, func(state *committedGitState) { state.baseShards++ })
		}},
		{"null shard metadata", func(t *testing.T) {
			replace(t, filepath.Join(plan.indexDir, familyShard(t, plan.indexDir, false, 0).name+".meta"), "null")
		}},
		{"invalid family manifest", func(t *testing.T) {
			replace(t, filepath.Join(plan.indexDir, familyManifestFile), "invalid\n")
		}},
		{"base commit missing", func(t *testing.T) {
			replace(t, filepath.Join(repoDir, ".git", "objects", base.String()[:2], base.String()[2:]), "")
		}},
		{"payload above the window", func(t *testing.T) { swapForTest(t, &indexWindowBytes, 1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.cause(t)
			if delta, err := prepare(t); err != nil || delta != nil {
				t.Fatalf("eligible=%t error=%v, want a full build", delta != nil, err)
			}
		})
	}
	if delta, err := prepare(t); err != nil || delta == nil {
		t.Fatalf("with no damage: eligible=%t error=%v, want a delta", delta != nil, err)
	}
}

// TestPrepareNativeGitDeltaIgnoresZoektConfig sets zoekt.priority before the
// first build and other zoekt.* Git config after a commit. Seek reads no such
// config, so the delta stays eligible.
func TestPrepareNativeGitDeltaIgnoresZoektConfig(t *testing.T) {
	requireTools(t)
	repoDir := initGitRepo(t, "base.go", "package base\n")
	gitRunIn(t, repoDir, "config", "zoekt.priority", "7")
	paths, plan := planGitTestCorpus(t, repoDir)
	reindexGit(t, context.Background(), paths, plan)
	writeTrackedFile(t, repoDir, "next.go", "package next\n")
	gitRunIn(t, repoDir, "config", "zoekt.name", "config-change")
	gitRunIn(t, repoDir, "config", "zoekt.web-url", "https://example.test/config-change")
	scan, err := scanFamily(plan.indexDir)
	if err != nil {
		t.Fatal(err)
	}
	delta, err := prepareNativeGitDelta(t.Context(), paths.RepoDir, plan.corpusStore, captureHeadForTest(t, paths.RepoDir), scan)
	if err != nil || delta == nil {
		t.Fatalf("zoekt config: eligible=%t error=%v", delta != nil, err)
	}
}

// TestNativeDeltaSeedLinkErrorFallsBack gives the delta a seed shard that
// does not link. A full build links no seed. So the error wraps
// errNativeDeltaFallback, which asks for a full build, and the link error.
func TestNativeDeltaSeedLinkErrorFallsBack(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "git-x_v16.00000.zoekt")
	err := indexNativeGitDelta(t.Context(), t.TempDir(), t.TempDir(), []string{missing}, &nativeGitDelta{}, 1)
	if !errors.Is(err, errNativeDeltaFallback) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("seed link error %v, want errNativeDeltaFallback with the link error", err)
	}
}

// TestNativeDeltaOnADamagedRecordBuildsInFull builds three commits, so the
// committed family has later shards with records. It damages the record of
// shard 1 with bytes of the same size and file time, after one more commit. The
// native delta reads that record in its Finish. The read panics on "null" and
// returns a JSON error on other bytes. In both cases the stage builds the
// family in full with no warning, and the search finds the new file. That build
// replaces the family, so each subtest starts from a copy of the corpus.
func TestNativeDeltaOnADamagedRecordBuildsInFull(t *testing.T) {
	requireTools(t)
	repo := initGitRepo(t, "f0.go", "package f\n// zqdelta0\n")
	paths, plan := planGitTestCorpus(t, repo)
	reindexGit(t, t.Context(), paths, plan)
	for index := 1; index <= 2; index++ {
		writeTrackedFile(t, repo, fmt.Sprintf("f%d.go", index), fmt.Sprintf("package f\n// zqdelta%d\n", index))
		reindexGit(t, t.Context(), paths, plan)
	}
	meta := filepath.Join(plan.indexDir, familyShard(t, plan.indexDir, false, 1).name+".meta")
	info, err := os.Stat(meta)
	if err != nil {
		t.Fatalf("no record on shard 1: %v", err)
	}
	writeTrackedFile(t, repo, "f3.go", "package f\n// zqdelta3\n")
	corpus := filepath.Join(t.TempDir(), "corpus")
	plCopyTree(t, plan.cacheDir, corpus)
	for _, record := range []string{"null", "{garbage"} {
		t.Run(record, func(t *testing.T) {
			if err := os.RemoveAll(plan.cacheDir); err != nil {
				t.Fatal(err)
			}
			plCopyTree(t, corpus, plan.cacheDir)
			writeFixtureFile(t, meta, record+strings.Repeat(" ", int(info.Size())-len(record)))
			if err := os.Chtimes(meta, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			logs := captureTestLogs(t, slog.LevelWarn)
			output, err := seek(t, "--lexical-only", "zqdelta3", repo)
			if err != nil || !strings.Contains(output, "f3.go") {
				t.Fatalf("the search after the damage lost the new file: %v\n%s", err, output)
			}
			if records := logs.Records(); len(records) > 0 {
				t.Fatalf("the damaged delta gave the warning %q", records[0].Message)
			}
		})
	}
}
