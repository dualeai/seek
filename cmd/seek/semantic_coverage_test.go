package main

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sourcegraph/zoekt/query"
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

// TestCoversNeedsEachSelectedFile checks covers on sets written by hand. A
// full generation (nil) covers every selection. No generation (an empty set)
// covers only an empty selection. A partial generation covers a selection of
// its own files, and never every file (a nil selection).
func TestCoversNeedsEachSelectedFile(t *testing.T) {
	set := func(names ...string) map[string]struct{} {
		files := map[string]struct{}{}
		for _, name := range names {
			files[name] = struct{}{}
		}
		return files
	}
	for _, test := range []struct {
		name              string
		covered, selected map[string]struct{}
		want              bool
	}{
		{name: "full generation, every file", want: true},
		{name: "full generation, one file", selected: set("a"), want: true},
		{name: "no generation, every file", covered: set(), want: false},
		{name: "no generation, no file", covered: set(), selected: set(), want: true},
		{name: "partial, its own file", covered: set("a", "b"), selected: set("a"), want: true},
		{name: "partial, another file", covered: set("a"), selected: set("a", "c"), want: false},
		{name: "partial, every file", covered: set("a"), want: false},
	} {
		if got := covers(test.covered, test.selected); got != test.want {
			t.Errorf("%s: covers=%t, want %t", test.name, got, test.want)
		}
	}
}

// TestSemanticNamesWithoutRows gives names in walk order and rows in the same
// order, as a folder build makes them. The result is the names that no row
// holds, in order. A file with more than one row is one name.
func TestSemanticNamesWithoutRows(t *testing.T) {
	rows := []semanticUnit{{path: "a"}, {path: "a"}, {path: "c"}}
	if got := semanticNamesWithoutRows([]string{"a", "b", "c", "d"}, rows); !slices.Equal(got, []string{"b", "d"}) {
		t.Fatalf("names without rows=%v, want [b d]", got)
	}
	if got := semanticNamesWithoutRows([]string{"a"}, nil); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("names without rows of no row=%v, want [a]", got)
	}
	if got := semanticNamesWithoutRows(nil, rows); got != nil {
		t.Fatalf("names without rows of no name=%v, want nil", got)
	}
}

