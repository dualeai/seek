//go:build cgo && darwin && arm64

package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	ort "github.com/yalue/onnxruntime_go"
	"golang.org/x/sys/unix"
)

func TestLateOnCoreMLCacheDirectoryTracksModel(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv("SEEK_CACHE_DIR", cacheRoot)
	options := lateOnCoreMLProviderOptions()
	version := ort.GetVersion()
	if lateOnCoreMLCacheKey("first model", version, options) == lateOnCoreMLCacheKey("second model", version, options) {
		t.Fatal("different models shared a Core ML cache key")
	}
	first, err := lateOnRunCoreMLCacheDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(first) != lateOnCoreMLKey() {
		t.Fatalf("Core ML cache folder %q is not named by the key of this binary", first)
	}
	if !filepath.IsAbs(first) || filepath.Dir(filepath.Dir(filepath.Dir(first))) != filepath.Join(cacheRoot, "reranker") {
		t.Fatalf("unexpected Core ML cache path %q", first)
	}
	info, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("Core ML cache mode=%o, want 700", info.Mode().Perm())
	}
}

func TestLateOnCoreMLCacheKeyTracksRuntimeAndProvider(t *testing.T) {
	const model = "model"
	options := lateOnCoreMLProviderOptions()
	base := lateOnCoreMLCacheKey(model, "runtime one", options)
	if base == lateOnCoreMLCacheKey(model, "runtime two", options) {
		t.Fatal("different ONNX Runtime versions shared a Core ML cache key")
	}
	changedOptions := lateOnCoreMLProviderOptions()
	changedOptions["MLComputeUnits"] = "CPUOnly"
	if base == lateOnCoreMLCacheKey(model, "runtime one", changedOptions) {
		t.Fatal("different Core ML provider settings shared a cache key")
	}
	reorderedOptions := map[string]string{}
	for _, key := range []string{
		"RequireStaticInputShapes",
		"ModelFormat",
		"MLComputeUnits",
	} {
		reorderedOptions[key] = options[key]
	}
	if base != lateOnCoreMLCacheKey(model, "runtime one", reorderedOptions) {
		t.Fatal("Core ML cache key depends on map iteration order")
	}
}

func TestLateOnRejectedVerdictSelectsCPUProvider(t *testing.T) {
	rawModel, verdict := newModelWithVerdictPath(t)
	lateOn, ok := rawModel.(*lateOnModel)
	if !ok {
		t.Fatalf("model type is %T, want *lateOnModel", rawModel)
	}
	if err := os.WriteFile(verdict, []byte("rejected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	encoder, err := lateOn.semanticRowEncoder(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if got := semanticProviderName(); got != lateOnCPUProviderName {
		after, readErr := os.ReadFile(verdict)
		t.Fatalf("provider = %q, want %q; verdict %q content=%q err=%v",
			got, lateOnCPUProviderName, verdict, string(after), readErr)
	}
	// A CPU call must count its CPUs toward semanticModelCallLimit. A cost of
	// 0, as for an accelerated call, lets one call run for each CPU. A CPU
	// call can use several threads, so these calls could then use more CPUs
	// than the host has.
	if encoder.CallCPUs() < 1 {
		t.Fatalf("CallCPUs() = %d, want at least 1 for the CPU provider", encoder.CallCPUs())
	}
	// The encoder must still work after the demotion.
	ids, attention := lateOnProbeRows()
	if _, err := lateOnRunProbe(t.Context(), encoder, encoder.session, ids, attention); err != nil {
		t.Fatalf("demoted encoder failed to run: %v", err)
	}
}

// TestSecondProviderFaultRejectsTheProvider writes the record of one fault,
// as a first fault leaves it (TestRunSearchCommandEmbeddingFaultRecordsOnce).
// A second fault inside the window demotes the provider for good.
func TestSecondProviderFaultRejectsTheProvider(t *testing.T) {
	verdict := pinAcceleratedProviderForTest(t)
	if err := os.WriteFile(verdict, fmt.Appendf(nil, "recheck 1 %d\n", time.Now().Unix()), 0o600); err != nil {
		t.Fatal(err)
	}
	rejectLateOnAcceleratedProvider("a second fault")
	stored, err := os.ReadFile(verdict)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(stored)) != "rejected" {
		t.Fatalf("second fault verdict = %q, want rejected", string(stored))
	}
}

