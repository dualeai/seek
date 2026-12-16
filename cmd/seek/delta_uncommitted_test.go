package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sourcegraph/zoekt/index"
)

// dirtyAndIndex rewrites the working-tree file at relPath with content, runs
// one indexing cycle, and returns the shard count of repoUncommitted after
// it. It sets the mtime from the Go clock, 1 to 5 µs after the current time.
// A file-system clock can give two quick writes of the same size one mtime,
// and statUncommittedCandidates would then see no change.
func dirtyAndIndex(t *testing.T, ctx context.Context, paths gitPaths, plan node, relPath, content string) int {
	t.Helper()
	if err := os.WriteFile(filepath.Join(paths.RepoDir, relPath), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Duration(1+time.Now().UnixNano()%5) * time.Microsecond)
	_ = os.Chtimes(filepath.Join(paths.RepoDir, relPath), future, future)

	reindexGit(t, ctx, paths, plan)
	return repositoryShardCount(plan.indexDir, repoUncommitted)
}

// TestDeltaUncommitted_RapidEditsKeepLatestOnly edits one dirty file and builds
// after each edit. The first build is a full build, and each later build adds
// one delta shard. The latest delta must hide the copy of the file in the full
// shard and in each older delta shard.
func TestDeltaUncommitted_RapidEditsKeepLatestOnly(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "app.go", "package main\n// committed_baseline\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)

	for i := range 4 {
		shards := dirtyAndIndex(t, ctx, paths, plan, "app.go", fmt.Sprintf("package main\n// dirty_edit_%d\n", i))
		// A full rebuild in place of a delta keeps one shard.
		if shards != i+1 {
			t.Fatalf("uncommitted shards after edit %d=%d, want %d", i, shards, i+1)
		}
		// One live copy holds a marker, and it is the latest one.
		requireMatchedFiles(t, plan, "dirty_edit_", "app.go")
		requireMatchedFiles(t, plan, fmt.Sprintf("dirty_edit_%d", i), "app.go")
	}
}

// TestDeltaUncommitted_DirtyToCommittedLeavesOneCopy commits the one dirty
// file and indexes again: the search finds one copy of the file, not a
// committed and an uncommitted copy.
func TestDeltaUncommitted_DirtyToCommittedLeavesOneCopy(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "app.go", "package main\n// initial_clean\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)

	// Make the file dirty and index.
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package main\n// dirty_then_committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reindexGit(t, ctx, paths, plan)
	if r, _ := searchPlannedCorpusForTest(ctx, plan, "dirty_then_committed"); len(r) == 0 {
		t.Fatal("dirty marker must be findable")
	}

	// Commit it and index. The dirty set is now empty.
	gitRunIn(t, dir, "add", ".")
	gitRunIn(t, dir, "commit", "-m", "promote dirty to committed")
	reindexGit(t, ctx, paths, plan)

	results, err := searchPlannedCorpusForTest(ctx, plan, "dirty_then_committed")
	if err != nil {
		t.Fatalf("search after commit: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected exactly 1 hit (committed shard), got %d", len(results))
	}
}

