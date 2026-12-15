package main

// Partial-loss regression matrix.
//
// When a corpus index directory loses some of its files, the next search must
// repair it. Each damage row checks the same contract:
//
//   - the search finds each live marker in exactly its source file;
//   - no tombstoned marker comes back;
//   - the first search repairs the damage; and
//   - two later searches do not change the repaired shard family.
//
// A document count is not enough. A stale .meta keeps the document count and
// serves content that exists nowhere in the tree. A byte flip keeps both the
// count and the size and hides a live document. Only a marker set proves
// what a user gets back.
//
// Isolation. Every in-process test here calls planGitTestCorpus or
// planFolderTestCorpus. These call setTestUserCache, which sets HOME,
// XDG_CACHE_HOME and an empty SEEK_CACHE_DIR with t.Setenv. The process-level
// test gives each CLI process its own SEEK_CACHE_DIR. So each test owns a
// private cache root. t.Setenv forbids t.Parallel, so rows never race for a
// corpus.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

// plMarker maps a unique search token to its repository-relative file.
type plMarker struct {
	token string
	file  string
}

// plCorpus is a delta-stacked committed family plus the marker ledger that
// describes what a correct answer looks like.
//
// Each committed delta adds a shard and updates .meta sidecars. So the fixture
// holds a real multi-shard family with tombstones.
type plCorpus struct {
	repoDir string
	plan    node

	live []plMarker // must be findable, exactly once, at their own path
	dead []plMarker // tombstoned; must never come back

	golden string // pristine copy of cacheDir, for per-row restore
	head   string // expected fixture HEAD
	status string // expected repoStatus: the fixture HEAD and a clean worktree
}

// buildPartialLossCorpus produces a committed family with multiple delta shards
// and two tombstones.
func buildPartialLossCorpus(t *testing.T) *plCorpus {
	t.Helper()
	requireTools(t)
	ctx := t.Context()

	repo := initGitRepo(t, "seed.go", "package main\n// PL_SEED\n")
	paths, plan := planGitTestCorpus(t, repo)
	c := &plCorpus{repoDir: repo, plan: plan}
	reindexGit(t, ctx, paths, plan)
	c.live = append(c.live, plMarker{"PL_SEED", "seed.go"})

	// The fixture commits ghost.go with one marker and later rewrites it with
	// another: the first marker becomes a tombstone, the second stays live.
	writeTrackedFile(t, repo, "ghost.go", "package main\n// PL_GHOST\n")
	reindexGit(t, ctx, paths, plan)

	// The fixture commits gone.go and later deletes it: its marker becomes a
	// tombstone.
	writeTrackedFile(t, repo, "gone.go", "package main\n// PL_GONE\n")
	reindexGit(t, ctx, paths, plan)

	// Add three files in separate committed generations.
	for i := range 3 {
		writeTrackedFile(t, repo, fmt.Sprintf("f%d.go", i),
			fmt.Sprintf("package main\n// PL_MARK_%d %s\n", i, strings.Repeat("x", i*7)))
		reindexGit(t, ctx, paths, plan)
		c.live = append(c.live, plMarker{fmt.Sprintf("PL_MARK_%d", i), fmt.Sprintf("f%d.go", i)})
	}

	writeTrackedFile(t, repo, "ghost.go", "package main\n// PL_ALIVE\n")
	reindexGit(t, ctx, paths, plan)
	c.live = append(c.live, plMarker{"PL_ALIVE", "ghost.go"})
	c.dead = append(c.dead, plMarker{"PL_GHOST", "ghost.go"})

	if err := os.Remove(filepath.Join(repo, "gone.go")); err != nil {
		t.Fatal(err)
	}
	gitRunIn(t, repo, "add", "-A")
	gitRunIn(t, repo, "commit", "-m", "remove gone.go")
	reindexGit(t, ctx, paths, plan)
	c.dead = append(c.dead, plMarker{"PL_GONE", "gone.go"})

	if got := committedShardCount(t, plan.indexDir); got < 4 {
		t.Fatalf("fixture must be multi-shard for partial loss to mean anything, got %d shards", got)
	}
	c.assertHealthy(t, "fixture baseline")

	c.golden = filepath.Join(t.TempDir(), "golden")
	plCopyTree(t, plan.cacheDir, c.golden)
	c.head = gitOutputIn(t, repo, "rev-parse", "HEAD")
	c.status = c.repoStatus(t)
	return c
}

