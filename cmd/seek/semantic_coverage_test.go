package main

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestLazyFolderVectorsMatchAFullGeneration searches a folder with filters
// that select part of its files, then with no filter. Each search embeds only
// the files that its filters select and that the vectors do not hold yet. No
// file holds a query word, and the test model accepts every row, so each
// output is the set of vector hits. The same searches on a full generation of
// a new cache must print the same bytes.
//   - a/t holds 1 byte, so it gets no row; a file: filter still selects it.
//   - a/p/q/r/s.go and b/p/q/r/s.go have the same text and the same last 4
//     path parts, so their rows tie, and the second copies its row.
func TestLazyFolderVectorsMatchAFullGeneration(t *testing.T) {
	requireTools(t)
	folder := t.TempDir()
	for name, content := range map[string]string{
		"a/a1.go":      "package a\n// routes the first request\n",
		"a/a2.go":      "package a\n// routes the second request\n",
		"a/t":          "x",
		"a/p/q/r/s.go": "package r\n// the same text in two folders\n",
		"b/p/q/r/s.go": "package r\n// the same text in two folders\n",
		"b/b1.go":      "package b\n// parses the first reply\n",
		"b/b2.go":      "package b\n// parses the second reply\n",
		"c/c1.go":      "package c\n// writes the log\n",
	} {
		writeFileAt(t, folder, name, content)
	}
	t.Chdir(folder)
	// search runs query on the folder and returns the output and the sorted,
	// distinct paths of the rows that the model embedded.
	search := func(t *testing.T, query string) (string, []string) {
		t.Helper()
		output, model, err := stubSearch(t, payloadAccept, query, ".")
		if err != nil {
			t.Fatalf("%s: %v\n%s", query, err, output)
		}
		embedded := slices.Compact(slices.Sorted(slices.Values(model.unitPaths())))
		return output, embedded
	}
	generation := func(t *testing.T) semanticManifest {
		t.Helper()
		plans, err := planCorpora(t.Context(), []string{"."})
		if err != nil || len(plans) != 1 {
			t.Fatalf("plans=%d err=%v", len(plans), err)
		}
		dirs := semanticGenerationDirsIn(plans[0].indexDir)
		if len(dirs) != 1 {
			t.Fatalf("semantic generations %v, want one", dirs)
		}
		manifest, err := readSemanticManifestUnchecked(dirs[0])
		if err != nil {
			t.Fatal(err)
		}
		return manifest
	}
	logged := func(logs *testLogRecorder, message string) int {
		count := 0
		for _, record := range logs.Records() {
			if record.Message == message {
				count++
			}
		}
		return count
	}
	filters := []string{"file:a/", "file:b/", `file:s\.go$`}
	outputs := map[string]string{}

	t.Run("lazy", func(t *testing.T) {
		setTestUserCache(t)
		// A filter that selects no file embeds nothing and makes no
		// generation. The second search finds the selection covered, so it
		// loads no reuse source.
		logs := captureTestLogs(t, slog.LevelDebug)
		output, model, err := stubSearch(t, payloadAccept, "zqalpha zqbeta file:nosuch/", ".")
		if !errors.Is(err, errNoMatch) || output != "" || model.embeds.Load() != 0 || logged(logs, "Built semantic index") != 0 {
			t.Fatalf("empty selection: err=%v embeds=%d builds=%d output:\n%s",
				err, model.embeds.Load(), logged(logs, "Built semantic index"), output)
		}
		plans, err := planCorpora(t.Context(), []string{"."})
		if err != nil || len(plans) != 1 {
			t.Fatalf("plans=%d err=%v", len(plans), err)
		}
		if dirs := semanticGenerationDirsIn(plans[0].indexDir); len(dirs) != 0 {
			t.Fatalf("an empty selection made the generations %v", dirs)
		}
		logs = captureTestLogs(t, slog.LevelDebug)
		if _, _, err := stubSearch(t, payloadAccept, "zqalpha zqbeta file:nosuch/", "."); !errors.Is(err, errNoMatch) {
			t.Fatal(err)
		}
		if count := logged(logs, "Loaded semantic reuse sources"); count != 0 {
			t.Fatalf("a covered empty selection loaded reuse sources %d times", count)
		}

		output, embedded := search(t, "zqalpha zqbeta file:a/")
		if want := []string{"a/a1.go", "a/a2.go", "a/p/q/r/s.go"}; !slices.Equal(embedded, want) {
			t.Fatalf("file:a/ embedded %v, want %v", embedded, want)
		}
		if manifest := generation(t); !manifest.Partial || !slices.Equal(manifest.NoRowFiles, []string{"a/t"}) {
			t.Fatalf("file:a/ manifest partial=%t no-row files=%v, want partial with a/t", manifest.Partial, manifest.NoRowFiles)
		}
		outputs["file:a/"] = output

		// The warm search of the same files hands its check's read to the
		// node read: no build slot, no build, one shard load.
		release := holdGate(t, buildSlot)
		logs = captureTestLogs(t, slog.LevelDebug)
		warm, embedded := search(t, "zqalpha zqbeta file:a/")
		release()
		if warm != output || len(embedded) != 0 || logged(logs, "Loaded the node's shards") != 1 {
			t.Fatalf("warm file:a/: embedded %v, shard loads %d, output:\n%s\nwant:\n%s",
				embedded, logged(logs, "Loaded the node's shards"), warm, output)
		}

		output, embedded = search(t, "zqalpha zqbeta file:b/")
		if want := []string{"b/b1.go", "b/b2.go"}; !slices.Equal(embedded, want) {
			t.Fatalf("file:b/ embedded %v, want %v", embedded, want)
		}
		outputs["file:b/"] = output

		output, embedded = search(t, `zqalpha zqbeta file:s\.go$`)
		if len(embedded) != 0 {
			t.Fatalf(`file:s\.go$ embedded %v, want none`, embedded)
		}
		outputs[`file:s\.go$`] = output

		output, embedded = search(t, "zqalpha zqbeta")
		if want := []string{"c/c1.go"}; !slices.Equal(embedded, want) {
			t.Fatalf("no filter embedded %v, want %v", embedded, want)
		}
		if generation(t).Partial {
			t.Fatal("the search with no filter left a partial generation")
		}
		outputs[""] = output
	})

	t.Run("full", func(t *testing.T) {
		if len(outputs) != len(filters)+1 {
			t.Skip("the lazy searches did not finish")
		}
		setTestUserCache(t)
		for _, filter := range append([]string{""}, filters...) {
			output, _ := search(t, strings.TrimSpace("zqalpha zqbeta "+filter))
			if output != outputs[filter] {
				t.Fatalf("%q on a full generation:\n%s\nwant the lazy output:\n%s", filter, output, outputs[filter])
			}
		}
	})
}