func TestDeltaUncommitted_CommittedToDirtyHidesCommittedContent(t *testing.T) {
	requireTools(t)

	// The node read hides the committed copy of a dirty file, so dirty content
	// replaces committed content. Use runSeekInRepo to exercise the public
	// search path.
	dir := initGitRepo(t, "app.go", "package main\n// committed_only_marker\n")

	files, err := runSeekInRepo(t, dir, "committed_only_marker")
	if err != nil {
		t.Fatalf("baseline search: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("committed marker baseline must be findable")
	}

	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package main\n// dirty_replaces_committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	committedAfter, _ := runSeekInRepo(t, dir, "committed_only_marker")
	if len(committedAfter) != 0 {
		t.Fatalf("the committed copy of a dirty file still matches: %v", committedAfter)
	}
	dirtyAfter, err := runSeekInRepo(t, dir, "dirty_replaces_committed")
	if err != nil {
		t.Fatalf("dirty search: %v", err)
	}
	if len(dirtyAfter) == 0 {
		t.Fatal("dirty content must be findable through the full run path")
	}
}

func TestDeltaUncommitted_EmptyDirtySetCleansShards(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "app.go", "package main\n// empty_dirty_marker\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	reindexGit(t, ctx, paths, plan)

	// Dirty the file and index it, so uncommitted shards exist.
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package main\n// dirty_phase\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reindexGit(t, ctx, paths, plan)
	if repositoryShardCount(plan.indexDir, repoUncommitted) == 0 {
		t.Fatal("expected at least one uncommitted shard after dirty cycle")
	}

	// Revert the file to its committed content. The dirty set of the next
	// cycle is empty, so the build must remove the shards and the manifest.
	gitRunIn(t, dir, "checkout", "--", "app.go")
	reindexGit(t, ctx, paths, plan)

	if got := repositoryShardCount(plan.indexDir, repoUncommitted); got != 0 {
		t.Fatalf("expected uncommitted shards cleared, got %d", got)
	}
	if _, err := os.Stat(filepath.Join(plan.cacheDir, uncommittedManifestFileName)); !os.IsNotExist(err) {
		t.Fatalf("manifest should be removed on empty dirty set, stat err=%v", err)
	}
}

func TestDeltaUncommitted_CorruptManifestFallsBackToFullRebuild(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "app.go", "package main\n// corrupt_manifest_baseline\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)

	// Two dirty cycles write a manifest, a full shard and a delta shard. With
	// more than one shard before the corruption, the one shard of a full
	// rebuild differs from the prior state.
	for i := range 2 {
		body := fmt.Sprintf("package main\n// pre_corruption_marker_%d\n", i)
		if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		reindexGit(t, ctx, paths, plan)
	}
	shardsBefore := repositoryShardCount(plan.indexDir, repoUncommitted)
	if shardsBefore < 2 {
		t.Fatalf("uncommitted shards=%d, want a full shard and a delta shard", shardsBefore)
	}

	// Corrupt the manifest with a truncated JSON payload.
	manifestPath := filepath.Join(plan.cacheDir, uncommittedManifestFileName)
	if err := os.WriteFile(manifestPath, []byte(`{"version":1,"state":"x","files":`), 0o644); err != nil {
		t.Fatal(err)
	}

	// readUncommittedManifest returns ok=false for the corrupt manifest, so
	// the next cycle builds the family in full: one shard and a new manifest.
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package main\n// post_corruption_marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reindexGit(t, ctx, paths, plan)

	if r, _ := searchPlannedCorpusForTest(ctx, plan, "post_corruption_marker"); len(r) == 0 {
		t.Fatal("post-corruption marker must remain searchable via full rebuild")
	}
	if r, _ := searchPlannedCorpusForTest(ctx, plan, "pre_corruption_marker_1"); len(r) != 0 {
		t.Fatal("pre-corruption marker should not survive a full rebuild")
	}

	// Proof that the full rebuild ran:
	//   1. A full rebuild of one small file writes one uncommitted shard.
	//   2. It writes a valid manifest, whose state replaces the "x" of the
	//      truncated one.
	shardsAfter := repositoryShardCount(plan.indexDir, repoUncommitted)
	if shardsAfter != 1 {
		t.Fatalf("fallback rebuild should leave a single uncommitted shard, got %d (was %d)", shardsAfter, shardsBefore)
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("manifest must be regenerated by the fallback, read err=%v", err)
	}
	var manifest uncommittedManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("regenerated manifest must be valid JSON: %v", err)
	}
	if manifest.State == "" || manifest.State == "x" {
		t.Fatalf("regenerated manifest state must be refreshed from a real index cycle, got %q", manifest.State)
	}
}