// repoStatus returns the branch, the HEAD and the changed files of the
// repository, from one git command.
func (c *plCorpus) repoStatus(t *testing.T) string {
	t.Helper()
	return gitOutputIn(t, c.repoDir, "status", "--porcelain=v2", "--branch")
}

// assertRepoUntouched verifies that the repository is in the state of the
// fixture: the same HEAD and a clean worktree. restorePristine restores only
// the cache. Rows that change the repository must set changesRepo.
func (c *plCorpus) assertRepoUntouched(t *testing.T) {
	t.Helper()
	if got := c.repoStatus(t); got != c.status {
		t.Fatalf("the row changed the shared repository; mark it changesRepo. Status:\n%s\nwant:\n%s", got, c.status)
	}
}

// restoreRepo puts the HEAD and the worktree back in the state of the fixture
// after a row that changed them.
func (c *plCorpus) restoreRepo(t *testing.T) {
	t.Helper()
	gitRunIn(t, c.repoDir, "reset", "--hard", c.head)
	gitRunIn(t, c.repoDir, "clean", "-fd")
}

// restorePristine puts the corpus back in its post-build state so each row
// starts from the same family.
func (c *plCorpus) restorePristine(t *testing.T) {
	t.Helper()
	if err := os.RemoveAll(c.plan.cacheDir); err != nil {
		t.Fatalf("clear cache dir: %v", err)
	}
	plCopyTree(t, c.golden, c.plan.cacheDir)
}

// ---------------------------------------------------------------------------
// The assertion
// ---------------------------------------------------------------------------

// seekOnce runs the freshness check, any required rebuild, and the search.
func (c *plCorpus) seekOnce(ctx context.Context, token string) ([]string, error) {
	return runSeekInPlannedGitCorpus(ctx, token, c.plan)
}

// searchOnly reads the published family without another freshness check.
func (c *plCorpus) searchOnly(ctx context.Context, token string) ([]string, error) {
	matches, err := searchPlannedCorpusForTest(ctx, c.plan, token)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(matches))
	for _, m := range matches {
		names = append(names, m.FileName)
	}
	return names, nil
}

// assertHealthy runs one complete search, then checks all markers against the
// shard family that the search published.
func (c *plCorpus) assertHealthy(t *testing.T, label string) {
	t.Helper()
	ctx := t.Context()
	check := func(kind string, m plMarker, files []string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %s marker %s: search failed: %v", label, kind, m.token, err)
			return
		}
		if kind == "dead" {
			if len(files) != 0 {
				t.Errorf("%s: tombstoned marker %s resurrected in %v — content "+
					"that exists nowhere in the worktree or in HEAD is being served",
					label, m.token, files)
			}
			return
		}
		// The hit set must be the one file that carries the marker. A duplicate
		// document shows that tombstoning stopped at a shard gap.
		if got := plUnique(files); len(got) != 1 || got[0] != m.file {
			t.Errorf("%s: live marker %s: want exactly [%s], got %v (raw %v)",
				label, m.token, m.file, got, files)
		}
	}

	probe := c.live[0]
	files, err := c.seekOnce(ctx, probe.token)
	check("live", probe, files, err)
	for _, m := range c.live[1:] {
		got, sErr := c.searchOnly(ctx, m.token)
		check("live", m, got, sErr)
	}
	for _, m := range c.dead {
		got, sErr := c.searchOnly(ctx, m.token)
		check("dead", m, got, sErr)
	}
}

