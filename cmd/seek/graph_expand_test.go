package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// graphSearch runs a search and returns each fixture path that a match line
// names (see graphFixture.graphFile), with the tags of its file header. A path
// found twice fails the test. printedResults drops the text before the first
// header, so output that does not start with a header also fails the test.
func graphSearch(t *testing.T, marker string, operands ...string) map[string]string {
	t.Helper()
	out, err := seek(t, slices.Concat([]string{"--lexical-only", marker}, operands)...)
	if err != nil {
		t.Fatalf("run %q: %v\n%s", operands, err, out)
	}
	if out != "" && !strings.HasPrefix(out, "## ") {
		t.Fatalf("run %q: the output does not start with a result header:\n%s", operands, out)
	}
	hits := make(map[string]string)
	pattern := regexp.MustCompile(regexp.QuoteMeta(marker) + ` (\S+)`)
	for _, result := range printedResults(out) {
		for _, line := range result.body {
			for _, match := range pattern.FindAllStringSubmatch(line, -1) {
				if _, dup := hits[match[1]]; dup {
					t.Fatalf("%s found twice:\n%s", match[1], out)
				}
				hits[match[1]] = result.tags
			}
		}
	}
	return hits
}

// TestGraphExpandDotFromEveryFolder searches "." from the root and from each
// folder of the graph that edgeGraph builds. The search from the root finds
// each file of each edge kind once, with its corpus tag. The files of a
// Git-ignored folder, which holds a repository, and the files behind a symlink
// stay absent. A search from a folder finds every file below that folder. Only
// a search from inside a Git-ignored folder, or with that folder as the
// operand, finds the files below it.
func TestGraphExpandDotFromEveryFolder(t *testing.T) {
	requireTools(t)
	const marker = "zqgraphdotmarker"
	f := newGraphFixture(t)
	tags := f.edgeGraph(marker)
	setTestUserCache(t)
	t.Run("root", func(t *testing.T) {
		t.Chdir(f.root)
		if got := graphSearch(t, marker, "."); !maps.Equal(got, tags) {
			t.Fatalf("found %v\nwant %v", got, tags)
		}
	})

	ignored := []string{"repoA/ignored/loose.txt", "repoA/ignored/repoE/m.txt"}
	t.Run("operand repoA/ignored", func(t *testing.T) {
		if got := slices.Sorted(maps.Keys(graphSearch(t, marker, f.path("repoA/ignored")))); !slices.Equal(got, ignored) {
			t.Fatalf("found %q, want %q", got, ignored)
		}
	})

	all := slices.AppendSeq(slices.Clone(ignored), maps.Keys(tags))
	for _, dir := range []string{
		".config", ".ssh", "folder1", "folder1/folder2", "folder1/folder2/repoC", "folder1/wt",
		"repoA", "repoA/sub", "repoA/sub/folder", "repoA/sub/folder/repoD",
		"repoA/repoB", "repoA/repoB/deep", "repoA/ignored", "repoA/ignored/repoE",
	} {
		t.Run(dir, func(t *testing.T) {
			var want []string
			for _, rel := range all {
				inIgnored := strings.HasPrefix(rel, "repoA/ignored/")
				if strings.HasPrefix(rel, dir+"/") && (!inIgnored || strings.HasPrefix(dir+"/", "repoA/ignored/")) {
					want = append(want, rel)
				}
			}
			slices.Sort(want)
			t.Chdir(f.path(dir))
			got := slices.Sorted(maps.Keys(graphSearch(t, marker, ".")))
			if !slices.Equal(got, want) {
				t.Fatalf("found %q, want %q", got, want)
			}
		})
	}
}