// TestDeltaUncommitted_ShardThresholdTriggersFullRebuild takes an uncommitted
// family to the delta shard limit and checks the build that comes next. The
// limit reads only the shard count above the full base, so links to the base
// shard fill the family. An edit and a build for each shard would give the same
// count.
func TestDeltaUncommitted_ShardThresholdTriggersFullRebuild(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "app.go", "package main\n// uthreshold_baseline\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	edit := func(i int) int {
		t.Helper()
		return dirtyAndIndex(t, ctx, paths, plan, "app.go", fmt.Sprintf("package main\n// uthreshold_cycle_%d\n", i))
	}
	if got := edit(0); got != 1 {
		t.Fatalf("uncommitted shards of the full build=%d, want 1", got)
	}
	linkFamilyShards(t, plan.indexDir, true, 1, maxUncommittedDeltaShards)

	// The check permits a delta while the family holds at most
	// maxUncommittedDeltaShards delta shards, so that delta takes the family
	// above the threshold. The next build is a full build of one shard.
	if got := edit(1); got != maxUncommittedDeltaShards+2 {
		t.Fatalf("uncommitted shards after the delta at the threshold=%d, want %d", got, maxUncommittedDeltaShards+2)
	}
	// The delta hides the copy of the file in each older shard.
	requireMatchedFiles(t, plan, "uthreshold_cycle_", "app.go")
	if got := edit(2); got != 1 {
		t.Fatalf("uncommitted shards after the delta above the threshold=%d, want the full build of 1", got)
	}

	// The full build holds only the latest content.
	requireMatchedFiles(t, plan, "uthreshold_cycle_", "app.go")
	requireMatchedFiles(t, plan, "uthreshold_cycle_2", "app.go")
}

// TestDeltaUncommitted_DeltaAboveLargeFullBase gives an uncommitted family
// whose manifest records more base shards than maxUncommittedDeltaShards. The
// cap counts only the shards that deltas add since the last full build. So each
// edit of one dirty file takes a delta, which keeps uncommitted shard 0. The
// second edit checks that the delta keeps the base count in the manifest. The
// full build writes three shards and records that count. Links and the count in
// the manifest then make the large base.
func TestDeltaUncommitted_DeltaAboveLargeFullBase(t *testing.T) {
	requireTools(t)
	// Zoekt ends a shard when its content passes shardMax. Each file holds
	// more than half of it, so each shard holds two files.
	const fileBytes = 3000
	swapForTest(t, &shardMax, 4096)
	dir := initGitRepo(t, "app.go", "package main\n// large_base_baseline\n")
	const fullShards = 3
	for i := range 2 * fullShards {
		writeFileAt(t, dir, fmt.Sprintf("dirty_%d.txt", i), strings.Repeat(string(rune('a'+i)), fileBytes))
	}
	ctx := t.Context()
	paths, plan := planGitTestCorpus(t, dir)
	reindexGit(t, ctx, paths, plan)
	manifest, ok := readUncommittedManifest(plan.cacheDir, readStateFile(plan.cacheDir))
	if shards := repositoryShardCount(plan.indexDir, repoUncommitted); !ok || shards != fullShards || manifest.BaseShards != fullShards {
		t.Fatalf("the full build wrote %d uncommitted shards and records base_shards=%d ok=%t, want %d", shards, manifest.BaseShards, ok, fullShards)
	}
	const base = maxUncommittedDeltaShards + 4
	linkFamilyShards(t, plan.indexDir, true, fullShards, base-1)
	if err := writeUncommittedManifest(plan.cacheDir, manifest.State, manifest.Files, manifest.DeadBytes, base); err != nil {
		t.Fatal(err)
	}
	baseBefore := firstShardInfo(t, plan.indexDir, true)

	for edit := 1; edit <= 2; edit++ {
		marker := fmt.Sprintf("large_base_delta_beacon_%d", edit)
		name := fmt.Sprintf("dirty_%d.txt", edit)
		shards := dirtyAndIndex(t, ctx, paths, plan, name, marker+"\n")
		if !os.SameFile(baseBefore, firstShardInfo(t, plan.indexDir, true)) {
			t.Fatalf("edit %d: the build replaced uncommitted shard 0: a full rebuild ran, not a delta", edit)
		}
		if shards != base+edit {
			t.Fatalf("edit %d: shards=%d, want the %d base shards and %d delta shards", edit, shards, base, edit)
		}
		requireMatchedFiles(t, plan, marker, name)
		if edit == 1 {
			// A commit of a new file changes HEAD and no dirty file, so the
			// build only refreshes the uncommitted manifest. The refresh must
			// keep the base count, or the next edit rebuilds in full.
			writeTrackedFile(t, dir, "committed.txt", "large_base_commit\n")
			reindexGit(t, ctx, paths, plan)
		}
	}
}