// TestSemanticNameSupersetHoldsTheSelection checks the name superset of a
// folder build against the files that the read selects on the text index. The
// text selection is the lexical-only search of zqrow, which every file holds,
// with the same filter. The superset holds each file of that search. A filter
// of names only gives the same files. lang: reads the content, so it selects
// every name with no shard. A file: filter of a header matches the header, as
// the read's rewrite does.
func TestSemanticNameSupersetHoldsTheSelection(t *testing.T) {
	requireTools(t)
	setTestUserCache(t)
	parent := t.TempDir()
	tree := filepath.Join(parent, "tree")
	for name, content := range map[string]string{
		"a/x.go":     "package a\n// zqrow\nfunc Foo() {}\n",
		"a/y.py":     "# zqrow\n",
		"a/bin/v.go": "package bin\n// zqrow\n",
		"b/z.go":     "package b\n// zqrow zed\n",
		"Bin/w.txt":  "zqrow\n",
	} {
		writeFileAt(t, tree, name, content)
	}
	for _, test := range []struct {
		filter, cwd, operand string
		nameOnly, all        bool
	}{
		{filter: "file:a/", cwd: tree, operand: ".", nameOnly: true},
		{filter: "-file:a/", cwd: tree, operand: ".", nameOnly: true},
		{filter: "file:Bin/", cwd: tree, operand: ".", nameOnly: true},
		{filter: "content:Foo file:a/", cwd: tree, operand: "."},
		{filter: "-file:a/ -content:zed", cwd: tree, operand: "."},
		{filter: "lang:go", cwd: tree, operand: ".", all: true},
		{filter: "file:tree/a/", cwd: parent, operand: "tree", nameOnly: true},
	} {
		t.Run(test.filter, func(t *testing.T) {
			t.Chdir(test.cwd)
			output, err := seek(t, "--lexical-only", "zqrow "+test.filter, test.operand)
			if err != nil && !errors.Is(err, errNoMatch) {
				t.Fatal(err)
			}
			var oracle []string
			for _, header := range headerPaths(output) {
				rel, err := filepath.Rel(test.operand, header)
				if err != nil {
					t.Fatal(err)
				}
				oracle = append(oracle, filepath.ToSlash(rel))
			}
			plans, err := planCorpora(t.Context(), []string{test.operand})
			if err != nil || len(plans) != 1 {
				t.Fatalf("plans=%d err=%v", len(plans), err)
			}
			_, candidates, err := folderCorpusState(t.Context(), plans[0])
			if err != nil {
				t.Fatal(err)
			}
			names := make([]string, len(candidates))
			for index, candidate := range candidates {
				names[index] = candidate.name
			}
			qp, err := planQuery("zqalpha zqbeta "+test.filter, semanticSearch)
			if err != nil || qp.model == nil {
				t.Fatalf("plan: model %v, err %v", qp.model, err)
			}
			demand := &semanticDemand{plan: plans[0], query: qp, operands: newDisplayOperands([]string{test.operand})}
			selected, all, err := demand.supersetSelection(t.Context(), names)
			if err != nil {
				t.Fatal(err)
			}
			if all != test.all {
				t.Fatalf("all=%t, want %t", all, test.all)
			}
			if all {
				return
			}
			superset := slices.Sorted(func(yield func(string) bool) {
				for name := range selected {
					if !yield(name) {
						return
					}
				}
			})
			for _, name := range oracle {
				if !slices.Contains(superset, name) {
					t.Fatalf("superset %v misses %s of the text selection %v", superset, name, oracle)
				}
			}
			if test.nameOnly && !slices.Equal(superset, oracle) {
				t.Fatalf("superset %v, want the text selection %v", superset, oracle)
			}
		})
	}
}