// TestFolderBuildOtherFaultKeepsProvider runs a folder search whose model
// fails with an error that says nothing about the provider. The search prints
// its text match and records no fault. A demotion there would make one full
// disk cost every later search.
func TestFolderBuildOtherFaultKeepsProvider(t *testing.T) {
	requireTools(t)
	setTestUserCache(t)
	verdict := pinAcceleratedProviderForTest(t)
	folder := t.TempDir()
	writeFileAt(t, folder, "app.go", "package sample\n// semantic folder text\n")
	scorer := &hybridTestScorer{embedErr: errors.New("no space left on device")}
	output, err := seekWith(t, modelFactory(scorer), "semantic folder text", folder)
	if err != nil || !strings.Contains(output, "app.go") {
		t.Fatalf("output=%q err=%v, want the text match", output, err)
	}
	if _, err := os.Stat(verdict); !os.IsNotExist(err) {
		t.Fatalf("an unrelated build failure demoted the provider: %v", err)
	}
}

func TestRunCoreMLCacheDirectoryIsStableAcrossCacheRoots(t *testing.T) {
	// The process keeps the resolved key, but each call reads the cache root
	// again. So a call after a change of the root must use the new root. The
	// key needs no runtime.
	firstRoot := t.TempDir()
	t.Setenv("SEEK_CACHE_DIR", firstRoot)
	first, err := lateOnRunCoreMLCacheDirectory()
	if err != nil {
		t.Fatal(err)
	}
	secondRoot := t.TempDir()
	t.Setenv("SEEK_CACHE_DIR", secondRoot)
	second, err := lateOnRunCoreMLCacheDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first, firstRoot) || !strings.HasPrefix(second, secondRoot) {
		t.Fatalf("directories ignore the cache root: %q then %q", first, second)
	}
	if filepath.Base(first) != filepath.Base(second) {
		t.Fatalf("the resolved key changed between calls: %q then %q", first, second)
	}
}