// TestUncommittedDeltaPossible_ShardCapCountsShardsAboveTheFullBase checks the
// bounds of the uncommitted cap on a live family of empty shard files. The cap
// counts only the shards above the full-build count of the manifest. With base
// 0, the manifest has no base_shards field, as the manifest of an older build.
// The cap then counts every shard.
func TestUncommittedDeltaPossible_ShardCapCountsShardsAboveTheFullBase(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "a.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const base = maxUncommittedDeltaShards + 8
	for _, tc := range []struct {
		name   string
		shards int
		base   int
		delta  bool
	}{
		{name: "large-full-base", shards: base, base: base, delta: true},
		{name: "cap-above-base", shards: base + maxUncommittedDeltaShards, base: base, delta: true},
		{name: "above-cap-above-base", shards: base + maxUncommittedDeltaShards + 1, base: base},
		{name: "no-base-at-cap", shards: maxUncommittedDeltaShards, delta: true},
		{name: "no-base-above-cap", shards: maxUncommittedDeltaShards + 1},
		{name: "base-ahead-of-family", shards: 10, base: 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cacheDir, indexDir := t.TempDir(), t.TempDir()
			for i := range tc.shards {
				name := fmt.Sprintf("%s_v16.%05d.zoekt", repoUncommitted, i)
				if err := os.WriteFile(filepath.Join(indexDir, name), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeUncommittedManifest(cacheDir, "cached", nil, 0, tc.base); err != nil {
				t.Fatal(err)
			}
			store := corpusStore{cacheDir: cacheDir, indexDir: indexDir}
			got := uncommittedDeltaPossible(t.Context(), repoDir, store, "cached", true, []string{"a.go"})
			if (got != nil) != tc.delta {
				t.Fatalf("delta=%t, want %t (shards=%d base=%d)", got != nil, tc.delta, tc.shards, tc.base)
			}
		})
	}
}

func TestDeltaUncommitted_ManifestRecordsEveryDirtyFile(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "app.go", "package main\n// manifest_shape_baseline\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)

	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package main\n// a_marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte("package main\n// b_marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reindexGit(t, ctx, paths, plan)

	// Check that the manifest contains each dirty file with its on-disk stat
	// fingerprint.
	data, err := os.ReadFile(filepath.Join(plan.cacheDir, uncommittedManifestFileName))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest uncommittedManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if manifest.Version != uncommittedManifestVersion {
		t.Fatalf("manifest version: got %d want %d", manifest.Version, uncommittedManifestVersion)
	}

	got := make(map[string]uncommittedManifestEntry, len(manifest.Files))
	for _, e := range manifest.Files {
		got[e.Name] = e
	}
	for _, name := range []string{"a.go", "b.go"} {
		entry, ok := got[name]
		if !ok {
			t.Fatalf("manifest missing dirty file %q (have %d entries)", name, len(manifest.Files))
		}
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("lstat %s: %v", name, err)
		}
		if entry.Size != info.Size() {
			t.Fatalf("manifest entry %q size %d does not match on-disk size %d", name, entry.Size, info.Size())
		}
		// mtime granularity differs across filesystems, but Mtime must be
		// non-zero for a freshly-written file.
		if entry.Mtime == 0 {
			t.Fatalf("manifest entry %q has zero mtime", name)
		}
		if entry.Ino == 0 {
			t.Fatalf("manifest entry %q has zero inode", name)
		}
	}

	// The manifest must sort its entries by name, each name once: the next
	// build merges it with sorted candidates (diffUncommittedAgainstManifest).
	for i := 1; i < len(manifest.Files); i++ {
		if manifest.Files[i-1].Name >= manifest.Files[i].Name {
			t.Fatalf("manifest entries not sorted: %q then %q", manifest.Files[i-1].Name, manifest.Files[i].Name)
		}
	}
}