// TestReadDropsAGenerationThatDoesNotCoverItsSelection binds a partial
// generation that holds a/a1.go only, then reads the node for file:a/, which
// selects a/a1.go and a/a2.go. The read must drop the generation: it gives
// no vector hit and keeps a/a2.go a strict hit with content, not a name-only
// file.
func TestReadDropsAGenerationThatDoesNotCoverItsSelection(t *testing.T) {
	requireTools(t)
	setTestUserCache(t)
	folder := t.TempDir()
	writeFileAt(t, folder, "a/a1.go", "package a\n// routes the request\n")
	writeFileAt(t, folder, "a/a2.go", "package a\n// zqalpha zqbeta\n")
	if _, _, err := stubSearch(t, payloadAccept, "zqalpha zqbeta file:a/a1", folder); err != nil && !errors.Is(err, errNoMatch) {
		t.Fatal(err)
	}
	plans, err := planCorpora(t.Context(), []string{folder})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plans=%d err=%v", len(plans), err)
	}
	plan := plans[0]
	built := readStateFile(plan.cacheDir)
	node := openedNode{
		plan:       plan,
		indexState: corpusSearchable,
		version: func() (string, string, bool) {
			return built, plan.folderSemanticSource(built), built != ""
		},
		repair: &nodeRepair{},
	}
	execution := testSemanticSearchExecution(t, modelFactory(&hybridTestScorer{mode: payloadAccept}))
	qp, err := planQuery("zqalpha zqbeta file:a/", semanticSearch)
	if err != nil {
		t.Fatal(err)
	}
	execution.query = qp
	logs := captureTestLogs(t, slog.LevelDebug)
	var nameOnly int64
	hits, err := readNodeEvidence(t.Context(), node, qp, defaultSearchConfig(), execution, &nameOnly)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].path != "a/a2.go" || !hits[0].strict || hits[0].nameOnly {
		t.Fatalf("hits=%+v, want the strict hit of a/a2.go with content", hits)
	}
	dropped := 0
	for _, record := range logs.Records() {
		if record.Message == "Vectors unavailable" && testLogAttrs(record)["reason"] == "the vectors do not hold every selected file" {
			dropped++
		}
	}
	if dropped != 1 {
		t.Fatalf("%d records drop the generation, want 1", dropped)
	}
}

