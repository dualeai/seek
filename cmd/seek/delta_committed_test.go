package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// reindexGit runs one build of the Git node at plan for the current state of
// the repository. It passes the state hash that a search gives the build. The
// build picks a committed delta or a full build.
func reindexGit(t testing.TB, ctx context.Context, paths gitPaths, plan node) {
	t.Helper()
	state := mustGitRepoStateIn(t, ctx, paths.RepoDir)
	hash := gitCorpusStateHash(paths, state)
	if err := runIndexingWithCache(ctx, paths, plan.corpusStore, state, hash); err != nil {
		t.Fatalf("runIndexingWithCache: %v", err)
	}
}

// familyShard returns shard num of the committed or the uncommitted family in
// indexDir.
func familyShard(t *testing.T, indexDir string, uncommitted bool, num int) familyMember {
	t.Helper()
	scan, err := scanFamily(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range scan.members {
		if member.shard && member.uncommitted == uncommitted && member.numbered && member.num == num {
			return member
		}
	}
	t.Fatalf("no shard %d (uncommitted=%t) in %+v", num, uncommitted, scan.members)
	return familyMember{}
}

// linkFamilyShards links shard first-1 of the committed or the uncommitted
// family to the shard numbers from first to last, and writes the family
// manifest. So a test gets a large family with no build for each shard.
func linkFamilyShards(t *testing.T, indexDir string, uncommitted bool, first, last int) {
	t.Helper()
	source := familyShard(t, indexDir, uncommitted, first-1)
	for i := first; i <= last; i++ {
		name := fmt.Sprintf("%s.%05d%s", source.prefix, i, shardSuffix)
		if err := os.Link(filepath.Join(indexDir, source.name), filepath.Join(indexDir, name)); err != nil {
			t.Fatalf("link shard %d: %v", i, err)
		}
	}
	scan, err := scanFamily(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(scan.members))
	for _, member := range scan.members {
		names = append(names, member.name)
	}
	if err := writeFamilyManifest(indexDir, names); err != nil {
		t.Fatal(err)
	}
}

// requireMatchedFiles searches pattern in plan and fails t unless the search
// gives exactly the files in want, each one time. want is sorted.
func requireMatchedFiles(t *testing.T, plan node, pattern string, want ...string) {
	t.Helper()
	results, err := searchPlannedCorpusForTest(t.Context(), plan, pattern)
	if err != nil {
		t.Fatalf("search %s: %v", pattern, err)
	}
	got := make([]string, 0, len(results))
	for _, result := range results {
		got = append(got, result.FileName)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("search %s: files=%q, want %q", pattern, got, want)
	}
}

// TestDeltaCommitted_ModifyDeleteRename commits a change of one file, the
// removal of another file and a rename of a third one. The build of that commit
// is one delta, and each subtest searches for the content of one file after it.
func TestDeltaCommitted_ModifyDeleteRename(t *testing.T) {
	requireTools(t)

	dir := initGitRepoFiles(t, map[string]string{
		"foo.go":    "package main\n// delta_modify_v1\n",
		"doomed.go": "package main\n// delta_delete_marker\n",
		"old.go":    "package main\n// delta_rename_marker\n",
	})
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	reindexGit(t, ctx, paths, plan)
	requireMatchedFiles(t, plan, "delta_modify_v1", "foo.go")
	requireMatchedFiles(t, plan, "delta_delete_marker", "doomed.go")
	requireMatchedFiles(t, plan, "delta_rename_marker", "old.go")
	shardsBefore := committedShardCount(t, plan.indexDir)

	writeFileAt(t, dir, "foo.go", "package main\n// delta_modify_v2\n")
	if err := os.Remove(filepath.Join(dir, "doomed.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "old.go"), filepath.Join(dir, "new.go")); err != nil {
		t.Fatal(err)
	}
	gitRunIn(t, dir, "add", "-A")
	gitRunIn(t, dir, "commit", "-m", "modify, delete, rename")
	reindexGit(t, ctx, paths, plan)

	// A delta adds one shard to the family. A full build replaces the family,
	// so the count would stay the same.
	if shardsAfter := committedShardCount(t, plan.indexDir); shardsAfter != shardsBefore+1 {
		t.Fatalf("shards before=%d after=%d, want one more: a full build replaces the family", shardsBefore, shardsAfter)
	}
	t.Run("modify", func(t *testing.T) {
		requireMatchedFiles(t, plan, "delta_modify_v1")
		requireMatchedFiles(t, plan, "delta_modify_v2", "foo.go")
	})
	t.Run("delete", func(t *testing.T) { requireMatchedFiles(t, plan, "delta_delete_marker") })
	t.Run("rename", func(t *testing.T) { requireMatchedFiles(t, plan, "delta_rename_marker", "new.go") })
}

// TestDeltaCommitted_HeadRewindFallsBackCleanly builds three commits, then
// resets HEAD to the first one. The content of the two later commits must leave
// the index, and the other content must stay.
func TestDeltaCommitted_HeadRewindFallsBackCleanly(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "base.go", "package main\n// rewind_base\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	const steps = 3
	for i := range steps {
		writeTrackedFile(t, dir, fmt.Sprintf("step%d.go", i), fmt.Sprintf("package main\n// rewind_step_%d\n", i))
		reindexGit(t, ctx, paths, plan)
	}
	requireMatchedFiles(t, plan, "rewind_step_", "step0.go", "step1.go", "step2.go")

	// The first cycle builds in full, and each later cycle adds one delta
	// shard. A full build in each cycle would leave one shard.
	if shards := committedShardCount(t, plan.indexDir); shards != steps {
		t.Fatalf("committed shards=%d, want the full build and %d deltas", shards, steps-1)
	}

	// Reset to step 0. The indexed commit stays in the object store, so the
	// native delta can diff it against the new HEAD.
	gitRunIn(t, dir, "reset", "--hard", fmt.Sprintf("HEAD~%d", steps-1))
	reindexGit(t, ctx, paths, plan)
	requireMatchedFiles(t, plan, "rewind_step_", "step0.go")
	requireMatchedFiles(t, plan, "rewind_base", "base.go")
}

// TestDeltaCommitted_RebaseLeavesNoDuplicateHits squashes the commits of a
// family of three shards into one commit with the same tree, then builds it.
// Each file must match one time.
func TestDeltaCommitted_RebaseLeavesNoDuplicateHits(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "base.go", "package main\n// rebase_base\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	// The first build is a full build. Each later build is a
	// delta and adds a shard.
	const steps = 3
	for i := range steps {
		writeTrackedFile(t, dir, fmt.Sprintf("step%d.go", i), fmt.Sprintf("package main\n// rebase_step_%d\n", i))
		reindexGit(t, ctx, paths, plan)
	}
	if shards := committedShardCount(t, plan.indexDir); shards != steps {
		t.Fatalf("committed shards=%d, want the full build and %d deltas", shards, steps-1)
	}

	// The indexed commit stays in the object store, so the native delta can
	// diff it against the new HEAD, and the diff is empty.
	gitRunIn(t, dir, "reset", "--soft", fmt.Sprintf("HEAD~%d", steps))
	gitRunIn(t, dir, "commit", "-m", "squashed steps")
	reindexGit(t, ctx, paths, plan)
	requireMatchedFiles(t, plan, "rebase_step_", "step0.go", "step1.go", "step2.go")
	requireMatchedFiles(t, plan, "rebase_base", "base.go")
}

// TestDeltaCommitted_ShardThresholdTriggersFullRebuild takes a committed
// family to the delta shard limit and checks the build that comes next. The
// limit reads only the shard count above the full base, so links to the base
// shard fill the family. A commit and a build for each shard would give the
// same count.
func TestDeltaCommitted_ShardThresholdTriggersFullRebuild(t *testing.T) {
	requireTools(t)

	dir := initGitRepo(t, "seed.go", "package main\n// threshold_seed\n")
	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	reindexGit(t, ctx, paths, plan)
	linkFamilyShards(t, plan.indexDir, false, 1, maxCommittedDeltaShards)

	// commit commits cycle i, builds, and gives the committed shard count.
	commit := func(i int) int {
		t.Helper()
		writeTrackedFile(t, dir, fmt.Sprintf("c%d.go", i), fmt.Sprintf("package main\n// threshold_cycle_%d\n", i))
		reindexGit(t, ctx, paths, plan)
		return committedShardCount(t, plan.indexDir)
	}

	// The check permits a delta while the family holds at most
	// maxCommittedDeltaShards delta shards, so that delta takes the family
	// above the threshold. The next build is a full build of one shard.
	if got := commit(0); got != maxCommittedDeltaShards+2 {
		t.Fatalf("committed shards after the delta at the threshold=%d, want %d", got, maxCommittedDeltaShards+2)
	}
	if got := commit(1); got != 1 {
		t.Fatalf("committed shards after the delta above the threshold=%d, want the full build of 1", got)
	}

	// The full build holds the content of every commit once.
	requireMatchedFiles(t, plan, "threshold_seed", "seed.go")
	requireMatchedFiles(t, plan, "threshold_cycle_", "c0.go", "c1.go")
}

// TestDeltaCommitted_SubmoduleHostStaysSearchable builds a repository with the
// gitlink of a submodule in full, then a later commit as a delta. The native
// committed reader skips the gitlink, and the files of the host stay
// searchable. The submodule keeps its Git directory in its work tree, so the
// test needs no clone.
func TestDeltaCommitted_SubmoduleHostStaysSearchable(t *testing.T) {
	requireTools(t)

	dir := t.TempDir()
	initGitRepoNoRemoteAt(t, filepath.Join(dir, "mysub"), "sub.go", "package sub\n")
	initGitRepoNoRemoteAt(t, dir, "app.go", "package main\n// submodule_delta_marker\n")
	if entry := gitOutputIn(t, dir, "ls-tree", "HEAD", "mysub"); !strings.HasPrefix(entry, "160000 commit ") {
		t.Fatalf("the tree entry of the submodule is %q, want a gitlink", entry)
	}

	ctx := context.Background()
	paths, plan := planGitTestCorpus(t, dir)
	reindexGit(t, ctx, paths, plan)
	writeTrackedFile(t, dir, "added.go", "package main\n// submodule_delta_added\n")
	reindexGit(t, ctx, paths, plan)

	requireMatchedFiles(t, plan, "submodule_delta_marker", "app.go")
	requireMatchedFiles(t, plan, "submodule_delta_added", "added.go")
}