// assertConvergesAndIsStable checks that the first search repairs the family
// and that two later searches do not change it.
func (c *plCorpus) assertConvergesAndIsStable(t *testing.T) {
	t.Helper()
	c.assertHealthy(t, "run 1 (must converge in one search)")
	if t.Failed() {
		return
	}
	after1 := plFamilySnapshot(t, c.plan.indexDir)
	c.assertHealthy(t, "run 2")
	c.assertHealthy(t, "run 3")
	if after2 := plFamilySnapshot(t, c.plan.indexDir); after2 != after1 {
		t.Errorf("family kept changing after it converged (rebuild loop?):\n run1 %s\n run3 %s",
			after1, after2)
	}
}

// ---------------------------------------------------------------------------
// Topology helpers
// ---------------------------------------------------------------------------

func committedShardPaths(t *testing.T, indexDir string) []string {
	t.Helper()
	return plFamilyGlob(t, indexDir, "*.zoekt")
}

func committedMetaPaths(t *testing.T, indexDir string) []string {
	t.Helper()
	return plFamilyGlob(t, indexDir, "*.zoekt.meta")
}

// plFamilyGlob returns the files of indexDir that match pattern, sorted, with
// no file of the uncommitted family.
func plFamilyGlob(t *testing.T, indexDir, pattern string) []string {
	t.Helper()
	all, err := filepath.Glob(filepath.Join(indexDir, pattern))
	if err != nil {
		t.Fatalf("glob %s: %v", pattern, err)
	}
	out := make([]string, 0, len(all))
	for _, p := range all {
		if !isUncommittedShard(filepath.Base(p)) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// shardCarrying returns the committed shard whose bytes contain token. Zoekt
// owns the shard numbers, so rows name a shard by the marker that it holds:
// "the shard that holds PL_MARK_1", never "shard 4".
func shardCarrying(t *testing.T, indexDir, token string) string {
	t.Helper()
	for _, p := range committedShardPaths(t, indexDir) {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read shard %s: %v", p, err)
		}
		if bytes.Contains(b, []byte(token)) {
			return p
		}
	}
	t.Fatalf("no committed shard carries %q", token)
	return ""
}

// plFamilySnapshot gives the family as a sorted "name=size" list, so a test
// can show that the build no longer changes it after the repair.
func plFamilySnapshot(t *testing.T, indexDir string) string {
	t.Helper()
	var parts []string
	for _, p := range append(committedShardPaths(t, indexDir), committedMetaPaths(t, indexDir)...) {
		st, err := os.Stat(p)
		if err != nil {
			parts = append(parts, filepath.Base(p)+"=?")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%d", filepath.Base(p), st.Size()))
	}
	slices.Sort(parts)
	return strings.Join(parts, " ")
}

// plUnique returns the distinct values of in, sorted.
func plUnique(in []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(in)))
}

// plCopyTree copies the directory tree src to dst, which must not exist.
func plCopyTree(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		t.Fatalf("copy tree %s -> %s: %v", src, dst, err)
	}
}

func plRemove(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.Remove(p); err != nil {
			t.Fatalf("remove %s: %v", p, err)
		}
	}
}

// ---------------------------------------------------------------------------
// The matrix
// ---------------------------------------------------------------------------

// plRow is one damage mode.
type plRow struct {
	// name is the subtest name; keep it -run selectable.
	name string
	// changesRepo marks a row that changes the repository (a commit or an
	// untracked file). restorePristine puts back only the cache. So
	// restoreRepo puts the repository back after such a row.
	changesRepo bool
	// damage changes the corpus on disk between two searches, as an outside
	// process would.
	damage func(t *testing.T, c *plCorpus)
}