// TestGraphParentStateStableWhenChildChanges changes a submodule and an
// untracked nested repository. The children are their own nodes, so the parent
// state does not change, and Seek does not rebuild the parent. The submodule
// holds an untracked file from the start. That file does not stop the search of
// the parent, and the search finds it in the submodule.
func TestGraphParentStateStableWhenChildChanges(t *testing.T) {
	requireTools(t)
	const marker = "zqgraphchildmarker"
	f := newGraphFixture(t)
	child := f.graphRepo("source", "c.txt", marker)
	parent := f.graphRepo("parent", "p.txt", marker)
	addTestSubmodule(t, parent, child, "sub")
	f.graphFile("parent/sub/dirty.txt", marker)
	nested := f.graphRepo("parent/nested", "n.txt", marker)
	setTestUserCache(t)

	first := slices.Sorted(maps.Keys(graphSearch(t, marker, parent)))
	if want := []string{"parent/nested/n.txt", "parent/p.txt", "parent/sub/dirty.txt", "source/c.txt"}; !slices.Equal(first, want) {
		t.Fatalf("found %q, want %q", first, want)
	}
	plan, err := planGitCorpus(gitPaths{RepoDir: parent, CommonDir: filepath.Join(parent, ".git")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := readStateFile(plan.cacheDir)
	if before == "" {
		t.Fatal("parent has no state after the first search")
	}

	sub := filepath.Join(parent, "sub")
	f.graphFile("parent/sub/c2.txt", marker)
	gitRunIn(t, sub, "add", "c2.txt")
	gitRunIn(t, sub, "commit", "-m", "child change")
	f.graphFile("parent/nested/n2.txt", marker)
	gitRunIn(t, nested, "add", "n2.txt")
	gitRunIn(t, nested, "commit", "-m", "nested change")

	got := graphSearch(t, marker, parent)
	for _, rel := range []string{"parent/sub/c2.txt", "parent/nested/n2.txt"} {
		if _, ok := got[rel]; !ok {
			t.Fatalf("child change %s not found: %v", rel, got)
		}
	}
	if after := readStateFile(plan.cacheDir); after != before {
		t.Fatalf("parent state changed when only its children changed:\nbefore %q\nafter  %q", before, after)
	}
}

// TestGraphBareRepoRunsNoGit puts a bare repository below a folder root. Its
// files are Git internals: the search finds none, and no Git process runs in
// it.
func TestGraphBareRepoRunsNoGit(t *testing.T) {
	requireTools(t)
	const marker = "zqgraphbaremarker"
	f := newGraphFixture(t)
	f.graphFile("folder/loose.txt", marker)
	bare := f.path("folder/bare.git")
	gitRunIn(t, f.root, "init", "--bare", "-q", bare)
	writeFixtureFile(t, filepath.Join(bare, "description"), marker+" folder/bare.git/description\n")

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	cwdLog := filepath.Join(t.TempDir(), "git-cwd.log")
	shim := t.TempDir()
	writeExecutable(t, filepath.Join(shim, "git"),
		"#!/bin/sh\npwd >> '"+cwdLog+"'\nexec '"+realGit+"' \"$@\"\n")
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	setTestUserCache(t)

	// A folder that only looks like a bare repository is content.
	f.graphFile("folder/fake/HEAD", marker)
	for _, dir := range []string{"objects", "refs"} {
		f.graphFile("folder/fake/"+dir+"/note.txt", marker)
	}

	got := slices.Sorted(maps.Keys(graphSearch(t, marker, f.path("folder"))))
	if want := []string{"folder/fake/HEAD", "folder/fake/objects/note.txt", "folder/fake/refs/note.txt", "folder/loose.txt"}; !slices.Equal(got, want) {
		t.Fatalf("found %q, want %q", got, want)
	}
	data, err := os.ReadFile(cwdLog)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for dir := range strings.Lines(string(data)) {
		if pathWithin(resolvedPath(t, bare), resolvedPath(t, strings.TrimSpace(dir))) {
			t.Fatalf("Git ran in the bare repository: %s", data)
		}
	}
}

// TestGraphAmbiguousBoundaryAsksGit covers `.git` entries that the file-system
// check cannot confirm: Git decides, and each repository is its own node. One
// fixture holds every layout. The folder "work" holds the work trees that own
// their Git directory. The folder "dl" holds `.git` entries that name the Git
// directory of another work tree.
func TestGraphAmbiguousBoundaryAsksGit(t *testing.T) {
	requireTools(t)
	const marker = "zqgraphambiguousmarker"
	f := newGraphFixture(t)
	source := f.graphRepo("source", "c.txt", marker)

	// separate makes a repository at rel with its Git directory at gitDir. The
	// search must find the committed file name and hide the ignored ign.txt.
	separate := func(rel, gitDir, name string) string {
		t.Helper()
		repo := f.path(rel)
		if err := os.MkdirAll(filepath.Dir(gitDir), 0o755); err != nil {
			t.Fatal(err)
		}
		gitRunIn(t, f.root, "init", "-q", "--separate-git-dir", gitDir, repo)
		f.graphFile(rel+"/"+name, marker)
		writeFixtureFile(t, filepath.Join(repo, ".gitignore"), "ign.txt\n")
		gitRunIn(t, repo, "add", name, ".gitignore")
		gitRunIn(t, repo, "commit", "-q", "-m", "content")
		f.graphFile(rel+"/ign.txt", marker)
		return repo
	}
	// symlinked is separate with a `.git` symlink in place of the `.git` file.
	symlinked := func(rel, gitDir, name string) string {
		t.Helper()
		repo := separate(rel, gitDir, name)
		if err := os.Remove(filepath.Join(repo, ".git")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(gitDir, filepath.Join(repo, ".git")); err != nil {
			t.Fatal(err)
		}
		return repo
	}

	parent := f.graphRepo("work/parent", "p.txt", marker)
	addTestSubmodule(t, parent, source, "sub")
	worktree := f.path("work/wt")
	gitRunIn(t, parent, "worktree", "add", "-q", "-b", "wt", worktree)
	gitRunIn(t, worktree, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "-q")
	separate("work/parent/nested", f.path("meta/nested.git"), "n.txt")
	addTestSubmodule(t, separate("work/sep", f.path("meta/sep.git"), "s.txt"), source, "sub")
	// A store of Git directories, or a Git directory inside the work tree, is
	// no other work tree.
	symlinked("work/stored", f.path("store/repo/.git"), "r.txt")
	symlinked("work/inside", f.path("work/inside/meta/.git"), "r.txt")
	linked := symlinked("work/mid/symgit", f.path("store/x.git"), "inner.txt")
	// A case-insensitive file system maps ".GIT" to the Git directory, so Git
	// hides the ignored file. On a case-sensitive file system, ".GIT" is no
	// Git entry: the folder walk shows each file.
	writeFixtureFile(t, f.path("work/upper/.gitignore"), "ign.txt\n")
	upper := f.graphRepo("work/upper", "u.txt", marker)
	if err := os.Rename(filepath.Join(upper, ".git"), filepath.Join(upper, ".GIT")); err != nil {
		t.Fatal(err)
	}
	f.graphFile("work/upper/ign.txt", marker)
	setTestUserCache(t)

	// found returns the path below the fixture root of each printed file.
	found := func(t *testing.T, operand string) []string {
		t.Helper()
		out, err := seek(t, "--lexical-only", marker, operand)
		if err != nil {
			t.Fatalf("run %q: %v\n%s", operand, err, out)
		}
		paths := printedFiles(out)
		for i, path := range paths {
			rel, err := filepath.Rel(f.root, path)
			if err != nil {
				t.Fatal(err)
			}
			paths[i] = filepath.ToSlash(rel)
		}
		return paths
	}

	t.Run("own Git directory", func(t *testing.T) {
		want := []string{
			"work/inside/r.txt",
			"work/mid/symgit/inner.txt",
			"work/parent/nested/n.txt",
			"work/parent/p.txt",
			"work/parent/sub/c.txt",
			"work/sep/s.txt",
			"work/sep/sub/c.txt",
			"work/stored/r.txt",
			"work/upper/u.txt",
			"work/wt/p.txt",
			"work/wt/sub/c.txt",
		}
		if _, err := os.Stat(filepath.Join(upper, ".git")); err != nil {
			want = append(want, "work/upper/ign.txt")
			slices.Sort(want)
		}
		if got := found(t, f.path("work")); !slices.Equal(got, want) {
			t.Fatalf("found %q\nwant %q", got, want)
		}
		// The repository as the operand, and from the folder above it.
		for _, operand := range []string{linked, filepath.Dir(linked)} {
			if got := found(t, operand); !slices.Equal(got, []string{"work/mid/symgit/inner.txt"}) {
				t.Fatalf("operand %s: found %q, want the file of the repository", operand, got)
			}
		}
	})

	// On a case-sensitive file system, the parent typed in another case
	// names no file.
	t.Run("nested repository below a parent typed in another case", func(t *testing.T) {
		typed := f.path("work/PARENT")
		if _, err := os.Stat(typed); err != nil {
			requireMissingOperand(t, typed)
			return
		}
		got := slices.Sorted(maps.Keys(graphSearch(t, marker, typed)))
		if want := []string{"source/c.txt", "work/parent/nested/n.txt", "work/parent/p.txt"}; !slices.Equal(got, want) {
			t.Fatalf("found %q, want %q", got, want)
		}
	})

	// Each repository below "dl" fails, with one warning that gives the cause.
	// Its files, and those of the other repository, stay absent. The folder
	// "dl" itself does not fail.
	t.Run("Git directory of another work tree", func(t *testing.T) {
		// A skip-worktree file is clean for Git in any work tree, so a search
		// that accepted a pointer would show its committed content below "dl".
		gitRunIn(t, parent, "update-index", "--skip-worktree", "p.txt")
		parentGit := filepath.Join(parent, ".git")
		indexBefore, err := os.ReadFile(filepath.Join(parentGit, "index"))
		if err != nil {
			t.Fatal(err)
		}
		pointer := func(target string) func(gitFile string) {
			return func(gitFile string) { writeFixtureFile(t, gitFile, "gitdir: "+target+"\n") }
		}
		symlink := func(target, link string) {
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
		}
		const foreign = "%s points to the Git directory of "
		forms := []struct {
			name  string
			cause string // a format for the path of the `.git` entry
			point func(gitFile string)
		}{
			{"file", foreign, pointer(parentGit)},
			{"file-through-symlink", foreign, pointer("../alias")},
			{"symlink", foreign, func(gitFile string) { symlink(parentGit, gitFile) }},
			{"worktree-admin", foreign, pointer(filepath.Join(parentGit, "worktrees", "wt"))},
			{"commondir", foreign, func(gitFile string) {
				// Objects and refs from another repository.
				writeGitTriadAt(t, gitFile)
				writeFixtureFile(t, filepath.Join(gitFile, "commondir"), parentGit+"\n")
			}},
			{"submodule", "git does not use %s", pointer(filepath.Join(parentGit, "modules", "sub"))},
		}
		f.graphFile("dl/loose.txt", marker)
		symlink(parentGit, f.path("dl/alias"))
		for _, form := range forms {
			f.graphFile("dl/"+form.name+"/local.txt", marker)
			form.point(f.path("dl/" + form.name + "/.git"))
		}
		logs := captureTestLogs(t, slog.LevelWarn)

		if got := found(t, f.path("dl")); !slices.Equal(got, []string{"dl/loose.txt"}) {
			t.Fatalf("found %q, want dl/loose.txt only", got)
		}
		records := logs.Records()
		if len(records) != len(forms) {
			t.Errorf("%d warnings for %d failed nodes: %v", len(records), len(forms), records)
		}
		for _, form := range forms {
			cause := fmt.Sprintf(form.cause, filepath.Join(canonicalCorpusPath(f.root), "dl", form.name, ".git"))
			if !slices.ContainsFunc(records, func(record slog.Record) bool {
				return record.Message == "Skipped a search node; its results are missing" && logsMention([]slog.Record{record}, cause)
			}) {
				t.Errorf("%s: no warning with %q: %v", form.name, cause, records)
			}
		}
		if indexAfter, err := os.ReadFile(filepath.Join(parentGit, "index")); err != nil || !bytes.Equal(indexAfter, indexBefore) {
			t.Fatalf("the search rewrote the other repository's index (err=%v)", err)
		}
	})
}

// TestGraphGitProcessCount counts the Git processes of a search. The folder
// holds a repository and a parent repository with a submodule. A cold search
// and a warm search each run one git status and one git ls-files --stage per
// Git node. So a cold build runs no second status. No status recurses into a
// submodule. The command reads the filter drivers of each repository once. A
// cold search that also builds vectors runs the same commands for its one node.
func TestGraphGitProcessCount(t *testing.T) {
	requireTools(t)
	const marker = "zqgraphprocessmarker"
	f := newGraphFixture(t)
	child := f.graphRepo("source", "c.txt", marker)
	repo := f.graphRepo("folder/a", "x.txt", marker)
	parent := f.graphRepo("folder/parent", "p.txt", marker)
	addTestSubmodule(t, parent, child, "sub")
	setTestUserCache(t)
	// requireCounts runs search and checks that it ran one git status and one
	// git ls-files --stage per node. It returns the trace of the Git processes.
	// "status --porcelain" also matches Git's own recursive call into a
	// submodule (--porcelain=2), which must not run.
	requireCounts := func(t *testing.T, nodes int, search func(t *testing.T)) string {
		t.Helper()
		trace := filepath.Join(t.TempDir(), "trace")
		t.Setenv("GIT_TRACE", trace)
		search(t)
		data, err := os.ReadFile(trace)
		if err != nil {
			t.Fatal(err)
		}
		for _, command := range []string{"status --porcelain", "ls-files -z --stage"} {
			if n := strings.Count(string(data), command); n != nodes {
				t.Fatalf("%q ran %d times for %d Git nodes:\n%s", command, n, nodes, data)
			}
		}
		return string(data)
	}
	const nodes = 3 // a, parent, parent/sub
	searchFolder := func(t *testing.T) {
		t.Helper()
		if got := graphSearch(t, marker, f.path("folder")); len(got) != nodes {
			t.Fatalf("found %v, want %d files", got, nodes)
		}
	}
	trace := requireCounts(t, nodes, searchFolder)
	if reads := strings.Count(trace, "config --show-scope"); reads != nodes {
		t.Fatalf("driver list read %d times for %d Git nodes, want one each", reads, nodes)
	}
	t.Run("warm", func(t *testing.T) { requireCounts(t, nodes, searchFolder) })
	t.Run("cold with vectors", func(t *testing.T) {
		setTestUserCache(t)
		requireCounts(t, 1, func(t *testing.T) {
			_, model, err := stubSearch(t, payloadFar, marker+" "+marker, repo)
			if err != nil {
				t.Fatal(err)
			}
			if model.embeds.Load() == 0 {
				t.Fatal("the semantic build did not run, so the test proves nothing")
			}
		})
	})
}

// TestGraphChildJoinsAtParentListingEnd expands the graph of a parent
// repository with a submodule. A Git shim holds the parent's git status until a
// child's git status ran (60 s at most). So a child that waits for the
// parent's git status fails the test. A child of a parent whose git status
// fails stays a node. With one slot and no hold, the expansion ends. With an
// operand below the parent, the child inside the operand is a whole node, and a
// submodule outside the operand gets no capture.
func TestGraphChildJoinsAtParentListingEnd(t *testing.T) {
	requireTools(t)
	const marker = "zqlistingendmarker"
	// SEEK_TEST_CHILD_RAN names the FIFO of the hold, or is empty for no hold.
	const shim = `dir=$(pwd -P)
case "$subcommand $dir" in
"status "*/sub)
  if [ "$SEEK_TEST_CHILD_FAILS" = 1 ]; then
    echo forced-child-status-failure >&2
    code=43
  else
    "$SEEK_TEST_REAL_GIT" "$@"
    code=$?
  fi
  [ -z "$SEEK_TEST_CHILD_RAN" ] || echo ran >"$SEEK_TEST_CHILD_RAN"
  exit "$code"
  ;;
"status "*/parent)
  [ -z "$SEEK_TEST_CHILD_RAN" ] || read -r ran <"$SEEK_TEST_CHILD_RAN"
  if [ "$SEEK_TEST_PARENT_FAILS" = 1 ]; then
    echo forced-parent-status-failure >&2
    exit 42
  fi
  ;;
esac
exec "$SEEK_TEST_REAL_GIT" "$@"
`
	flag := func(on bool) string {
		if on {
			return "1"
		}
		return ""
	}
	f := newGraphFixture(t)
	source := f.graphRepo("source", "c.txt", marker)
	parent := f.graphRepo("parent", "p.txt", marker)
	addTestSubmodule(t, parent, source, "libs/sub")
	for _, tc := range []struct {
		name                    string
		childFails, parentFails bool
		oneSlot                 bool     // GOMAXPROCS=1 and no hold
		scoped                  bool     // the operand libs, and a second submodule outside it
		roots                   []string // below the fixture root
		warning                 string   // text of the one warning; "" for none
		statuses                int      // git status runs that reach Git
	}{
		{name: "healthy child", roots: []string{"parent", "parent/libs/sub"}, statuses: 2},
		{name: "failed child", childFails: true, roots: []string{"parent"}, warning: "forced-child-status-failure", statuses: 1},
		{name: "parent status fails", parentFails: true, roots: []string{"parent/libs/sub"}, warning: "forced-parent-status-failure", statuses: 1},
		{name: "one slot", oneSlot: true, roots: []string{"parent", "parent/libs/sub"}, statuses: 2},
		// The last row: its second submodule stays in the parent.
		{name: "scoped seed", scoped: true, roots: []string{"parent", "parent/libs/sub"}, statuses: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operand := parent
			if tc.scoped {
				addTestSubmodule(t, parent, source, "other/sub")
				operand = filepath.Join(parent, "libs")
			}
			setTestUserCache(t)
			marks := t.TempDir()
			trace, childRan := filepath.Join(marks, "trace"), ""
			if !tc.oneSlot {
				childRan = filepath.Join(marks, "child-ran")
				// The shim of the child opens the gate. The FIFO keeps its line
				// until the parent reads it, so a child never waits for the
				// parent.
				shimGate(t, childRan)
			}
			t.Setenv("SEEK_TEST_CHILD_RAN", childRan)
			t.Setenv("SEEK_TEST_CHILD_FAILS", flag(tc.childFails))
			t.Setenv("SEEK_TEST_PARENT_FAILS", flag(tc.parentFails))
			t.Setenv("GIT_TRACE", trace)
			installGitShim(t, shim)
			defer goroutineLeakGuard(t)()
			if tc.oneSlot {
				prev := runtime.GOMAXPROCS(1)
				defer runtime.GOMAXPROCS(prev)
			}
			logs := captureTestLogs(t, slog.LevelWarn)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			plans, err := planCorpora(withCommandWarnings(ctx), []string{operand})
			if ctx.Err() != nil {
				t.Fatal("the child's git status did not run during the parent's git status: the child did not join at the parent's git ls-files end")
			}
			if err != nil {
				t.Fatal(err)
			}
			root := canonicalCorpusPath(f.root)
			var roots []string
			for _, plan := range plans {
				rel, _ := filepath.Rel(root, plan.root)
				roots = append(roots, filepath.ToSlash(rel))
				if isParent := plan.root == canonicalCorpusPath(parent); (plan.scope != nil) != (isParent && tc.scoped) {
					t.Errorf("%s: scope=%#v, want a scope only for the parent of the scoped seed", rel, plan.scope)
				}
			}
			if !slices.Equal(roots, tc.roots) {
				t.Fatalf("roots=%q, want %q", roots, tc.roots)
			}
			records := logs.Records()
			if tc.warning == "" && len(records) != 0 || tc.warning != "" && (len(records) != 1 || !logsMention(records, tc.warning)) {
				t.Fatalf("warnings=%v, want one that names %q (or none)", records, tc.warning)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			// "status --porcelain" also matches a recursive status into a
			// submodule (--porcelain=2), which must not run.
			if n := strings.Count(string(data), "ls-files -z --stage"); n != 2 {
				t.Fatalf("ls-files ran %d times, want 2 (no second capture, none out of scope):\n%s", n, data)
			}
			if n := strings.Count(string(data), "status --porcelain"); n != tc.statuses {
				t.Fatalf("status ran %d times, want %d:\n%s", n, tc.statuses, data)
			}
		})
	}
}

// TestCapturedStateLastsUntilAChange checks the node captures of the graph
// expansion. Every preparation of the command uses them, so a search pays one
// status and one walk per node. When a route sees the tree change
// (treeChanged), every later preparation reads the tree again. This holds for
// the Git node and the folder node alike.
func TestCapturedStateLastsUntilAChange(t *testing.T) {
	requireTools(t)
	f := newGraphFixture(t)
	repo := f.GitRepo("repo", "a.txt", "a\n")
	f.graphFile("folder/f.txt", "f")
	setTestUserCache(t)
	plans, err := planCorpora(context.Background(), []string{repo, f.path("folder")})
	if err != nil || len(plans) != 2 {
		t.Fatalf("plans=%d err=%v", len(plans), err)
	}
	gitPlan, folderPlan := plans[0], plans[1]
	if gitPlan.kind != corpusKindGit {
		gitPlan, folderPlan = folderPlan, gitPlan
	}
	writeFixtureFile(t, filepath.Join(repo, "b.txt"), "b\n")
	f.graphFile("folder/g.txt", "g")
	for range 2 {
		state, err := gitNodeState(t.Context(), gitPlan, gitPlan.behavior.(*gitNode).paths)
		if err != nil || slices.Contains(state.Files, "b.txt") {
			t.Fatalf("files=%q err=%v, want the capture", state.Files, err)
		}
		if walk, ok := folderPlan.folder.current(); !ok || len(walk.selected) != 1 {
			t.Fatalf("folder capture ok=%t selected=%d, want the capture", ok, len(walk.selected))
		}
	}
	if !errors.Is(treeChanged(gitPlan), errGitIndexStateChanged) || !errors.Is(treeChanged(folderPlan), errGitIndexStateChanged) {
		t.Fatal("treeChanged must report the change")
	}
	state, err := gitNodeState(t.Context(), gitPlan, gitPlan.behavior.(*gitNode).paths)
	if err != nil || !slices.Contains(state.Files, "b.txt") {
		t.Fatalf("files=%q err=%v, want a fresh status", state.Files, err)
	}
	if _, ok := folderPlan.folder.current(); ok {
		t.Fatal("the folder capture survived a detected change")
	}
}

// TestGitNodeSkipsUntrackedBareRepo puts an untracked bare repository inside a
// Git work tree. Git lists its files as untracked, but they are Git internals:
// the search finds none of them, and still finds an ordinary untracked file.
func TestGitNodeSkipsUntrackedBareRepo(t *testing.T) {
	requireTools(t)
	const marker = "zqgitbaremarker"
	f := newGraphFixture(t)
	repo := f.graphRepo("repo", "a.txt", marker)
	bare := filepath.Join(repo, "inner.git")
	gitRunIn(t, repo, "init", "-q", "--bare", bare)
	writeFixtureFile(t, filepath.Join(bare, "description"), marker+" repo/inner.git/description\n")
	f.graphFile("repo/untracked.txt", marker)
	setTestUserCache(t)
	got := slices.Sorted(maps.Keys(graphSearch(t, marker, repo)))
	if want := []string{"repo/a.txt", "repo/untracked.txt"}; !slices.Equal(got, want) {
		t.Fatalf("found %q, want %q", got, want)
	}
}

// TestGraphFailedChildWarnsOnce reaches a repository with a broken submodule
// twice: through a scoped operand and through a folder walk that widens the
// scope. The broken child warns once. Its `.git` file names a missing Git
// directory, so Git never reads the commit that the gitlink names.
func TestGraphFailedChildWarnsOnce(t *testing.T) {
	requireTools(t)
	const marker = "zqwarnoncemarker"
	f := newGraphFixture(t)
	parent := f.graphRepo("folder/parent", "p.txt", marker)
	gitRunIn(t, parent, "update-index", "--add", "--cacheinfo", gitlinkMode+","+strings.Repeat("a1", 20)+",libs/sub")
	gitRunIn(t, parent, "commit", "-q", "-m", "add a gitlink")
	writeFixtureFile(t, filepath.Join(parent, "libs", "sub", ".git"), "gitdir: ../../missing\n")
	setTestUserCache(t)
	for range 5 {
		logs := captureTestLogs(t, slog.LevelWarn)
		graphSearch(t, marker, filepath.Join(parent, "libs"), f.path("folder"))
		var warnings int
		for _, record := range logs.Records() {
			if strings.Contains(record.Message, "its results are missing") {
				warnings++
			}
		}
		if warnings != 1 {
			t.Fatalf("got %d warnings for one broken child, want 1: %v", warnings, logs.Records())
		}
	}
}

// TestValidGitHead follows Git's validate_headref: a symbolic ref below refs/,
// or a line that starts with an object ID in hex of either case.
func TestValidGitHead(t *testing.T) {
	sha := strings.Repeat("a1", 20)
	for head, want := range map[string]bool{
		"ref: refs/heads/main\n":     true,
		"ref:refs/heads/main\n":      true,
		"ref:\t\r refs/heads/main\n": true,
		"ref:\vrefs/heads/main\n":    false,
		"ref:\frefs/heads/main\n":    false,
		// Git reads 255 bytes of HEAD: "refs/" must end by byte 255.
		"ref:" + strings.Repeat(" ", 246) + "refs/heads/main\n": true,
		"ref:" + strings.Repeat(" ", 247) + "refs/heads/main\n": false,
		"ref: HEAD\n":                   false,
		sha + "\n":                      true,
		strings.ToUpper(sha) + "\n":     true,
		sha + " trailing text\n":        true,
		strings.Repeat("ab", 32) + "\n": true,
		sha[:39] + "\n":                 false,
		"junk\n":                        false,
		"":                              false,
	} {
		path := filepath.Join(t.TempDir(), "HEAD")
		writeFixtureFile(t, path, head)
		if got := validGitHead(path); got != want {
			t.Errorf("HEAD %q: got %t, want %t", head, got, want)
		}
	}
}

// TestChildrenInScopeAddsEachChildOnce widens the scope of a captured node:
// only the children not returned before come back.
func TestChildrenInScopeAddsEachChildOnce(t *testing.T) {
	node := &externalGitRoot{
		captured: true,
		children: []string{"/r/a/x", "/r/b/y"},
		operands: []gitScopeOperand{{path: "/r/a", dir: true}},
	}
	if got := node.childrenInScope(); !slices.Equal(got, []string{"/r/a/x"}) {
		t.Fatalf("first=%q", got)
	}
	node.operands = append(node.operands, gitScopeOperand{path: "/r", dir: true})
	if got := node.childrenInScope(); !slices.Equal(got, []string{"/r/b/y"}) {
		t.Fatalf("after widening=%q, want only the new child", got)
	}
	if got := node.childrenInScope(); len(got) != 0 {
		t.Fatalf("again=%q, want none", got)
	}
}

// TestPlansDropFolderNodesThatAWalkReaches gives the plan step folder nodes
// below a node at the file-system root "/". The walk of "/" reaches each one,
// except below its skip directory "/s". A node below "/s" stays, and the node
// "/s/h" reaches its own file. "/sx.txt" is not below "/s".
func TestPlansDropFolderNodesThatAWalkReaches(t *testing.T) {
	x := &graphExpansion{ctx: t.Context(), folders: make(map[corpusID]*node)}
	for _, root := range []string{"/", "/a", "/a/f.txt", "/s/g.txt", "/s/h", "/s/h/i.txt", "/sx.txt"} {
		capture := &folderCapture{skipDirs: make(map[string]struct{})}
		if root == "/" {
			capture.skipDirs["/s"] = struct{}{}
		}
		x.folders[corpusID(root)] = &node{id: corpusID(root), root: root, folder: capture}
	}
	plans, err := x.plans()
	if err != nil {
		t.Fatal(err)
	}
	var roots []string
	for _, plan := range plans {
		roots = append(roots, plan.root)
	}
	if want := []string{"/", "/s/g.txt", "/s/h"}; !slices.Equal(roots, want) {
		t.Fatalf("roots=%q, want %q", roots, want)
	}
}

// TestValidGitHeadSymlinkAndNewline covers the HEAD forms that Git also
// accepts: a symbolic link into refs/, and "ref:" with the name on the next
// line.
func TestValidGitHeadSymlinkAndNewline(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "HEAD")
	if err := os.Symlink("refs/heads/main", link); err != nil {
		t.Fatal(err)
	}
	if !validGitHead(link) {
		t.Error("a HEAD symlink into refs/ is valid")
	}
	other := filepath.Join(t.TempDir(), "HEAD")
	if err := os.Symlink("/etc/passwd", other); err != nil {
		t.Fatal(err)
	}
	if validGitHead(other) {
		t.Error("a HEAD symlink outside refs/ is not valid")
	}
	split := filepath.Join(t.TempDir(), "HEAD")
	writeFixtureFile(t, split, "ref:\nrefs/heads/main\n")
	if !validGitHead(split) {
		t.Error("\"ref:\" with the name on the next line is valid")
	}
}

// logsMention reports a record whose message or attribute holds text.
func logsMention(records []slog.Record, text string) bool {
	for _, record := range records {
		found := strings.Contains(record.Message, text)
		record.Attrs(func(attr slog.Attr) bool {
			found = found || strings.Contains(attr.Value.String(), text)
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

// TestBareRepoMarksAcceptSymbolicHead checks the two bare-repository checks
// with a HEAD symlink, as old Git writes it. detectBareRepoAt accepts a link
// into refs/ and refuses one elsewhere. gitListingMarks reads only the entry
// types, so it marks both as bare.
func TestBareRepoMarksAcceptSymbolicHead(t *testing.T) {
	for _, row := range []struct {
		target string
		bare   bool
	}{{"refs/heads/main", true}, {"/etc/passwd", false}} {
		dir := t.TempDir()
		for _, sub := range []string{"objects", "refs"} {
			if err := os.Mkdir(filepath.Join(dir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(row.target, filepath.Join(dir, "HEAD")); err != nil {
			t.Fatal(err)
		}
		if got := detectBareRepoAt(dir); got != row.bare {
			t.Errorf("HEAD -> %s: detectBareRepoAt=%t, want %t", row.target, got, row.bare)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		// The listing sees only the entry types; the HEAD content check runs
		// later, so a symlink HEAD counts here.
		if gitEntry, bare := gitListingMarks(dir, entries); gitEntry || !bare {
			t.Errorf("HEAD -> %s: gitListingMarks=(%t, %t), want (false, true)", row.target, gitEntry, bare)
		}
	}
}