// TestFolderSearchWaitsForAPeerThatBuildsItsVectors holds the build lock of a
// folder, as a peer process that builds its vectors does. The text index of the
// folder holds the walk state, and its vectors miss. A filtered search waits
// for that build with a shared hold, then builds the vectors of its files. When
// the user ends the wait, the folder serves its text index (corpusStale).
func TestFolderSearchWaitsForAPeerThatBuildsItsVectors(t *testing.T) {
	requireTools(t)
	// setup writes the folder, builds its text index, and returns the folder
	// and its node.
	setup := func(t *testing.T) (string, node) {
		t.Helper()
		setTestUserCache(t)
		folder := t.TempDir()
		writeFileAt(t, folder, "a/a1.go", "package a\n// routes the request\n")
		writeFileAt(t, folder, "b/b1.go", "package b\n// parses the first reply\n")
		writeFileAt(t, folder, "b/b2.go", "package b\n// parses the second reply\n")
		if _, err := seek(t, "--lexical-only", "zqnone", folder); !errors.Is(err, errNoMatch) {
			t.Fatalf("text index: %v", err)
		}
		plans, err := planCorpora(t.Context(), []string{folder})
		if err != nil || len(plans) != 1 {
			t.Fatalf("plans=%d err=%v", len(plans), err)
		}
		return folder, plans[0]
	}

	t.Run("wait", func(t *testing.T) {
		folder, plan := setup(t)
		release := holdLock(t, buildLock, plan.cacheDir, lockExclusive)
		_, waiting := signalLockWait(t, slog.LevelWarn, buildLock, plan.cacheDir, lockShared)
		acted := onLockWait(t, waiting, func() error { return nil }, release)
		output, model, err := stubSearch(t, payloadAccept, "zqalpha zqbeta file:b/", folder)
		lockWaitActed(t, acted)
		if err != nil {
			t.Fatalf("search: %v\n%s", err, output)
		}
		want := []string{filepath.Join(folder, "b", "b1.go"), filepath.Join(folder, "b", "b2.go")}
		if got := headerPaths(output); !slices.Equal(got, want) {
			t.Fatalf("headers=%v, want %v", got, want)
		}
		if embedded := slices.Compact(slices.Sorted(slices.Values(model.unitPaths()))); !slices.Equal(embedded, []string{"b/b1.go", "b/b2.go"}) {
			t.Fatalf("embedded %v, want the two b/ files", embedded)
		}
	})

	t.Run("peer result", func(t *testing.T) {
		folder, plan := setup(t)
		cacheRoot := os.Getenv(envCacheDir)
		// A peer with a cache of its own builds the vectors of the search.
		// At the wait the test publishes its corpus files into this cache,
		// as the peer's build would, and releases the build lock.
		t.Setenv(envCacheDir, t.TempDir())
		if _, _, err := stubSearch(t, payloadAccept, "zqalpha zqbeta file:b/", folder); err != nil {
			t.Fatal(err)
		}
		peerPlans, err := planCorpora(t.Context(), []string{folder})
		if err != nil || len(peerPlans) != 1 {
			t.Fatalf("peer plans=%d err=%v", len(peerPlans), err)
		}
		t.Setenv(envCacheDir, cacheRoot)
		release := holdLock(t, buildLock, plan.cacheDir, lockExclusive)
		logs, waiting := signalLockWait(t, slog.LevelDebug, buildLock, plan.cacheDir, lockShared)
		acted := onLockWait(t, waiting, func() error { return copyCorpusFiles(peerPlans[0].cacheDir, plan.cacheDir) }, release)
		output, model, err := stubSearch(t, payloadAccept, "zqalpha zqbeta file:b/", folder)
		lockWaitActed(t, acted)
		if err != nil {
			t.Fatalf("search: %v\n%s", err, output)
		}
		want := []string{filepath.Join(folder, "b", "b1.go"), filepath.Join(folder, "b", "b2.go")}
		if got := headerPaths(output); !slices.Equal(got, want) {
			t.Fatalf("headers=%v, want %v", got, want)
		}
		if embedded := model.unitPaths(); len(embedded) != 0 {
			t.Fatalf("embedded %v, want none: the peer's vectors serve the search", embedded)
		}
		// The check before the wait loads the shards and misses. The check
		// after it loads them again and hits, and its read serves the search:
		// no third load.
		counts := map[string]int{}
		for _, record := range logs.Records() {
			counts[record.Message]++
		}
		if counts[buildLock.waitSH] != 1 || counts[buildLock.waitEX] != 0 ||
			counts["Built semantic index"] != 0 || counts["Loaded the node's shards"] != 2 {
			t.Fatalf("records=%v, want one shared wait, no exclusive wait, no build, two shard loads", counts)
		}
	})

	t.Run("interrupt", func(t *testing.T) {
		_, plan := setup(t)
		holdLock(t, buildLock, plan.cacheDir, lockExclusive)
		_, waiting := signalLockWait(t, slog.LevelWarn, buildLock, plan.cacheDir, lockShared)
		waits := newLockWaits(t.Context())
		acted := onLockWait(t, waiting, func() error {
			if !waits.endRunning() {
				return errors.New("the interrupt ended no lock wait")
			}
			return nil
		}, func() {})
		execution := testSemanticSearchExecution(t, modelFactory(&hybridTestScorer{mode: payloadAccept}))
		qp, err := planQuery("zqalpha zqbeta file:b/", semanticSearch)
		if err != nil {
			t.Fatal(err)
		}
		execution.query = qp
		state, err := ensureFolderCorpusFreshWithExecution(withLockWaits(t.Context(), waits), plan, execution,
			&semanticDemand{plan: plan, query: execution.query})
		lockWaitActed(t, acted)
		if err != nil || state != corpusStale {
			t.Fatalf("state=%v err=%v, want the text index (corpusStale)", state, err)
		}
	})
}