// TestGCCoreMLKeyFolderRules checks the allow-list entry of the compiled Core
// ML model. The GC keeps the published compile of the key of this binary, its
// lock file, and a young compile folder, also with --all. It removes an aged
// compile folder, an unknown name, and the folder of another key and of
// another format. After the provider check rejected the provider, the GC
// removes the compile and an aged compile folder. It keeps the verdict and the
// lock file, so the host does not probe again. It also keeps a young compile
// folder: a run that pins the provider compiles there.
func TestGCCoreMLKeyFolderRules(t *testing.T) {
	root := cacheRootForTest(t)
	key, err := lateOnRunCoreMLCacheDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err := compileLock.makeFile(key); err != nil {
		t.Fatal(err)
	}
	compiled := filepath.Join(key, lateOnCoreMLCompiledDir, "7394518459467768547", "model.txt")
	junk := filepath.Join(key, "junk")
	young := filepath.Join(key, lateOnCoreMLCompiledDir+cacheTempInfix+"1", "x")
	aged := filepath.Join(key, lateOnCoreMLCompiledDir+cacheTempInfix+"2", "x")
	otherKey := filepath.Join(filepath.Dir(key), strings.Repeat("0", 32), "model.txt")
	otherFormat := filepath.Join(root, rerankerDir, lateOnCoreMLDir, "neuralnetwork", "x")
	for _, path := range []string{compiled, junk, young, aged, otherKey, otherFormat} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The temp rule reads the time of the compile folder.
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Dir(aged), old, old); err != nil {
		t.Fatal(err)
	}
	verdict := filepath.Join(key, lateOnProviderVerdictFile)
	lock := compileLock.path(key)
	exists := func(path string) bool {
		_, err := os.Lstat(path)
		return err == nil
	}

	if err := os.WriteFile(verdict, []byte("trusted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGC(t.Context(), gcOptions{skipThrottle: true, evictAll: true})
	for _, path := range []string{compiled, lock, verdict, young} {
		if !exists(path) {
			t.Fatalf("the GC with --all removed %s", path)
		}
	}
	for _, path := range []string{junk, aged, otherKey, otherFormat} {
		if exists(path) {
			t.Fatalf("the GC kept %s, which this binary does not read", path)
		}
	}

	if err := os.WriteFile(verdict, []byte("rejected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agedAfterRejection := filepath.Join(key, lateOnCoreMLCompiledDir+cacheTempInfix+"3", "x")
	if err := os.MkdirAll(filepath.Dir(agedAfterRejection), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agedAfterRejection, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Dir(agedAfterRejection), old, old); err != nil {
		t.Fatal(err)
	}
	runGC(t.Context(), gcOptions{skipThrottle: true})
	if exists(filepath.Dir(filepath.Dir(compiled))) {
		t.Fatal("the GC kept the compiled model after a rejected verdict")
	}
	if exists(agedAfterRejection) {
		t.Fatal("the GC kept an aged compile folder after a rejected verdict")
	}
	for _, path := range []string{verdict, lock, key, young} {
		if !exists(path) {
			t.Fatalf("the GC removed %s after a rejected verdict", path)
		}
	}
}

// TestFirstCoreMLCompileWaitsAndPublishesWhole pins Core ML, so no provider
// check runs and the publish comes before any prediction. A first model
// compiles in a folder of its own and publishes it. The test then moves the
// published compile away and holds compileLock, as a peer that compiles does.
// A second model loads the model by another spelling of its path, and waits
// for the lock. During the wait the peer publishes, so the second model uses
// that compile and compiles nothing. The key folder then holds the lock file
// and one published compile with one ONNX Runtime folder. The fixed model
// folder name gives one name for both spellings. On macOS 26 and later both
// sessions agree with the CPU provider. The first one does too, although its
// compile folder moved after the session build.
func TestFirstCoreMLCompileWaitsAndPublishesWhole(t *testing.T) {
	t.Setenv(envProvider, lateOnAcceleratedProviderName)
	t.Setenv(envCacheDir, t.TempDir())
	key, err := lateOnRunCoreMLCacheDirectory()
	if err != nil {
		t.Fatal(err)
	}
	records, waiting := signalLockWait(t, slog.LevelDebug, compileLock, key, lockExclusive)

	first := newTestLateOnModel(t)
	t.Cleanup(func() { _ = first.Close() })
	firstEncoder, err := first.semanticRowEncoder(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}

	compiled := filepath.Join(key, lateOnCoreMLCompiledDir)
	saved := filepath.Join(key, "saved")
	if err := os.Rename(compiled, saved); err != nil {
		t.Fatal(err)
	}
	release := holdLock(t, compileLock, key, lockExclusive)
	acted := onLockWait(t, waiting, func() error { return os.Rename(saved, compiled) }, release)

	second := newTestLateOnModel(t)
	t.Cleanup(func() { _ = second.Close() })
	// A link to the model folder is a second spelling of the model path on
	// every host. Without the fixed model folder name, ONNX Runtime would name
	// a second folder in the compile for it.
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(second.modelPath), alias); err != nil {
		t.Fatal(err)
	}
	second.modelPath = filepath.Join(alias, filepath.Base(second.modelPath))
	secondEncoder, err := second.semanticRowEncoder(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	lockWaitActed(t, acted)

	// The holder builds its session again on the published path: Core ML
	// keys its compiled-program cache by that path.
	for _, message := range []string{
		"Compiling the Core ML model", "Published the Core ML model", compileLock.waitEX,
		"Built the session again on the published Core ML model",
	} {
		if n := records.count(message); n != 1 {
			t.Errorf("%q was logged %d times, want once", message, n)
		}
	}
	folders, err := os.ReadDir(compiled)
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 1 {
		t.Errorf("the published compile holds %d entries, want one ONNX Runtime folder", len(folders))
	}
	entries, err := os.ReadDir(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != compileLock.name && entry.Name() != lateOnCoreMLCompiledDir {
			t.Errorf("the key folder holds %s, want only the lock file and the published compile", entry.Name())
		}
	}

	// ONNX Runtime issue 32569: on macOS 15 a pinned Core ML session gives
	// wrong output, so only macOS 26 and later can compare the numbers.
	if major := macOSMajorVersion(t); major < 26 {
		t.Logf("macOS %d: the outputs are not compared", major)
		return
	}
	reference, err := newLateOnCPUSession(first.modelPath, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reference.Destroy() })
	ids, attention := lateOnProbeRows()
	want, err := lateOnRunProbe(t.Context(), firstEncoder, reference, ids, attention)
	if err != nil {
		t.Fatal(err)
	}
	for name, encoder := range map[string]*lateOnStaticRowEncoder{"first": firstEncoder, "second": secondEncoder} {
		got, err := lateOnRunProbe(t.Context(), encoder, encoder.session, ids, attention)
		if err != nil {
			t.Fatalf("%s session: %v", name, err)
		}
		if agree, difference := lateOnOutputsAgree(got, want); !agree {
			t.Errorf("the %s Core ML session does not agree with the CPU provider: %s", name, difference)
		}
	}
}

// TestRejectionDuringTheCompileWaitTakesTheCPU holds compileLock as a peer
// that checks the provider. During the wait the peer writes "rejected" and
// releases the lock. The waiter reads the verdict again: it takes the CPU
// provider, builds no accelerated session, and compiles nothing.
func TestRejectionDuringTheCompileWaitTakesTheCPU(t *testing.T) {
	t.Setenv(envProvider, "")
	t.Setenv(envCacheDir, t.TempDir())
	key, err := lateOnRunCoreMLCacheDirectory()
	if err != nil {
		t.Fatal(err)
	}
	records, waiting := signalLockWait(t, slog.LevelDebug, compileLock, key, lockExclusive)
	release := holdLock(t, compileLock, key, lockExclusive)
	verdict := filepath.Join(key, lateOnProviderVerdictFile)
	acted := onLockWait(t, waiting, func() error { return os.WriteFile(verdict, []byte("rejected\n"), 0o600) }, release)
	model := newTestLateOnModel(t)
	t.Cleanup(func() { _ = model.Close() })
	if _, err := model.semanticRowEncoder(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	lockWaitActed(t, acted)
	reason := ""
	for _, record := range records.Records() {
		switch record.Message {
		case "Selected semantic provider":
			reason = fmt.Sprint(testLogAttrs(record)["reason"])
		case "Compiling the Core ML model", "Accelerated session unusable":
			t.Errorf("after a rejection during the wait: %q", record.Message)
		}
	}
	if reason != "rejected by a cached provider check" {
		t.Fatalf("selected provider reason = %q, want the cached rejection", reason)
	}
	if _, err := os.Lstat(lateOnCoreMLCompiledPath(key)); err == nil {
		t.Fatal("a compile was published after the rejection")
	}
}

// TestPinnedProviderCompilesUnderTheLockAfterARejection pins the accelerated
// provider on a host whose verdict file reads "rejected". The pin ignores the
// verdict, so the encoder still compiles. beginLateOnCompile writes its compile
// line only under compileLock, for a folder of its own. The test requires one
// compile line and one publish line.
func TestPinnedProviderCompilesUnderTheLockAfterARejection(t *testing.T) {
	t.Setenv(envProvider, lateOnAcceleratedProviderName)
	t.Setenv(envCacheDir, t.TempDir())
	key, err := lateOnRunCoreMLCacheDirectory()
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(key, lateOnProviderVerdictFile), "rejected\n")
	records := captureTestLogs(t, slog.LevelDebug)
	model := newTestLateOnModel(t)
	t.Cleanup(func() { _ = model.Close() })
	if _, err := model.semanticRowEncoder(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"Compiling the Core ML model", "Published the Core ML model"} {
		if n := records.count(message); n != 1 {
			t.Errorf("%q was logged %d times, want once", message, n)
		}
	}
}

// TestCompilePublishKeepsAPeersPublish has two holders of compileLock, as on a
// network file system whose locks do not exclude. The rename of the second
// fails because compiled is not empty. Then publish keeps the peer's compile
// and removes its own folder, and release releases the lock.
func TestCompilePublishKeepsAPeersPublish(t *testing.T) {
	key := t.TempDir()
	writeFixtureFile(t, filepath.Join(key, lateOnCoreMLCompiledDir, "peer"), "peer")
	private, err := os.MkdirTemp(key, lateOnCoreMLCompiledDir+cacheTempInfix+"*")
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(private, "mine"), "mine")
	hold, _, err := compileLock.wait(t.Context(), key, lockExclusive)
	if err != nil {
		t.Fatal(err)
	}
	turn := &lateOnCompileTurn{key: key, private: private, hold: hold}
	if turn.publish(true) {
		t.Fatal("publish reported a publish over the peer's compile")
	}
	turn.release()
	entries, err := os.ReadDir(filepath.Join(key, lateOnCoreMLCompiledDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "peer" {
		t.Fatalf("the published compile holds %v, want only the peer's file", entries)
	}
	if _, err := os.Lstat(private); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("publish kept the folder of the second holder: %v", err)
	}
	again, ok, err := compileLock.try(key, lockExclusive)
	if err != nil || !ok {
		t.Fatalf("release did not release compileLock: ok=%v err=%v", ok, err)
	}
	again.release()
}

func TestSearchFallbacksRecordAProviderFault(t *testing.T) {
	// A wrong provider on an already-built index makes the search fall back to
	// strict order. The fallback must record one provider fault, or the
	// provider is never demoted. The first search builds the vectors with a
	// working model. On the second search, the query model, the re-rank model
	// or the vector scan fails with degenerate output.
	for _, test := range []struct {
		name string
		fail func(*hybridTestScorer, error)
	}{
		{name: "query preparation", fail: func(scorer *hybridTestScorer, err error) { scorer.prepareErr = err }},
		{name: "re-ranking", fail: func(scorer *hybridTestScorer, err error) { scorer.scoreErr = err }},
		// A zero query token passes the query preparation and fails in the
		// scan's token normalization.
		{name: "vector scan", fail: func(scorer *hybridTestScorer, _ error) { scorer.queryVector = &semanticVector{} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			requireTools(t)
			setTestUserCache(t)
			folder := t.TempDir()
			writeFileAt(t, folder, "strict.go", "package sample\n// alpha beta\n")
			path := pinAcceleratedProviderForTest(t)
			search := func(scorer semanticModel) {
				t.Helper()
				output, err := seekWith(t, modelFactory(scorer), "alpha beta", folder)
				if err != nil || !strings.Contains(output, "strict.go") {
					t.Fatalf("output=%q err=%v, want the strict file", output, err)
				}
			}
			search(&hybridTestScorer{})
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("the build with a working model recorded a provider fault: %v", err)
			}
			failing := &hybridTestScorer{}
			test.fail(failing, fmt.Errorf("%s: %w", test.name, errDegenerateSemanticVector))
			observed := observeModel(failing)
			search(observed)
			if observed.embeds.Load() != 0 {
				t.Fatalf("the second search embedded %d batches, want the built index", observed.embeds.Load())
			}
			if record := readLateOnProviderRecord(path); record.faults != 1 {
				t.Fatalf("provider record=%+v, want one fault from the %s fallback", record, test.name)
			}
		})
	}
}

func TestRecordFaultOnlyActsOnProviderFaults(t *testing.T) {
	// Every fallback on the search path calls recordFault, so it decides
	// whether Seek records a wrong provider on an index that is already built.
	path := pinAcceleratedProviderForTest(t)
	future := &semanticModelFuture{}

	future.recordFault(errors.New("no space left on device"))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("an unrelated failure recorded a provider fault: %v", err)
	}
	future.recordFault(fmt.Errorf("scoring: %w", errDegenerateSemanticVector))
	if readLateOnProviderRecord(path).faults != 1 {
		t.Fatal("a provider fault on the search path was not recorded")
	}
}

