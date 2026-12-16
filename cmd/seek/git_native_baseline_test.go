package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"
	"github.com/sourcegraph/zoekt/query"
)

// zoektIndexedPaths returns the sorted paths of the documents in the shards of
// indexDir.
func zoektIndexedPaths(t testing.TB, indexDir string) []string {
	t.Helper()
	// An empty repository writes no shard, so it indexes no path.
	shards, err := familyShardNames(indexDir)
	if err != nil {
		t.Fatalf("list Zoekt shards: %v", err)
	}
	if len(shards) == 0 {
		return nil
	}
	searchers, err := loadShardPaths(shards)
	if err != nil {
		t.Fatalf("load Zoekt shards: %v", err)
	}
	defer func() {
		for _, searcher := range searchers {
			searcher.Close()
		}
	}()
	seen := make(map[string]struct{})
	for _, searcher := range searchers {
		result, err := searcher.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{})
		if err != nil {
			t.Fatalf("list indexed paths: %v", err)
		}
		for _, match := range result.Files {
			seen[match.FileName] = struct{}{}
		}
	}
	paths := make([]string, 0, len(seen))
	for path := range seen {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

// zoektRepositoryMetadata returns the first committed repository record in
// indexDir.
func zoektRepositoryMetadata(t testing.TB, indexDir string) *zoekt.Repository {
	t.Helper()
	return zoektCommittedRepositoryMetadata(t, indexDir)[0]
}

// zoektCommittedRepositoryMetadata returns the live repository records of the
// committed shards in indexDir, in shard name order. It fails the test when
// there is none.
func zoektCommittedRepositoryMetadata(t testing.TB, indexDir string) []*zoekt.Repository {
	t.Helper()
	shards, err := filepath.Glob(filepath.Join(indexDir, "*.zoekt"))
	if err != nil {
		t.Fatalf("list Zoekt shards: %v", err)
	}
	sort.Strings(shards)
	var committed []*zoekt.Repository
	for _, shard := range shards {
		repositories, _, err := index.ReadMetadataPathAlive(shard)
		if err != nil {
			t.Fatalf("read metadata from %s: %v", shard, err)
		}
		for _, repository := range repositories {
			if repository.Name != repoUncommitted {
				committed = append(committed, repository)
			}
		}
	}
	if len(committed) == 0 {
		t.Fatal("no committed repository metadata")
	}
	return committed
}

// requireCompleteNativeIndex builds a native full index of the HEAD of repoDir
// and checks that it holds exactly the paths in want.
func requireCompleteNativeIndex(t *testing.T, repoDir string, want []string) {
	t.Helper()
	indexDir := t.TempDir()
	snapshot := captureHeadForTest(t, repoDir)
	if _, err := indexNativeGitFull(t.Context(), repoDir, indexDir, snapshot, 1, new([]missingBlob)); err != nil {
		t.Fatalf("native committed index: %v", err)
	}
	got := zoektIndexedPaths(t, indexDir)
	if !slices.Equal(got, want) {
		t.Fatalf("native index paths=%v, want %v", got, want)
	}
}

// TestNativeGitFullIndexesFixtureInventory builds a full index of four
// commits: no file, 3 files, 40 files with loose objects, and the same files in
// a pack. Each index holds every file. Each subtest adds its files to one
// repository.
func TestNativeGitFullIndexesFixtureInventory(t *testing.T) {
	requireTools(t)
	repoDir := initEmptyGitRepo(t)
	for _, tc := range []struct {
		name  string
		files int
		pack  bool
	}{
		{name: "empty"},
		{name: "small", files: 3},
		{name: "loose", files: 40},
		{name: "packed", files: 40, pack: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := make([]string, 0, tc.files)
			for i := range tc.files {
				name := fmt.Sprintf("file-%03d.txt", i)
				want = append(want, name)
				if err := os.WriteFile(filepath.Join(repoDir, name), []byte("inventory\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			gitRunIn(t, repoDir, "add", ".")
			gitRunIn(t, repoDir, "commit", "--allow-empty", "-m", tc.name)
			if tc.pack {
				gitRunIn(t, repoDir, "repack", "-a", "-d")
			}
			requireCompleteNativeIndex(t, repoDir, want)
		})
	}
}

// moveObjectToLoosePrefixedPack stores one object in a valid Git pack whose
// name does not start with "pack-", then removes its loose copy. Git reads
// every *.idx pack, so a reader that reads only pack-* packs misses the object.
func moveObjectToLoosePrefixedPack(t *testing.T, repoDir, oid string) {
	t.Helper()
	prefix := filepath.Join(repoDir, ".git", "objects", "pack", "loose-native-fixture")
	cmd := exec.Command("git", "pack-objects", prefix)
	cmd.Dir = repoDir
	cmd.Stdin = strings.NewReader(oid + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("create loose-prefixed pack: %v\n%s", err, out)
	}
	packID := strings.TrimSpace(string(out))
	if packID == "" {
		t.Fatal("git pack-objects returned no pack ID")
	}
	if _, err := os.Stat(prefix + "-" + packID + ".pack"); err != nil {
		t.Fatalf("loose-prefixed pack missing: %v", err)
	}
	loose := filepath.Join(repoDir, ".git", "objects", oid[:2], oid[2:])
	if err := os.Remove(loose); err != nil {
		t.Fatalf("remove loose object %s: %v", oid, err)
	}
	gitRunIn(t, repoDir, "cat-file", "-e", oid)
}

func TestNativeGitIndexer_LoosePrefixedPackIsComplete(t *testing.T) {
	requireTools(t)
	repoDir := initEmptyGitRepo(t)
	for name, content := range map[string]string{
		"a.go":          "package a\n// NATIVE_BASE_A\n",
		"hidden/one.go": "package hidden\n// NATIVE_HIDDEN_ONE\n",
		"hidden/two.go": "package hidden\n// NATIVE_HIDDEN_TWO\n",
		"z.go":          "package z\n// NATIVE_BASE_Z\n",
	} {
		path := filepath.Join(repoDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRunIn(t, repoDir, "add", ".")
	gitRunIn(t, repoDir, "commit", "-m", "loose-prefixed fixture")

	hiddenTree := gitOutputIn(t, repoDir, "rev-parse", "HEAD:hidden")
	moveObjectToLoosePrefixedPack(t, repoDir, hiddenTree)
	want := []string{"a.go", "hidden/one.go", "hidden/two.go", "z.go"}
	requireCompleteNativeIndex(t, repoDir, want)
}

func TestNativeGitIndexer_AlternatesIsComplete(t *testing.T) {
	requireTools(t)
	source := initEmptyGitRepoNoRemote(t)
	for name, content := range map[string]string{
		"shared/one.go": "package shared\n// NATIVE_ALT_ONE\n",
		"shared/two.go": "package shared\n// NATIVE_ALT_TWO\n",
	} {
		path := filepath.Join(source, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRunIn(t, source, "add", ".")
	gitRunIn(t, source, "commit", "-m", "alternate source")

	clone := filepath.Join(t.TempDir(), "clone")
	gitRunIn(t, filepath.Dir(clone), "clone", "--shared", source, clone)
	alternatesPath := filepath.Join(clone, ".git", "objects", "info", "alternates")
	alternates, err := os.ReadFile(alternatesPath)
	if err != nil {
		t.Fatalf("read shared-clone alternates: %v", err)
	}
	if strings.TrimSpace(string(alternates)) == "" {
		t.Fatal("shared clone has an empty alternates file")
	}
	sharedBlob := gitOutputIn(t, clone, "rev-parse", "HEAD:shared/one.go")
	localSharedBlob := filepath.Join(clone, ".git", "objects", sharedBlob[:2], sharedBlob[2:])
	if _, err := os.Stat(localSharedBlob); err == nil {
		t.Fatalf("shared blob %s exists in the clone object store", sharedBlob)
	} else if !os.IsNotExist(err) {
		t.Fatalf("inspect local shared blob: %v", err)
	}
	localPacks, err := filepath.Glob(filepath.Join(clone, ".git", "objects", "pack", "*.idx"))
	if err != nil {
		t.Fatalf("inspect local clone packs: %v", err)
	}
	if len(localPacks) != 0 {
		t.Fatalf("shared clone has local packs, so object ownership is unclear: %v", localPacks)
	}
	gitRunIn(t, clone, "config", "user.email", "test@test.com")
	gitRunIn(t, clone, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(clone, "a.go"), []byte("package a\n// NATIVE_ALT_LOCAL\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRunIn(t, clone, "add", "a.go")
	gitRunIn(t, clone, "commit", "-m", "local commit over alternate")

	want := []string{"a.go", "shared/one.go", "shared/two.go"}
	requireCompleteNativeIndex(t, clone, want)
}

// TestNativeGitIndexer_VisibleContract checks what a native full build
// writes. Each committed file has a document: also a binary, an empty, an
// oversize and a symlink file, and a file that .sourcegraph/ignore names. A
// gitlink has none. The one repository record has the Seek name and source,
// one HEAD branch, and none of the zoekt.* config values.
func TestNativeGitIndexer_VisibleContract(t *testing.T) {
	swapForTest(t, &documentContentLimit, testDocumentContentLimit)
	requireTools(t)
	repoDir := initEmptyGitRepo(t)

	files := map[string][]byte{
		".sourcegraph/ignore": []byte("ignored.go\n"),
		"binary.bin":          {0, 1, 2, 0, 3},
		"empty.txt":           nil,
		"ignored.go":          []byte("package ignored\n// NATIVE_IGNORED\n"),
		"regular.go":          []byte("package regular\n// NATIVE_VISIBLE\n"),
		"script.sh":           []byte("#!/bin/sh\necho NATIVE_EXECUTABLE\n"),
	}
	for name, content := range files {
		path := filepath.Join(repoDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(repoDir, "script.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("regular.go", filepath.Join(repoDir, "link.go")); err != nil {
		t.Fatal(err)
	}
	oversize := filepath.Join(repoDir, "oversize.dat")
	if err := os.WriteFile(oversize, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(oversize, int64(testDocumentContentLimit)+1); err != nil {
		t.Fatal(err)
	}

	gitRunIn(t, repoDir, "add", ".")
	gitRunIn(t, repoDir, "commit", "-m", "golden files")
	gitlinkOID := gitOutputIn(t, repoDir, "rev-parse", "HEAD")
	gitRunIn(t, repoDir, "update-index", "--add", "--cacheinfo", "160000,"+gitlinkOID+",submodule")
	gitRunIn(t, repoDir, "commit", "-m", "golden gitlink")
	// Seek reads no zoekt.* config: the shards get none of these values.
	gitRunIn(t, repoDir, "config", "zoekt.name", "native-golden")
	gitRunIn(t, repoDir, "config", "zoekt.web-url", "https://example.test/native-golden")
	gitRunIn(t, repoDir, "config", "zoekt.repoid", "42")
	gitRunIn(t, repoDir, "config", "zoekt.tenantID", "7")

	indexDir := t.TempDir()
	snapshot := captureHeadForTest(t, repoDir)
	if _, err := indexNativeGitFull(t.Context(), repoDir, indexDir, snapshot, 1, new([]missingBlob)); err != nil {
		t.Fatalf("native committed index: %v", err)
	}
	wantPaths := []string{
		".sourcegraph/ignore",
		"binary.bin",
		"empty.txt",
		"ignored.go",
		"link.go",
		"oversize.dat",
		"regular.go",
		"script.sh",
	}
	if got := zoektIndexedPaths(t, indexDir); !slices.Equal(got, wantPaths) {
		t.Fatalf("indexed paths=%v, want %v", got, wantPaths)
	}

	head := gitOutputIn(t, repoDir, "rev-parse", "HEAD")
	repository := zoektRepositoryMetadata(t, indexDir)
	if repository.Name != fallbackGitRepositoryName(repoDir) || repository.Source != repoDir {
		t.Fatalf("repository identity name=%q source=%q", repository.Name, repository.Source)
	}
	if repository.URL != "" {
		t.Fatalf("repository URL=%q", repository.URL)
	}
	if repository.ID != 0 || repository.TenantID != 0 || repository.Rank != 0 {
		t.Fatalf("repository numeric metadata ID=%d TenantID=%d Rank=%d", repository.ID, repository.TenantID, repository.Rank)
	}
	if repository.CommitURLTemplate != "" || repository.FileURLTemplate != "" || repository.LineFragmentTemplate != "" {
		t.Fatalf("provider-neutral repository has URL templates: %+v", repository)
	}
	if len(repository.Branches) != 1 || repository.Branches[0].Name != "HEAD" || repository.Branches[0].Version != head {
		t.Fatalf("repository branches=%v, want HEAD@%s", repository.Branches, head)
	}
	if repository.RawConfig != nil {
		t.Fatalf("raw config=%v", repository.RawConfig)
	}
	if repository.IndexOptions == "" || !repository.HasSymbols {
		t.Fatalf("repository index options=%q has symbols=%t", repository.IndexOptions, repository.HasSymbols)
	}

	q, err := parseSearchQuery("branch:HEAD NATIVE_VISIBLE")
	if err != nil {
		t.Fatalf("parse branch query: %v", err)
	}
	matches, err := executeParsedShardSearchForTest(context.Background(), indexDir, q, defaultSearchConfig())
	if err != nil {
		t.Fatalf("branch search: %v", err)
	}
	if len(matches) != 1 || matches[0].FileName != "regular.go" || !slices.Equal(matches[0].Branches, []string{"HEAD"}) {
		t.Fatalf("branch matches=%v", matches)
	}
}