// TestEndOfTheLazyWaitPrintsTheTextMatch runs a full filtered search on a
// folder whose text index is current and whose vectors miss, while a peer
// holds the build lock. The user ends the shared wait at its line. The search
// prints the text match of the folder, with no error and no warning of a
// failed index update.
func TestEndOfTheLazyWaitPrintsTheTextMatch(t *testing.T) {
	requireTools(t)
	setTestUserCache(t)
	folder := t.TempDir()
	writeFileAt(t, folder, "a/a1.go", "package a\n// routes the request\n")
	writeFileAt(t, folder, "b/b1.go", "package b\n// zqlazystop parses the reply\n")
	if _, err := seek(t, "--lexical-only", "zqnone", folder); !errors.Is(err, errNoMatch) {
		t.Fatalf("text index: %v", err)
	}
	plans, err := planCorpora(t.Context(), []string{folder})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plans=%d err=%v", len(plans), err)
	}
	holdLock(t, buildLock, plans[0].cacheDir, lockExclusive)
	logs, waiting := signalLockWait(t, slog.LevelWarn, buildLock, plans[0].cacheDir, lockShared)
	waits := newLockWaits(t.Context())
	acted := onLockWait(t, waiting, func() error {
		if !waits.endRunning() {
			return errors.New("the interrupt ended no lock wait")
		}
		return nil
	}, func() {})
	model := observeModel(&hybridTestScorer{mode: payloadAccept})
	output, err := captureStdout(t, func() error {
		return seekRoot(withLockWaits(t.Context(), waits), t, model.factory(), "zqlazystop file:b/", folder)
	})
	lockWaitActed(t, acted)
	if err != nil || !slices.Contains(headerPaths(output), filepath.Join(folder, "b", "b1.go")) {
		t.Fatalf("search after the end of the wait: %v\n%s", err, output)
	}
	for _, record := range logs.Records() {
		if strings.Contains(record.Message, "Index update failed") {
			t.Fatalf("warning after the user ended the wait: %q", record.Message)
		}
	}
}

// copyCorpusFiles copies every file of the corpus folder from into the corpus
// folder to, at the same relative path, as a peer's publish leaves them. Lock
// files stay as they are.
func copyCorpusFiles(from, to string) error {
	return filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || isLockFile(inCorpus, entry.Name()) {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		target := filepath.Join(to, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}