// pinAcceleratedProviderForTest sets the state that a real selection leaves:
// the accelerated provider in use, and its verdict at a path in a temporary
// folder. It returns that path.
// TestRecheckVerdictMakesTheNextProcessMeasureAgain checks that the selection
// stores the verdict path. On a host whose probe keeps Core ML,
// TestProviderProbeStoresTheRuleVerdict checks the stored provider and path.
func pinAcceleratedProviderForTest(t *testing.T) string {
	t.Helper()
	verdict := filepath.Join(t.TempDir(), lateOnProviderVerdictFile)
	restoreProviderStateAfter(t)
	lateOnSelectedProvider.Store(lateOnAcceleratedProviderName)
	lateOnVerdictLocation.Store(verdict)
	return verdict
}

// restoreProviderStateAfter puts back the provider in use and the verdict
// path when the test ends. An atomic.Value cannot hold nil again, so a value
// that was not set becomes an empty string. Then
// rejectLateOnAcceleratedProvider finds no provider in use and no verdict
// path, as before the test.
func restoreProviderStateAfter(t *testing.T) {
	t.Helper()
	previousProvider := lateOnSelectedProvider.Load()
	previousLocation := lateOnVerdictLocation.Load()
	t.Cleanup(func() {
		lateOnSelectedProvider.Store(cmp.Or[any](previousProvider, ""))
		lateOnVerdictLocation.Store(cmp.Or[any](previousLocation, ""))
	})
}