// partialLossRows returns the damage rows of
// TestPartialLoss_GitCommittedFamily.
func partialLossRows() []plRow {
	return []plRow{
		{
			name: "shard_zero_deleted",
			damage: func(t *testing.T, c *plCorpus) {
				plRemove(t, shardCarrying(t, c.plan.indexDir, "PL_SEED"))
			},
		},
		{
			name: "middle_shard_deleted",
			damage: func(t *testing.T, c *plCorpus) {
				plRemove(t, shardCarrying(t, c.plan.indexDir, "PL_MARK_0"))
			},
		},
		{
			name: "trailing_shard_deleted",
			damage: func(t *testing.T, c *plCorpus) {
				plRemove(t, shardCarrying(t, c.plan.indexDir, "PL_ALIVE"))
			},
		},
		{
			name: "all_but_shard_zero_deleted",
			damage: func(t *testing.T, c *plCorpus) {
				keep := shardCarrying(t, c.plan.indexDir, "PL_SEED")
				for _, p := range committedShardPaths(t, c.plan.indexDir) {
					if p != keep {
						plRemove(t, p)
					}
				}
			},
		},
		{
			name: "every_committed_shard_deleted",
			damage: func(t *testing.T, c *plCorpus) {
				plRemove(t, committedShardPaths(t, c.plan.indexDir)...)
			},
		},
		{
			name: "index_dir_removed",
			damage: func(t *testing.T, c *plCorpus) {
				if err := os.RemoveAll(c.plan.indexDir); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "index_dir_replaced_by_file",
			damage: func(t *testing.T, c *plCorpus) {
				if err := os.RemoveAll(c.plan.indexDir); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(c.plan.indexDir, []byte("not a directory\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "shard_truncated",
			damage: func(t *testing.T, c *plCorpus) {
				p := shardCarrying(t, c.plan.indexDir, "PL_MARK_1")
				st, err := os.Stat(p)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(p, st.Size()*6/10); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "shard_unreadable",
			damage: func(t *testing.T, c *plCorpus) {
				if err := os.Chmod(shardCarrying(t, c.plan.indexDir, "PL_MARK_1"), 0o000); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "shard_replaced_by_directory",
			damage: func(t *testing.T, c *plCorpus) {
				p := shardCarrying(t, c.plan.indexDir, "PL_MARK_1")
				plRemove(t, p)
				if err := os.MkdirAll(p, 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "shard_symlinked_to_devnull",
			damage: func(t *testing.T, c *plCorpus) {
				p := shardCarrying(t, c.plan.indexDir, "PL_MARK_1")
				plRemove(t, p)
				if err := os.Symlink(os.DevNull, p); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			// A shard replaced by a link to another shard can return only a
			// subset of the documents. The manifest must reject the
			// replacement.
			name: "shard_symlinked_to_sibling",
			damage: func(t *testing.T, c *plCorpus) {
				victim := shardCarrying(t, c.plan.indexDir, "PL_MARK_1")
				donor := shardCarrying(t, c.plan.indexDir, "PL_SEED")
				plRemove(t, victim)
				if err := os.Symlink(donor, victim); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "meta_sidecar_deleted",
			damage: func(t *testing.T, c *plCorpus) {
				// The tombstone for PL_GHOST lives in the .meta of the shard
				// that still carries the superseded document.
				plRemove(t, shardCarrying(t, c.plan.indexDir, "PL_GHOST")+".meta")
			},
		},
		{
			name: "every_meta_sidecar_deleted",
			damage: func(t *testing.T, c *plCorpus) {
				plRemove(t, committedMetaPaths(t, c.plan.indexDir)...)
			},
		},
		{
			name: "orphan_meta_shard_deleted",
			damage: func(t *testing.T, c *plCorpus) {
				plRemove(t, shardCarrying(t, c.plan.indexDir, "PL_MARK_1"))
			},
		},
		{
			name: "random_subset_deleted",
			damage: func(t *testing.T, c *plCorpus) {
				shards := committedShardPaths(t, c.plan.indexDir)
				for i, p := range shards {
					if i%2 == 0 {
						plRemove(t, p)
					}
				}
			},
		},
		{
			// Add a commit after a shard gap. The rebuild must not publish the
			// damaged family or return superseded content.
			name:        "gap_then_commit_serves_stale_content",
			changesRepo: true,
			damage: func(t *testing.T, c *plCorpus) {
				plRemove(t, shardCarrying(t, c.plan.indexDir, "PL_SEED"))
				// A commit that supersedes a live marker. After the rebuild
				// PL_MARK_2 must be gone and PL_SUPERSEDER must be the only
				// hit. The new content of f2.go does not hold the old token,
				// so a hit on the old token can only be stale content.
				writeTrackedFile(t, c.repoDir, "f2.go", "package main\n// PL_SUPERSEDER\n")
				c.dead = append(c.dead, plMarker{"PL_MARK_2", "f2.go"})
				for i := range c.live {
					if c.live[i].token == "PL_MARK_2" {
						c.live[i] = plMarker{"PL_SUPERSEDER", "f2.go"}
					}
				}
			},
		},
		{
			// An uncommitted shard must not make a missing committed family
			// look complete.
			name:        "committed_family_lost_with_dirty_file_present",
			changesRepo: true,
			damage: func(t *testing.T, c *plCorpus) {
				if err := os.WriteFile(filepath.Join(c.repoDir, "dirty.go"),
					[]byte("package main\n// PL_DIRTY\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if files, err := c.seekOnce(t.Context(), "PL_DIRTY"); err != nil || len(files) == 0 {
					t.Fatalf("dirty file must be indexed before the damage: %v %v", files, err)
				}
				c.live = append(c.live, plMarker{"PL_DIRTY", "dirty.go"})
				plRemove(t, committedShardPaths(t, c.plan.indexDir)...)
				plRemove(t, committedMetaPaths(t, c.plan.indexDir)...)
			},
		},
		{
			// A manifest must not keep a missing uncommitted family current.
			name:        "uncommitted_shard_lost_manifest_kept",
			changesRepo: true,
			damage: func(t *testing.T, c *plCorpus) {
				if err := os.WriteFile(filepath.Join(c.repoDir, "dirty.go"),
					[]byte("package main\n// PL_DIRTY\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if files, err := c.seekOnce(t.Context(), "PL_DIRTY"); err != nil || len(files) == 0 {
					t.Fatalf("dirty file must be indexed before the damage: %v %v", files, err)
				}
				c.live = append(c.live, plMarker{"PL_DIRTY", "dirty.go"})
				un, err := filepath.Glob(filepath.Join(c.plan.indexDir, repoUncommitted+"_v*"))
				if err != nil || len(un) == 0 {
					t.Fatalf("expected an uncommitted family: %v %v", un, err)
				}
				plRemove(t, un...)
			},
		},
		{
			// A delta family that lost its last shard must not stay current.
			// The first shard tombstones the edited file, so the rest of the
			// family hides that file with no warning.
			name:        "uncommitted_trailing_shard_deleted",
			changesRepo: true,
			damage: func(t *testing.T, c *plCorpus) {
				write := func(name, body string) {
					t.Helper()
					if err := os.WriteFile(filepath.Join(c.repoDir, name), []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				write("dirty_a.go", "package main\n// PL_UNC_A\n")
				write("dirty_b.go", "package main\n// PL_UNC_OLD\n")
				if files, err := c.seekOnce(t.Context(), "PL_UNC_A"); err != nil || len(files) == 0 {
					t.Fatalf("dirty files must be indexed before the edit: %v %v", files, err)
				}
				// A second edit makes a delta: a new shard with dirty_b.go and
				// a tombstone of dirty_b.go in the first shard.
				write("dirty_b.go", "package main\n// PL_UNC_NEW_EDIT\n")
				if files, err := c.seekOnce(t.Context(), "PL_UNC_NEW_EDIT"); err != nil || len(files) == 0 {
					t.Fatalf("the edit must be indexed before the damage: %v %v", files, err)
				}
				shards := repositoryShardFiles(c.plan.indexDir, repoUncommitted)
				if len(shards) < 2 {
					t.Fatalf("two edits must make a delta family, got %v", shards)
				}
				last := shards[len(shards)-1]
				if b, err := os.ReadFile(last); err != nil || !bytes.Contains(b, []byte("PL_UNC_NEW_EDIT")) {
					t.Fatalf("the last uncommitted shard must hold the edit (err %v)", err)
				}
				c.live = append(c.live, plMarker{"PL_UNC_A", "dirty_a.go"}, plMarker{"PL_UNC_NEW_EDIT", "dirty_b.go"})
				c.dead = append(c.dead, plMarker{"PL_UNC_OLD", "dirty_b.go"})
				plRemove(t, last)
			},
		},
		{
			// Keep the existing state-file recovery path covered.
			name: "sidecars_cleared_only",
			damage: func(t *testing.T, c *plCorpus) {
				_ = os.Remove(filepath.Join(c.plan.cacheDir, stateFile))
				_ = os.Remove(filepath.Join(c.plan.cacheDir, headFile))
			},
		},
		{
			name: "swapping_marker_present",
			damage: func(t *testing.T, c *plCorpus) {
				// Add the marker that makes recoverIncompleteSwap clear the
				// incomplete family before the rebuild.
				keep := shardCarrying(t, c.plan.indexDir, "PL_SEED")
				for _, p := range committedShardPaths(t, c.plan.indexDir) {
					if p != keep {
						plRemove(t, p)
					}
				}
				if err := os.WriteFile(filepath.Join(c.plan.cacheDir, swappingMarkerFile),
					[]byte(familyCommitted.label()), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "extra_out_of_range_shard",
			damage: func(t *testing.T, c *plCorpus) {
				donor := shardCarrying(t, c.plan.indexDir, "PL_SEED")
				b, err := os.ReadFile(donor)
				if err != nil {
					t.Fatal(err)
				}
				name := strings.Replace(filepath.Base(donor), ".00000.", ".00042.", 1)
				if err := os.WriteFile(filepath.Join(c.plan.indexDir, name), b, 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "state_and_head_garbage",
			damage: func(t *testing.T, c *plCorpus) {
				for _, f := range []string{stateFile, headFile} {
					if err := os.WriteFile(filepath.Join(c.plan.cacheDir, f),
						[]byte("\x00\x01garbage\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
	}
}

// plPrepareRow restores the shared cache for a row and gives the row its own
// marker lists. The returned function runs after the row. It puts back the
// repository that the row changes (changesRepo), then checks that the
// repository is in the state of the fixture.
func plPrepareRow(t *testing.T, shared *plCorpus, row plRow) (*plCorpus, func()) {
	t.Helper()
	local := *shared
	local.live = append([]plMarker(nil), shared.live...)
	local.dead = append([]plMarker(nil), shared.dead...)
	local.restorePristine(t)
	return &local, func() {
		if row.changesRepo {
			shared.restoreRepo(t)
		}
		shared.assertRepoUntouched(t)
	}
}

// TestPartialLoss_GitCommittedFamily is the matrix: one row per damage mode.
// Each row starts from the shared fixture: its pristine cache and its
// repository.
func TestPartialLoss_GitCommittedFamily(t *testing.T) {
	shared := buildPartialLossCorpus(t)

	for _, row := range partialLossRows() {
		t.Run(row.name, func(t *testing.T) {
			c, guard := plPrepareRow(t, shared, row)
			defer guard()
			row.damage(t, c)
			c.assertConvergesAndIsStable(t)
		})
	}
}

// ---------------------------------------------------------------------------
// Folder corpus parity
// ---------------------------------------------------------------------------

// TestPartialLoss_FolderFamily deletes the last shard of a folder family. A
// small shardMax gives the family several shards. The first refresh must
// repair the family: the search then finds each marker in exactly its file,
// also after a second refresh. Unlike the Git matrix, it checks one damage
// mode, no tombstone and no family snapshot.
func TestPartialLoss_FolderFamily(t *testing.T) {
	requireTools(t)
	ctx := t.Context()
	swapForTest(t, &shardMax, 4*1024)

	root := t.TempDir()
	var markers []plMarker
	for i := range 12 {
		name := fmt.Sprintf("n%02d.txt", i)
		token := fmt.Sprintf("PLF_MARK_%02d", i)
		body := "// " + token + "\n" + strings.Repeat("filler line for bulk\n", 60)
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		markers = append(markers, plMarker{token, name})
	}
	plan := planFolderTestCorpus(t, root)

	assertAll := func(label string) {
		t.Helper()
		// Run one refresh: after a damage, it must repair the family. Then
		// read the family that it published, exactly as the git matrix does.
		if st, err := ensureFolderCorpusFresh(ctx, plan); err != nil || st != corpusSearchable {
			t.Errorf("%s: folder refresh: st=%v err=%v", label, st, err)
			return
		}
		for _, m := range markers {
			files, err := searchPlannedCorpusForTest(ctx, plan, m.token)
			if err != nil {
				t.Errorf("%s: %s: search: %v", label, m.token, err)
				continue
			}
			names := make([]string, 0, len(files))
			for _, f := range files {
				names = append(names, f.FileName)
			}
			if got := plUnique(names); len(got) != 1 || got[0] != m.file {
				t.Errorf("%s: %s: want exactly [%s], got %v", label, m.token, m.file, got)
			}
		}
	}
	assertAll("baseline")

	shards, err := filepath.Glob(filepath.Join(plan.indexDir, "*.zoekt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(shards) < 2 {
		t.Fatalf("fixture must be multi-shard, got %d (shardMax swap failed?)", len(shards))
	}
	slices.Sort(shards)
	plRemove(t, shards[len(shards)-1])
	assertAll("run 1 (must converge in one search)")
	assertAll("run 2")
}

// ---------------------------------------------------------------------------
// Documented limit
// ---------------------------------------------------------------------------

// TestPartialLoss_ContentCorruptionIsNotDetected records one damage mode that
// the manifest does not detect: a flipped byte inside the content of a shard,
// with the header intact. Size, document count, and shard membership stay the
// same, so the publish manifest cannot find it. Only content hashes could
// detect this case.
//
// This test records the current limit. If Seek adds content hashes, move this
// case into partialLossRows. The manifest checks each shard alone, so one
// commit and one shard show the limit.
func TestPartialLoss_ContentCorruptionIsNotDetected(t *testing.T) {
	requireTools(t)
	ctx := t.Context()
	const token = "PL_MARK_1"
	repo := initGitRepo(t, "f1.go", "package main\n// "+token+"\n")
	paths, plan := planGitTestCorpus(t, repo)
	reindexGit(t, ctx, paths, plan)
	c := &plCorpus{repoDir: repo, plan: plan}

	shard := shardCarrying(t, c.plan.indexDir, token)
	before, err := os.Stat(shard)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(shard)
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(raw, []byte(token))
	if at < 0 {
		t.Fatalf("marker %q not present verbatim in %s", token, shard)
	}
	raw[at+5] = 'Z' // PL_MA|R|K_1 -> PL_MAZK_1, one byte, same length
	if err := os.WriteFile(shard, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(shard)
	if err != nil {
		t.Fatal(err)
	}
	if before.Size() != after.Size() {
		t.Fatalf("the flip must preserve size, %d -> %d", before.Size(), after.Size())
	}

	files, err := c.seekOnce(ctx, token)
	if err != nil {
		t.Fatalf("search after byte flip: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("behavior changed: the flipped marker is findable again (%v). "+
			"If per-shard content hashes landed, move this row into "+
			"partialLossRows and delete this test.", files)
	}
	// Documented limit: a live document disappeared with exit 0 and no
	// warning, stable across searches.
	if files, err := c.seekOnce(ctx, token); err != nil || len(files) != 0 {
		t.Fatalf("behavior changed on the second search: files=%v err=%v", files, err)
	}
}

// ---------------------------------------------------------------------------
// Process level: the router contract
// ---------------------------------------------------------------------------

// plSoleCorpusIndexDir finds the one populated corpus under an isolated cache
// root. Only the process-level test uses it, because that test cannot share
// the in-process corpus plan.
func plSoleCorpusIndexDir(t *testing.T, cacheRoot string) string {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(cacheRoot, corporaDir, "*", "index"))
	if err != nil {
		t.Fatal(err)
	}
	var populated []string
	for _, dir := range entries {
		if s, _ := filepath.Glob(filepath.Join(dir, "*.zoekt")); len(s) > 0 {
			populated = append(populated, dir)
		}
	}
	if len(populated) != 1 {
		t.Fatalf("want exactly one populated corpus under %s, got %v", cacheRoot, populated)
	}
	return populated[0]
}

// TestPartialLoss_RouterContractOnRealProcess checks the process-level result
// after a shard loss. It wants exit 0, the restored match on stdout, no
// repair notice on stdout, and the same result on the next run. Each search is
// lexical only: the vectors could print the file while its text is lost.
//
// Searches in this process build the family. Then runCLIProcessWithCache
// starts the test binary as the CLI with the same isolated SEEK_CACHE_DIR.
// This lets the test check the exit code and output streams.
//
// The CLI also calls runOpportunisticGC after the search. The isolated cache
// and .last-gc throttle keep that call inside the test fixture.
func TestPartialLoss_RouterContractOnRealProcess(t *testing.T) {
	requireTools(t)
	cacheDir := t.TempDir()
	repo := initGitRepo(t, "app.go", "package main\n// PL_CLI_BASE\n")

	t.Setenv("SEEK_CACHE_DIR", cacheDir)
	if _, err := seek(t, "--lexical-only", "PL_CLI_BASE", repo); err != nil {
		t.Fatalf("cold run: %v", err)
	}
	// Two commits, each published by its own search, so the family stacks.
	for i := range 2 {
		writeTrackedFile(t, repo, fmt.Sprintf("c%d.go", i), "package main\n// PL_CLI_STACK\n")
		if _, err := seek(t, "--lexical-only", "PL_CLI_STACK", repo); err != nil {
			t.Fatalf("stack run %d: %v", i, err)
		}
	}

	indexDir := plSoleCorpusIndexDir(t, cacheDir)
	shards := committedShardPaths(t, indexDir)
	if len(shards) < 3 {
		t.Fatalf("fixture must be multi-shard, got %d", len(shards))
	}
	plRemove(t, shards[1:]...) // keep only the base shard

	for _, run := range []string{"run 1 (must converge)", "run 2 (must stay converged)"} {
		r := runCLIProcessWithCache(t, cacheDir, repo, []string{"--lexical-only", "PL_CLI_STACK"}, nil)
		if r.code != 0 {
			t.Fatalf("%s: content that exists in the worktree returned exit %d "+
				"with stderr %q — the router reads this as \"this code does not "+
				"exist\"", run, r.code, r.stderr)
		}
		if !strings.Contains(r.stdout, "PL_CLI_STACK") {
			t.Fatalf("%s: stdout must carry the restored match, got %q", run, r.stdout)
		}
		if strings.Contains(r.stdout, "Index damage detected") {
			t.Fatalf("%s: the repair notice must never reach stdout — the router "+
				"pipes it, stdout=%q", run, r.stdout)
		}
	}
}