// TestDeltaUncommitted_NewEditedAndDeletedFilesInOneDelta builds three dirty
// files. Then it adds a new untracked file, edits one dirty file and deletes
// another one. One delta must show each change and keep the third dirty file.
func TestDeltaUncommitted_NewEditedAndDeletedFilesInOneDelta(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "app.go", "package main\n// initial\n")
	writeFileAt(t, dir, "app.go", "package main\n// app_edited\n")
	writeFileAt(t, dir, "first.go", "package main\n// first_dirty_marker\n")
	writeFileAt(t, dir, "second.go", "package main\n// second_dirty_marker\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	reindexGit(t, ctx, paths, plan)
	requireMatchedFiles(t, plan, "first_dirty_marker", "first.go")

	if err := os.Remove(filepath.Join(dir, "first.go")); err != nil {
		t.Fatal(err)
	}
	writeFileAt(t, dir, "new.go", "package main\n// brand_new_dirty_marker\n")
	writeFileAt(t, dir, "second.go", "package main\n// second_dirty_marker_v2\n")
	before := readShardFileState(t, plan.indexDir, repoUncommitted)
	reindexGit(t, ctx, paths, plan)
	requireTombstoneOnlyDeltaOrNewShard(t, before, readShardFileState(t, plan.indexDir, repoUncommitted))

	requireMatchedFiles(t, plan, "brand_new_dirty_marker", "new.go")
	requireMatchedFiles(t, plan, "app_edited", "app.go")
	requireMatchedFiles(t, plan, "first_dirty_marker")
	requireMatchedFiles(t, plan, "second_dirty_marker", "second.go")
	requireMatchedFiles(t, plan, "second_dirty_marker_v2", "second.go")
}