// TestSemanticNameSupersetKeepsOnlyNameAtoms maps filters to filters of names,
// as supersetSelection does. A file: atom stays. An atom that reads more than
// the name becomes true under an even count of negations, and false under an
// odd count. So the map can only add files. The wanted filters are written by
// hand.
func TestSemanticNameSupersetKeepsOnlyNameAtoms(t *testing.T) {
	parse := func(source string) query.Q {
		t.Helper()
		parsed, err := query.Parse(source)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	every := &query.Const{Value: true}
	for _, test := range []struct {
		filter string
		want   query.Q
	}{
		{filter: "file:a content:x", want: parse("file:a")},
		{filter: "-file:a", want: parse("-file:a")},
		{filter: "-file:a -content:x", want: parse("-file:a")},
		{filter: "content:x", want: every},
		{filter: "-content:x", want: every},
		{filter: "lang:go", want: every},
		{filter: "file:a or content:x", want: every},
		{filter: "-(file:a content:x)", want: every},
	} {
		got := query.Simplify(semanticNameSuperset(parse(test.filter), true))
		if got.String() != query.Simplify(test.want).String() {
			t.Errorf("%s: name filter %s, want %s", test.filter, got, test.want)
		}
	}
}

// TestReadDropsAGenerationThatDoesNotCoverItsSelection binds a partial
// generation that holds a/a1.go only. The folder preparation of a search of
// a/a1.go gives the node. The test reads that node for file:a/, which selects
// a/a1.go and a/a2.go. The read must drop the generation: it gives no vector
// hit and keeps a/a2.go a strict hit with content, not a name-only file.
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
	// The preparation of the search that built the generation gives the
	// node. Its check finds a/a1.go covered and leaves a warm read, which the
	// test closes, so the read of file:a/ opens its own.
	execution := testSemanticSearchExecution(t, modelFactory(&hybridTestScorer{mode: payloadAccept}))
	execution.operands = newDisplayOperands([]string{folder})
	if execution.query, err = planQuery("zqalpha zqbeta file:a/a1", semanticSearch); err != nil {
		t.Fatal(err)
	}
	node, err := (&folderNode{}).prepare(t.Context(), plans[0], execution)
	if err != nil || node.indexState != corpusSearchable || node.warm == nil {
		t.Fatalf("prepare: state=%v warm=%t err=%v, want a covered node", node.indexState, node.warm != nil, err)
	}
	node.warm.close()
	node.warm, node.repair = nil, &nodeRepair{}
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
// for that build with a shared hold. When the peer publishes no vectors, the
// search builds the vectors of its files. In the peer-result case, the peer is
// a real search that builds the vectors of the same files. Then the search
// embeds nothing and takes no exclusive wait. Its check after the wait serves
// the read. When the user ends the wait, the folder preparation serves the
// text index (corpusStale).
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
		// The peer is a real search of the same cache. Its model holds its
		// first embed call, so the peer holds the build lock while the
		// vectors miss. Its model rejects every row, so it prints nothing
		// into the output of the waiting search.
		embedding, proceed := make(chan struct{}), make(chan struct{})
		peer := observeModel(&hybridTestScorer{mode: payloadReject})
		var started sync.Once
		peer.embed = func(ctx context.Context, _ []semanticUnit) error {
			started.Do(func() { close(embedding) })
			select {
			case <-proceed:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		resume := sync.OnceFunc(func() { close(proceed) })
		var peerErr error
		peerDone := make(chan struct{})
		go func() {
			defer close(peerDone)
			peerErr = seekRoot(t.Context(), t, peer.factory(), "zqalpha zqbeta file:b/", folder)
		}()
		t.Cleanup(func() { resume(); <-peerDone })
		select {
		case <-embedding:
		case <-peerDone:
			t.Fatalf("the peer ended before its first embed call: %v", peerErr)
		}
		// The act runs in the goroutine of the waiting search, at its wait
		// line. So that search stays in its wait until the peer returns, and
		// each record in the window of the act is the peer's. Then the act
		// holds the build lock shared, as a second waiter that checks the
		// peer's result does. A search that does not serve the peer's result
		// waits for the build lock exclusive. The signal at that wait line
		// ends the shared hold, and the record count shows the wait.
		var shared *lockHold
		var sharedErr error
		releaseShared := sync.OnceFunc(func() {
			if shared != nil {
				shared.release()
			}
		})
		window := [2]int{-1, -1}
		handler := &testLogHandler{
			recorder: &testLogRecorder{}, minLevel: slog.LevelDebug,
			signal: buildLock.waitEX, signalLock: buildLock.path(plan.cacheDir), signaled: make(chan struct{}, 1),
		}
		handler.action, handler.act = buildLock.waitSH, sync.OnceFunc(func() {
			window[0] = len(handler.recorder.Records())
			resume()
			<-peerDone
			window[1] = len(handler.recorder.Records())
			var ok bool
			if shared, ok, sharedErr = buildLock.try(plan.cacheDir, lockShared); sharedErr == nil && !ok {
				sharedErr = errors.New("the build lock is held after the peer returned")
			}
		})
		logs := installTestLogHandler(t, handler)
		t.Cleanup(releaseShared)
		onLockWait(t, handler.signaled, func() error { return nil }, releaseShared)
		output, model, err := stubSearch(t, payloadAccept, "zqalpha zqbeta file:b/", folder)
		if window[1] < 0 || sharedErr != nil {
			t.Fatalf("the search did not wait for the build of the peer, or the shared hold failed: %v", sharedErr)
		}
		if !errors.Is(peerErr, errNoMatch) {
			t.Fatalf("peer: %v", peerErr)
		}
		if err != nil {
			t.Fatalf("search: %v\n%s", err, output)
		}
		if embedded := slices.Compact(slices.Sorted(slices.Values(peer.unitPaths()))); !slices.Equal(embedded, []string{"b/b1.go", "b/b2.go"}) {
			t.Fatalf("the peer embedded %v, want the two b/ files", embedded)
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
		counts, peerCounts := map[string]int{}, map[string]int{}
		for index, record := range logs.Records() {
			if index >= window[0] && index < window[1] {
				peerCounts[record.Message]++
				continue
			}
			counts[record.Message]++
		}
		if peerCounts["Built semantic index"] != 1 {
			t.Fatalf("peer records=%v, want one build", peerCounts)
		}
		if counts[buildLock.waitSH] != 1 || counts[buildLock.waitEX] != 0 ||
			counts["Built semantic index"] != 0 || counts["Loaded the node's shards"] != 2 {
			t.Fatalf("records=%v, want one shared wait, no exclusive wait, no build, two shard loads", counts)
		}
	})

	t.Run("interrupt", func(t *testing.T) {
		folder, plan := setup(t)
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
		execution.query, execution.operands = qp, newDisplayOperands([]string{folder})
		opened, err := (&folderNode{}).prepare(withLockWaits(t.Context(), waits), plan, execution)
		lockWaitActed(t, acted)
		if err != nil || opened.indexState != corpusStale {
			t.Fatalf("state=%v err=%v, want the text index (corpusStale)", opened.indexState, err)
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