func TestReadLateOnProviderRecordRejectsMalformedRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), lateOnProviderVerdictFile)
	if readLateOnProviderRecord(path).faults != 0 {
		t.Fatal("a missing record counted a fault")
	}
	now := time.Now().Unix()
	for _, stored := range []string{
		"trusted",
		"rejected",
		"",
		"recheck",
		"recheck 1",
		fmt.Sprintf("recheck not-a-number %d", now),
		fmt.Sprintf("recheck -3 %d", now),
		fmt.Sprintf("recheck 0 %d", now),
		"recheck 1 not-a-time",
	} {
		if err := os.WriteFile(path, []byte(stored+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := readLateOnProviderRecord(path).faults; got != 0 {
			t.Fatalf("record %q counted %d faults, want 0", stored, got)
		}
	}
	if err := os.WriteFile(path, fmt.Appendf(nil, "recheck 1 %d\n", now), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readLateOnProviderRecord(path).faults; got != 1 {
		t.Fatalf("counted %d faults, want 1", got)
	}
	// A lone old fault expires. So a host that saw one benign fault (a vector
	// whose norm cancels to zero) stops paying for a probe on every search.
	expired := time.Now().Add(-lateOnProviderFaultWindow - time.Hour).Unix()
	if err := os.WriteFile(path, fmt.Appendf(nil, "recheck 1 %d\n", expired), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readLateOnProviderRecord(path).faults; got != 0 {
		t.Fatalf("an expired fault counted %d, want 0", got)
	}
}

func TestLateOnProbeVerdict(t *testing.T) {
	// A provider that agrees on the fixed probe batch but fails on real work
	// must still be demoted. If a passing probe cleared the count, the two
	// records would alternate and the provider would stay in use. The wanted
	// records are literals: they pin the on-disk verdict format that a later
	// process of this binary reads.
	const at = 1_700_000_000
	fault := lateOnProviderRecord{faults: 1, at: at}
	for _, test := range []struct {
		name    string
		agree   bool
		prior   lateOnProviderRecord
		verdict string
		keep    bool
	}{
		{
			name:    "a passing probe keeps the fault and its time",
			agree:   true,
			prior:   fault,
			verdict: "recheck 1 1700000000",
			keep:    true,
		},
		{name: "a passing probe with no fault trusts", agree: true, verdict: "trusted", keep: true},
		{name: "a failing probe rejects", verdict: "rejected"},
		{name: "a failing probe after a fault rejects", prior: fault, verdict: "rejected"},
		{
			name:    "a passing probe keeps a peer's rejection",
			agree:   true,
			prior:   lateOnProviderRecord{verdict: lateOnVerdictRejected},
			verdict: "rejected",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			verdict, keep, reason := lateOnProbeVerdict(test.agree, "token 3 differs", test.prior)
			if verdict != test.verdict {
				t.Fatalf("verdict = %q, want %q", verdict, test.verdict)
			}
			if keep != test.keep {
				t.Fatalf("keep = %v, want %v", keep, test.keep)
			}
			if !test.agree && reason != "token 3 differs" {
				t.Fatalf("reason = %q, want the difference", reason)
			}
		})
	}
}

// TestProviderProbeStoresTheRuleVerdict runs the real provider probe with one
// fault on the record. The probe agrees on a host where Core ML gives correct
// output. It disagrees on a host where Core ML does not (macOS 15 ARM64, ONNX
// Runtime issue 32569). No peer process writes the record here, so selection
// keeps Core ML if and only if the probe agreed. The test gets the probe
// result from the selected provider. It requires the record that
// lateOnProbeVerdict must give for that result: the kept fault on the first
// kind of host, a rejection on the second. When the selection keeps Core ML,
// a second fault after it must demote Core ML in the same record. So the
// selection stored the provider and the path that the fault recording uses.
// On macOS 26 and later, the test also requires Core ML.
func TestProviderProbeStoresTheRuleVerdict(t *testing.T) {
	// The probe runs only with the automatic choice, so no pin may come from
	// the environment.
	t.Setenv(envProvider, "")
	restoreProviderStateAfter(t)
	rawModel, path := newModelWithVerdictPath(t)
	prior := lateOnProviderRecord{faults: 1, at: time.Now().Unix()}
	written := fmt.Sprintf("recheck 1 %d\n", prior.at)
	if err := os.WriteFile(path, []byte(written), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	lateOn, ok := rawModel.(*lateOnModel)
	if !ok {
		t.Fatalf("model type is %T, want *lateOnModel", rawModel)
	}
	if _, err := lateOn.semanticRowEncoder(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	provider := semanticProviderName()
	// The probe writes its record through a rename, so a probe that finished
	// leaves a new file. With no new file, the provider tells nothing about
	// the probe: the Core ML session failed, or the probe stopped early.
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Fatalf("no probe record was written; the selected provider is %q", provider)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(string(stored))
	// The records are literals, not a call to lateOnProbeVerdict or its
	// constants. So a fault in that rule, or another spelling of the on-disk
	// format, also fails this test.
	want := "rejected"
	if provider == lateOnAcceleratedProviderName {
		// Agreement after a fault keeps the count and its time.
		want = strings.TrimSpace(written)
	}
	t.Logf("the probe selected %q and stored %q", provider, got)
	if got != want {
		t.Fatalf("stored record = %q, want %q", got, want)
	}
	if provider == lateOnAcceleratedProviderName {
		rejectLateOnAcceleratedProvider("a fault after the selection")
		if stored, err := os.ReadFile(path); err != nil || strings.TrimSpace(string(stored)) != "rejected" {
			t.Fatalf("record after a second fault = %q (%v), want \"rejected\"", stored, err)
		}
	}
	// ONNX Runtime issue 32569 is a macOS 15 fault. On macOS 26 and later,
	// Core ML gives correct output. A probe that rejects it there is a defect:
	// every search would then use the CPU provider.
	if major := macOSMajorVersion(t); major >= 26 && provider != lateOnAcceleratedProviderName {
		t.Fatalf("the probe rejected Core ML on macOS %d and stored %q", major, got)
	}
}

// macOSMajorVersion returns the major macOS version of the host, from the
// same sysctl that the Core ML cache key reads.
func macOSMajorVersion(t *testing.T) int {
	t.Helper()
	product, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		t.Fatal(err)
	}
	major, err := strconv.Atoi(strings.SplitN(product, ".", 2)[0])
	if err != nil {
		t.Fatal(err)
	}
	return major
}

func TestRejectDoesNotDowngradeASettledRejection(t *testing.T) {
	path := pinAcceleratedProviderForTest(t)
	if err := os.WriteFile(path, []byte("rejected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rejectLateOnAcceleratedProvider("a later fault")
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(stored)) != "rejected" {
		t.Fatalf("a peer's settled rejection was downgraded to %q", string(stored))
	}
}

// TestRecheckVerdictMakesTheNextProcessMeasureAgain reads each stored record
// through the cached-verdict path of the selection. A trusted or rejected
// record decides the provider; any other record means measure again. The read
// must also store the verdict path, which the fault recording later uses.
func TestRecheckVerdictMakesTheNextProcessMeasureAgain(t *testing.T) {
	restoreProviderStateAfter(t)
	_, path := newModelWithVerdictPath(t)
	// The stored records are literals: they pin the on-disk verdict format
	// that a later process of this binary reads.
	for _, test := range []struct {
		stored string
		want   string
	}{
		{stored: "trusted", want: "trusted"},
		{stored: "rejected", want: "rejected"},
		// A recheck and an unreadable value both mean measure again, so one bad
		// batch cannot settle the question on its own.
		{stored: "recheck 1 1", want: ""},
		{stored: "something else", want: ""},
		{stored: "", want: ""},
	} {
		if err := os.WriteFile(path, []byte(test.stored+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		lateOnVerdictLocation.Store("")
		if got := cachedLateOnProviderVerdict(); got != test.want {
			t.Fatalf("stored %q gave %q, want %q", test.stored, got, test.want)
		}
		if got := lateOnVerdictLocation.Load(); got != path {
			t.Fatalf("the read stored the verdict path %v, want %s", got, path)
		}
	}
}

// newModelWithVerdictPath builds the model under a new cache and returns it
// with the path of the provider verdict.
func newModelWithVerdictPath(t *testing.T) (semanticModel, string) {
	t.Helper()
	t.Setenv("SEEK_CACHE_DIR", t.TempDir())
	built, err := newLateOnSemanticModel(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := built.Close(); err != nil {
			t.Errorf("close model: %v", err)
		}
	})
	directory, err := lateOnRunCoreMLCacheDirectory()
	if err != nil {
		t.Fatal(err)
	}
	return built, filepath.Join(directory, lateOnProviderVerdictFile)
}

// TestOverlayScanFaultIsRecorded searches a repository with no commit, so its
// vectors are an overlay only. The query token is zero. The overlay scan
// fails on degenerate output and records one provider fault.
func TestOverlayScanFaultIsRecorded(t *testing.T) {
	requireTools(t)
	setTestUserCache(t)
	repo := t.TempDir()
	initEmptyGitRepoNoRemoteAt(t, repo)
	writeFileAt(t, repo, "strict.go", "package sample\n// alpha beta\n")
	path := pinAcceleratedProviderForTest(t)
	search := func(scorer *hybridTestScorer) {
		t.Helper()
		output, err := seekWith(t, modelFactory(scorer), "alpha beta", repo)
		if err != nil || !strings.Contains(output, "strict.go") {
			t.Fatalf("output=%q err=%v, want the strict file", output, err)
		}
	}
	search(&hybridTestScorer{})
	search(&hybridTestScorer{queryVector: &semanticVector{}})
	if record := readLateOnProviderRecord(path); record.faults != 1 {
		t.Fatalf("provider record=%+v, want one fault from the overlay scan", record)
	}
}

// TestOneCommandRecordsOneProviderFault runs one model search whose vector
// build and ranking both give degenerate output: the command records one
// provider fault, not one per failure.
func TestOneCommandRecordsOneProviderFault(t *testing.T) {
	requireTools(t)
	setTestUserCache(t)
	folder := t.TempDir()
	writeFileAt(t, folder, "strict.go", "package sample\n// alpha beta\n")
	path := pinAcceleratedProviderForTest(t)
	degenerate := fmt.Errorf("both: %w", errDegenerateSemanticVector)
	scorer := observeModel(&hybridTestScorer{embedErr: degenerate, scoreErr: degenerate})
	output, err := seekWith(t, scorer.factory(), "alpha beta", folder)
	if err != nil || !strings.Contains(output, "strict.go") {
		t.Fatalf("output=%q err=%v, want the strict file", output, err)
	}
	if scorer.embeds.Load() == 0 || scorer.scores.Load() == 0 {
		t.Fatalf("embed calls=%d score calls=%d: both must fail", scorer.embeds.Load(), scorer.scores.Load())
	}
	if record := readLateOnProviderRecord(path); record.faults != 1 {
		t.Fatalf("provider record=%+v, want one fault for the command", record)
	}
}