// TestDeltaUncommitted_RemovalOnlyHidesTheRemovedFile edits one dirty file, so
// a delta shard holds it alone, then removes that file with no other change.
// The delta writes tombstones only: each uncommitted shard keeps its inode, and
// only the .meta sidecars change. The removed file must leave the results, and
// every other file must stay. The next delta and a full rebuild must keep these
// results.
func TestDeltaUncommitted_RemovalOnlyHidesTheRemovedFile(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "app.go", "package main\n// committed_base\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)

	if err := os.WriteFile(filepath.Join(dir, "keep.go"), []byte("package main\n// keep_first_marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gone.go"), []byte("package main\n// gone_first_marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reindexGit(t, ctx, paths, plan)
	if shards := dirtyAndIndex(t, ctx, paths, plan, "gone.go", "package main\n// gone_second_marker\n"); shards < 2 {
		t.Fatalf("uncommitted shards=%d, want a delta shard for the edit", shards)
	}

	if err := os.Remove(filepath.Join(dir, "gone.go")); err != nil {
		t.Fatal(err)
	}
	before := readShardFileState(t, plan.indexDir, repoUncommitted)
	reindexGit(t, ctx, paths, plan)
	requireTombstoneOnlyDelta(t, before, readShardFileState(t, plan.indexDir, repoUncommitted))
	requireMatchedFiles(t, plan, "gone_")
	requireMatchedFiles(t, plan, "keep_first_marker", "keep.go")
	requireMatchedFiles(t, plan, "committed_base", "app.go")

	dirtyAndIndex(t, ctx, paths, plan, "keep.go", "package main\n// keep_second_marker\n")
	requireMatchedFiles(t, plan, "gone_")
	requireMatchedFiles(t, plan, "keep_first_marker")
	requireMatchedFiles(t, plan, "keep_second_marker", "keep.go")
	requireMatchedFiles(t, plan, "committed_base", "app.go")

	// With no manifest, the next build reads every dirty file again.
	deleteUncommittedManifest(plan.cacheDir)
	if err := os.WriteFile(filepath.Join(dir, "added.go"), []byte("package main\n// added_marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reindexGit(t, ctx, paths, plan)
	requireMatchedFiles(t, plan, "gone_")
	requireMatchedFiles(t, plan, "keep_first_marker")
	requireMatchedFiles(t, plan, "keep_second_marker", "keep.go")
	requireMatchedFiles(t, plan, "added_marker", "added.go")
	requireMatchedFiles(t, plan, "committed_base", "app.go")
}

// shardFileState identifies a shard family on disk by file name: the inode of
// each .zoekt file and the content of each .meta sidecar.
type shardFileState struct {
	shards map[string]uint64
	metas  map[string]string
}

// readShardFileState reads the shard files of repoName in indexDir.
func readShardFileState(t *testing.T, indexDir, repoName string) shardFileState {
	t.Helper()
	state := shardFileState{shards: map[string]uint64{}, metas: map[string]string{}}
	for _, shard := range repositoryShardFiles(indexDir, repoName) {
		info, err := os.Stat(shard)
		if err != nil {
			t.Fatal(err)
		}
		state.shards[filepath.Base(shard)] = info.Sys().(*syscall.Stat_t).Ino
		if meta, err := os.ReadFile(shard + ".meta"); err == nil {
			state.metas[filepath.Base(shard)] = string(meta)
		}
	}
	return state
}

// requireTombstoneOnlyDelta fails unless after has the shard files of before,
// each with its inode, and at least one changed .meta sidecar. Then a delta
// wrote only tombstones and rebuilt no shard.
func requireTombstoneOnlyDelta(t *testing.T, before, after shardFileState) {
	t.Helper()
	if !maps.Equal(before.shards, after.shards) {
		t.Fatalf("shard files changed: before=%v after=%v", before.shards, after.shards)
	}
	if maps.Equal(before.metas, after.metas) {
		t.Fatal("no .meta sidecar changed: the delta wrote no tombstone")
	}
}

// requireFullRebuild fails unless after shares no shard file with before: the
// build replaced the family.
func requireFullRebuild(t *testing.T, before, after shardFileState) {
	t.Helper()
	for name, inode := range before.shards {
		if after.shards[name] == inode {
			t.Fatalf("shard %s kept inode %d: the build was a delta", name, inode)
		}
	}
	if len(after.shards) == 0 {
		t.Fatal("no shard after the full rebuild")
	}
}

// requireTombstoneOnlyDeltaOrNewShard fails unless every shard of before keeps
// its inode in after: the build was a delta, which can add shards.
func requireTombstoneOnlyDeltaOrNewShard(t *testing.T, before, after shardFileState) {
	t.Helper()
	for name, inode := range before.shards {
		if after.shards[name] != inode {
			t.Fatalf("shard %s changed inode %d -> %d: the build was not a delta", name, inode, after.shards[name])
		}
	}
}

// compactionFixtureFile is the content of file i of the compaction tests:
// files of one size, so a count of files is a count of bytes.
func compactionFixtureFile(i int) string {
	return fmt.Sprintf("package main\n// compact_marker_%02d\n", i) + strings.Repeat("// filler line\n", 40)
}

// TestDeltaUncommitted_TombstonedBytesCompactTheFamily removes 2 of 6 dirty
// files of one size, then 1 more. The first delta tombstones 2 files against 4
// live ones and stays a delta. With the second, deltas tombstoned 3 files
// against 3 live ones, so the build replaces the family
// (deltaNeedsCompaction).
func TestDeltaUncommitted_TombstonedBytesCompactTheFamily(t *testing.T) {
	requireTools(t)
	// A shardMax of 1 KiB puts the floor of deltaNeedsCompaction (one full
	// shard) below the bytes of two of these files of 634 bytes.
	swapForTest(t, &shardMax, 1024)
	dir := initGitRepo(t, "app.go", "package main\n// committed_base\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	for i := range 6 {
		writeFileAt(t, dir, fmt.Sprintf("d%02d.go", i), compactionFixtureFile(i))
	}
	reindexGit(t, ctx, paths, plan)
	remove := func(files ...int) {
		t.Helper()
		for _, i := range files {
			if err := os.Remove(filepath.Join(dir, fmt.Sprintf("d%02d.go", i))); err != nil {
				t.Fatal(err)
			}
		}
		reindexGit(t, ctx, paths, plan)
	}

	before := readShardFileState(t, plan.indexDir, repoUncommitted)
	remove(0, 1)
	requireTombstoneOnlyDelta(t, before, readShardFileState(t, plan.indexDir, repoUncommitted))

	before = readShardFileState(t, plan.indexDir, repoUncommitted)
	remove(2)
	requireFullRebuild(t, before, readShardFileState(t, plan.indexDir, repoUncommitted))
	requireMatchedFiles(t, plan, "compact_marker_", "d03.go", "d04.go", "d05.go")
}

// TestNameOnlyMarkerBytes checks the bytes that a shard document holds for
// each kind of document (heldContentBytes). A document kept by name only, by
// the reader or by Zoekt's own check, holds Zoekt's NOT-INDEXED marker. Any
// other document holds its content.
func TestNameOnlyMarkerBytes(t *testing.T) {
	late := append(bytes.Repeat([]byte("a"), 9000), 0)
	for _, test := range []struct {
		name string
		doc  fileContent
		held int64
	}{
		{"text", fileContent{content: []byte("package main\n")}, 13},
		{"empty", fileContent{}, 0},
		{"two bytes", fileContent{content: []byte("ab")}, int64(len("NOT-INDEXED: contains too few trigrams"))},
		{"NUL after the reader's probe", fileContent{content: late}, int64(len("NOT-INDEXED: contains binary content"))},
		{"binary by the reader", fileContent{skipReason: index.SkipReasonBinary}, int64(len("NOT-INDEXED: contains binary content"))},
		{"too large", fileContent{skipReason: index.SkipReasonTooLarge}, int64(len("NOT-INDEXED: exceeds the maximum size limit"))},
		{"no bytes", fileContent{skipReason: seekNoBytesReason}, int64(len("NOT-INDEXED: contains too many trigrams"))},
	} {
		if got := heldContentBytes(test.doc); got != test.held {
			t.Errorf("%s: held=%d, want %d", test.name, got, test.held)
		}
	}
}

// binaryFixtureFile is a file of 8,000 bytes with NUL bytes: its shard holds
// a marker of 36 bytes.
var binaryFixtureFile = bytes.Repeat([]byte{0, 1, 2, 3}, 2000)

// textFixture8000 is a text file of 8,000 bytes.
var textFixture8000 = bytes.Repeat([]byte("// text line of about eighty bytes for the large text file of the fixture\n"), 110)[:8000]

// TestDeltaUncommitted_TextFileThatBecomesBinaryCompacts makes a dirty text
// file of 8,000 bytes binary beside 4 dirty text files of 634 bytes. Before the
// reads, the file counts at its size, so the rule keeps a delta. After the
// reads, it counts as its 36-byte marker. Its old 8,000 bytes are then more
// than the bytes of the 4 text files and the marker. So the family builds in
// full (deltaNeedsCompaction).
func TestDeltaUncommitted_TextFileThatBecomesBinaryCompacts(t *testing.T) {
	requireTools(t)
	// A shardMax of 1 KiB puts the floor of deltaNeedsCompaction (one full
	// shard) below the 8,000 bytes of the text file.
	swapForTest(t, &shardMax, 1024)
	dir := initGitRepo(t, "app.go", "package main\n// committed_base\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	for i := range 4 {
		writeFileAt(t, dir, fmt.Sprintf("d%02d.go", i), compactionFixtureFile(i))
	}
	writeFileAt(t, dir, "big.txt", string(textFixture8000))
	reindexGit(t, ctx, paths, plan)
	before := readShardFileState(t, plan.indexDir, repoUncommitted)
	writeFileAt(t, dir, "big.txt", string(binaryFixtureFile))
	reindexGit(t, ctx, paths, plan)
	requireFullRebuild(t, before, readShardFileState(t, plan.indexDir, repoUncommitted))
}

// TestDeltaUncommitted_BinaryFileThatBecomesTextStaysADelta removes 3 of 4
// dirty text files of 634 bytes while a dirty binary file becomes 20,280 bytes
// of text. Before the reads, the changed file counts at an upper bound of its
// shard bytes, not at its old marker. So the rule keeps the delta that the read
// bytes keep. At its old marker, the 3 dead text files and that marker would be
// more than the live bytes (deltaNeedsCompaction).
func TestDeltaUncommitted_BinaryFileThatBecomesTextStaysADelta(t *testing.T) {
	requireTools(t)
	// A shardMax of 1 KiB puts the floor of deltaNeedsCompaction (one full
	// shard) below the bytes of two of these files of 634 bytes.
	swapForTest(t, &shardMax, 1024)
	dir := initGitRepo(t, "app.go", "package main\n// committed_base\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	for i := range 4 {
		writeFileAt(t, dir, fmt.Sprintf("d%02d.go", i), compactionFixtureFile(i))
	}
	writeFileAt(t, dir, "blob.bin", string(binaryFixtureFile))
	reindexGit(t, ctx, paths, plan)
	before := readShardFileState(t, plan.indexDir, repoUncommitted)
	for i := range 3 {
		if err := os.Remove(filepath.Join(dir, fmt.Sprintf("d%02d.go", i))); err != nil {
			t.Fatal(err)
		}
	}
	writeFileAt(t, dir, "blob.bin", strings.Repeat("// text line of the former binary file\n", 520))
	reindexGit(t, ctx, paths, plan)
	requireTombstoneOnlyDeltaOrNewShard(t, before, readShardFileState(t, plan.indexDir, repoUncommitted))
}

// TestDeltaUncommitted_BinaryFilesCountTheirMarker removes 3 of 4 dirty text
// files beside a dirty binary file of 8,000 bytes. The binary file counts as
// its marker, so 3 dead text files against 1 live one and the marker rebuild
// the family (deltaNeedsCompaction).
func TestDeltaUncommitted_BinaryFilesCountTheirMarker(t *testing.T) {
	requireTools(t)
	// A shardMax of 1 KiB puts the floor of deltaNeedsCompaction (one full
	// shard) below the bytes of two of these files of 634 bytes.
	swapForTest(t, &shardMax, 1024)
	dir := initGitRepo(t, "app.go", "package main\n// committed_base\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	for i := range 4 {
		writeFileAt(t, dir, fmt.Sprintf("d%02d.go", i), compactionFixtureFile(i))
	}
	writeFileAt(t, dir, "blob.bin", string(binaryFixtureFile))
	reindexGit(t, ctx, paths, plan)
	before := readShardFileState(t, plan.indexDir, repoUncommitted)
	for i := range 3 {
		if err := os.Remove(filepath.Join(dir, fmt.Sprintf("d%02d.go", i))); err != nil {
			t.Fatal(err)
		}
	}
	reindexGit(t, ctx, paths, plan)
	requireFullRebuild(t, before, readShardFileState(t, plan.indexDir, repoUncommitted))
}

// TestDeltaUncommitted_OnlyAMissingFileIsGone stats a deleted file and a file
// at the root whose name is longer than 255 bytes. Lstat of the long name fails
// with ENAMETOOLONG on Linux and macOS. The file is at the root: below a
// missing folder, Lstat would fail with ENOENT first. Only the deleted file is
// gone, and the delta reads the other one. A gone file gets no manifest entry,
// so when it comes back, the delta tombstones nothing.
func TestDeltaUncommitted_OnlyAMissingFileIsGone(t *testing.T) {
	long := strings.Repeat("z", 300) + ".txt"
	candidates := statUncommittedCandidates(t.TempDir(), []string{"deleted.txt", long})
	if len(candidates) != 2 || !candidates[0].gone || candidates[1].gone {
		t.Fatalf("candidates=%+v, want deleted.txt gone and the long path not", candidates)
	}
	if entries := uncommittedManifestEntries(candidates); len(entries) != 1 || entries[0].Name != long {
		t.Fatalf("entries=%+v, want the long path only", entries)
	}
	toRead, changed, _ := diffUncommittedAgainstManifest(candidates, uncommittedManifest{})
	if len(toRead) != 1 || toRead[0].Name != long || !slices.Equal(changed, []string{long}) {
		t.Fatalf("toRead=%+v changed=%v, want the long path only", toRead, changed)
	}
}
