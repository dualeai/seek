//go:build cgo && darwin && arm64

package main

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	ort "github.com/yalue/onnxruntime_go"
)

const lateOnProviderHasAccelerator = true

// lateOnAcceleratedProviderName names the accelerated provider in logs and in
// the values of SEEK_PROVIDER. Change it when the provider options change
// meaning.
const lateOnAcceleratedProviderName = "coreml-mlprogram-static"

// lateOnCoreMLModelFolder is the external-data folder of the Core ML session
// (session.model_external_initializers_file_folder_path). ONNX Runtime then
// gives the graph the model path <folder>/virtual_model.onnx, for a path load
// and a byte load alike (core/session/inference_session.cc in ONNX Runtime
// 1.30.0). The Core ML provider names its folder in the model cache by a hash
// of that path (core/framework/model_metadef_id_generator.cc). So the folder
// name is the same for every spelling of the cache path. Else letter case, a
// firmlink, or a symbolic link would give a second name. A cache-hit session
// would then compile again in place inside the published compile. The
// model has no external data. A model with external data needs its real folder
// here, and its session then fails at once.
const lateOnCoreMLModelFolder = "seek"

// configureLateOnProvider adds the Core ML provider to options. It sets the
// model cache folder that the compile turn gives (lateOnCompileTurn.directory)
// and the fixed model folder name (lateOnCoreMLModelFolder). The CPU part of
// the session keeps one thread, so it ignores the CPU count of a call.
func configureLateOnProvider(options *ort.SessionOptions, _ int, cacheDirectory string) error {
	if err := configureLateOnCPUProvider(options, 1); err != nil {
		return err
	}
	if err := options.AddSessionConfigEntry("session.model_external_initializers_file_folder_path", lateOnCoreMLModelFolder); err != nil {
		return fmt.Errorf("set the Core ML model folder: %w", err)
	}
	providerOptions := lateOnCoreMLProviderOptions()
	providerOptions["ModelCacheDirectory"] = cacheDirectory
	if err := options.AppendExecutionProviderCoreMLV2(providerOptions); err != nil {
		return fmt.Errorf("enable Core ML: %w", err)
	}
	return nil
}

// lateOnCoreMLProviderOptions are the Core ML options. EnableOnSubgraphs keeps
// its default: the model has no If, Loop or Scan node, so setting it would
// change only the cache key.
func lateOnCoreMLProviderOptions() map[string]string {
	return map[string]string{
		"ModelFormat":              "MLProgram",
		"MLComputeUnits":           "ALL",
		"RequireStaticInputShapes": "1",
	}
}

// lateOnCoreMLKey is the Core ML cache key of this binary on this host,
// computed once per process. The ONNX Runtime version comes from the embedded
// manifest (semanticInferenceRuntime): ensureLateOnEnvironment loads that
// bundle, so it is the version that the loaded library reports. So the key
// reads no model and needs no loaded runtime, and the GC names the same folder
// (coreMLCacheNode).
var lateOnCoreMLKey = sync.OnceValue(func() string {
	return lateOnCoreMLCacheKey(semanticModelCompatibility, semanticInferenceRuntime(), lateOnCoreMLProviderOptions())
})

// lateOnRunCoreMLCacheDirectory returns the key folder of this binary
// (lateOnCoreMLKey). Three call sites need it on one cold start: the compile
// turn (beginLateOnCompile), the cached-verdict read, and the provider check.
func lateOnRunCoreMLCacheDirectory() (string, error) {
	return lateOnCoreMLCacheDirectoryForKey(lateOnCoreMLKey())
}

// Folders of the compiled Core ML models: reranker/coreml/<format>/<key>.
// Only this target compiles one, so the names live here.
const (
	lateOnCoreMLDir       = "coreml"
	lateOnCoreMLFormatDir = "mlprogram-static"
)

// lateOnCoreMLKeyDir is the folder of the compiled model of key.
func lateOnCoreMLKeyDir(cacheRoot, key string) string {
	return filepath.Join(cacheRoot, rerankerDir, lateOnCoreMLDir, lateOnCoreMLFormatDir, key)
}

// lateOnCoreMLCompiledPath is the published compile in the key folder keyDir
// (lateOnCoreMLCompiledDir).
func lateOnCoreMLCompiledPath(keyDir string) string {
	return filepath.Join(keyDir, lateOnCoreMLCompiledDir)
}

// coreMLCacheNode is the allow-list entry of the compiled Core ML model of this
// binary on this host: coreml/mlprogram-static/<lateOnCoreMLKey>. The key
// folder holds the verdict, compileLock (isLockFile), and the published compile
// (lateOnCoreMLCompiledDir). ONNX Runtime names the files of the compile, so
// the GC keeps it whole. A young compiled.tmp-* folder stays by the temp rule.
// When the provider check rejected the provider on this host, no search reads
// the compile (newLateOnRowEncoder takes the CPU provider). Then the GC removes
// the published compile and keeps the verdict and the lock file. The verdict
// stops a new probe on this host. A run that pins the provider (SEEK_PROVIDER)
// compiles again. The temp rule keeps its young compiled.tmp-* folder, so the
// GC of a peer does not remove it during the compile.
func coreMLCacheNode(cacheRoot string) (string, *cacheNode) {
	key := lateOnCoreMLKey()
	node := &cacheNode{folder: inCoreMLKey, names: map[string]*cacheNode{lateOnProviderVerdictFile: nil}}
	if readLateOnProviderRecord(filepath.Join(lateOnCoreMLKeyDir(cacheRoot, key), lateOnProviderVerdictFile)).verdict == lateOnVerdictRejected {
		node.temps = []string{lateOnCoreMLCompiledDir}
	} else {
		node.names[lateOnCoreMLCompiledDir] = nil
	}
	return lateOnCoreMLDir, cacheFolder(lateOnCoreMLFormatDir, cacheFolder(key, node))
}

// lateOnCoreMLCompiledDir is the published Core ML compile in the key folder
// (lateOnCoreMLKeyDir). A holder of compileLock compiles in a new folder
// compiled.tmp-<random>, the temporary shape that cacheTempBase reads. It
// publishes the folder with one rename (lateOnCompileTurn.end).
//
// ONNX Runtime treats a model as compiled when its output folder exists. It
// writes that folder in place with no lock, in ONNX Runtime 1.30.0 and 1.32.0:
//
//	core/providers/coreml/builders/model_builder.cc
//	core/providers/coreml/model/model.mm
//
// So a process that started during a peer's compile failed its Core ML
// session and used the CPU for its life. A compile that a crash stopped made
// every later process use the CPU until the key changed. ONNX Runtime now gets
// the published folder, which one rename made whole, or a folder that only its
// holder writes.
//
// TODO(https://github.com/microsoft/onnxruntime/issues/34565): when ONNX
// Runtime publishes its cache folder whole, remove the private folder, the
// sync, and the rename. Keep compileLock: it makes one process compile.
const lateOnCoreMLCompiledDir = "compiled"

// compileLock stops duplicate work: one process compiles the Core ML model of
// a key and checks the provider (beginLateOnCompile), and the others wait.
// After the wait, the holder looks for a published compile again: a peer that
// published leaves no work. Each holder compiles in a folder of its own
// (compiled.tmp-*) and publishes it with one rename. With two holders the
// rename of the second fails because compiled is not empty, and end removes
// its folder. Its holder takes no other lock. The lock is a regular file in the
// key folder: the macOS NFS client accepts a lock on a folder and locks
// nothing. Only this target compiles, so the row lives here.
var compileLock = declareLock(&fileLock{
	name: lockFile, folder: inCoreMLKey, rank: rankCompile,
	waitEX: "Waiting for another process to compile the Core ML model", poll: buildLockPollMax,
})

// lateOnCompileTurn is the Core ML model cache of one accelerated session
// (beginLateOnCompile).
type lateOnCompileTurn struct {
	key     string    // the key folder (lateOnRunCoreMLCacheDirectory)
	private string    // the compile folder of this process, while it holds hold
	hold    *lockHold // compileLock, while this process compiles
}

// beginLateOnCompile gives the Core ML model cache of the accelerated session.
// When the key folder holds a published compile, it returns that with no lock.
// Else it waits for compileLock, so one process on the host compiles and checks
// the provider while the others wait. It looks again after the wait: a peer can
// publish, or reject the provider, during it. The holder compiles in a new
// folder of its own, and end publishes it. Before, each process that started on
// a new key compiled and probed: tens of processes during one compile on a
// loaded host.
//
// The wait runs in the first-encoder build of the model, which builds with the
// command's context (lazy). The first interrupt or the end of the command ends
// the wait (beginWait), and the caller fails the encoder then. A lock error
// that is not "held" (a cache on a file system with no flock) returns. The
// caller then takes the CPU provider, as for any other cache error. A crash
// leaves its compiled.tmp-* folder, and the GC removes it after
// cacheTempMaxAge.
func beginLateOnCompile(ctx context.Context) (*lateOnCompileTurn, error) {
	key, err := lateOnRunCoreMLCacheDirectory()
	if err != nil {
		return nil, err
	}
	turn := &lateOnCompileTurn{key: key}
	if turn.published() {
		return turn, nil
	}
	hold, _, err := compileLock.wait(ctx, key, lockExclusive)
	if err != nil {
		return nil, err
	}
	defer hold.release()
	// A peer can publish, or reject the provider, during the wait. After a
	// rejection the caller reads the verdict and takes the CPU provider. A pin
	// of the accelerated provider ignores the verdict, so it still compiles.
	if turn.published() || (!lateOnAcceleratedPinned() && cachedLateOnProviderVerdict() == lateOnVerdictRejected) {
		return turn, nil
	}
	private, err := os.MkdirTemp(key, lateOnCoreMLCompiledDir+cacheTempInfix+"*")
	if err != nil {
		return nil, err
	}
	slog.Debug("Compiling the Core ML model", "path", private)
	turn.private, turn.hold = private, hold.move()
	return turn, nil
}

// lateOnAcceleratedPinned reports a pin of the accelerated provider
// (SEEK_PROVIDER).
func lateOnAcceleratedPinned() bool {
	forced, err := lateOnForcedProvider()
	return err == nil && forced == lateOnAcceleratedProviderName
}

// published reports whether the key folder holds a published compile.
func (turn *lateOnCompileTurn) published() bool {
	info, err := os.Lstat(lateOnCoreMLCompiledPath(turn.key))
	return err == nil && info.IsDir()
}

// directory is the ModelCacheDirectory of the session: the compile folder of
// this process while it holds compileLock, else the published compile.
func (turn *lateOnCompileTurn) directory() string {
	if turn.private != "" {
		return turn.private
	}
	return lateOnCoreMLCompiledPath(turn.key)
}

// end ends the turn of the lock holder: publish, then release. For a turn
// with no lock, and on a second call, it does nothing.
func (turn *lateOnCompileTurn) end(publish bool) {
	turn.publish(publish)
	turn.release()
}

// publish ends the compile of the lock holder and keeps compileLock. With
// publish, it syncs the compile folder and renames it to compiled. The caller
// sets publish only when the provider check kept the accelerated session, so
// no process builds a session that a check rejected. Else, or when a step
// fails, it removes the folder. The rename of a second holder fails, because
// compiled is not empty. It reports whether this turn published. After it,
// directory names the published compile.
//
// The caller publishes after the provider check, so the verdict is on disk
// first. A waiter runs no second check when the holder wrote "trusted" or
// "rejected". A pinned holder, a check that did not finish, or a "recheck"
// verdict writes neither, and each waiter then checks the provider. The session
// of this process keeps working after the rename or the removal. ONNX Runtime
// opens no cache path after the session exists (model/model.mm in ONNX Runtime
// 1.30.0). TestFirstCoreMLCompileWaitsAndPublishesWhole moves the folder of a
// live session.
func (turn *lateOnCompileTurn) publish(publish bool) bool {
	if turn == nil || turn.hold == nil || turn.private == "" {
		return false
	}
	target := lateOnCoreMLCompiledPath(turn.key)
	var err error
	if publish {
		if err = syncLateOnCompile(turn.private); err == nil {
			err = os.Rename(turn.private, target)
		}
	}
	published := publish && err == nil
	if published {
		slog.Debug("Published the Core ML model", "path", target)
	} else {
		_ = os.RemoveAll(turn.private)
		slog.Debug("Removed the private Core ML compile", "path", turn.private, "error", err)
	}
	turn.private = ""
	return published
}

// release releases compileLock of the holder. For a turn with no lock it does
// nothing.
func (turn *lateOnCompileTurn) release() {
	if turn == nil || turn.hold == nil {
		return
	}
	turn.hold.release()
	turn.hold = nil
}

// syncLateOnCompile orders the files of a finished compile on the disk before
// the rename publishes them. It runs syncFileData on each file and folder.
// Then one syncFileBarrier on the folder keeps the rename behind them. After a
// power loss a published compile is whole, or there is none and the next
// holder compiles again. A trusted verdict never uses a compile with lost data.
func syncLateOnCompile(dir string) error {
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		return syncFileData(file)
	})
	if err != nil {
		return err
	}
	root, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return syncFileBarrier(root)
}

// lateOnCoreMLCacheDirectoryForKey returns the folder of key. It makes the
// folder on each call (mkdirCache), so a folder that another process removed
// is made again.
func lateOnCoreMLCacheDirectoryForKey(key string) (string, error) {
	cacheRoot, err := seekUserCacheRoot()
	if err != nil {
		return "", err
	}
	directory := lateOnCoreMLKeyDir(cacheRoot, key)
	if err := mkdirCache(directory, 0o700); err != nil {
		return "", fmt.Errorf("create Core ML model cache: %w", err)
	}
	return directory, nil
}

// lateOnHostOSBuild reports the macOS product version and kernel build. The
// Core ML compiler ships with the operating system, so an update can change
// both the compiled model and whether the provider is trustworthy. ONNX Runtime
// reuses a cached compiled model whenever the file exists, so the key must
// carry the build. An unreadable value degrades to "unknown", which keeps one
// shared key rather than failing the search.
func lateOnHostOSBuild() string {
	product, productErr := unix.Sysctl("kern.osproductversion")
	build, buildErr := unix.Sysctl("kern.osversion")
	if productErr != nil || buildErr != nil {
		return "unknown"
	}
	return product + "-" + build
}

// lateOnCoreMLCacheKey names the compiled model. It hashes what decides the
// compiled model. That is the model identity (semanticModelCompatibility names
// the embedded model and tokenizer) and the ONNX Runtime version. It is also
// the operating system build, and the provider options in key order. It also
// hashes the model folder name (lateOnCoreMLModelFolder), which names the
// folder of ONNX Runtime inside a published compile. ONNX Runtime reuses a
// compiled model by folder and never compares its weights, so the identity must
// be exact. The option count comes before the options, so the option list and
// the later fields cannot trade bytes. The tag names the layout of the key
// folder (lateOnCoreMLCompiledDir): change it when the layout changes.
func lateOnCoreMLCacheKey(modelIdentity, runtimeVersion string, providerOptions map[string]string) string {
	k := newCacheKey("seek-coreml-cache-v4").add(runtimeVersion, lateOnHostOSBuild()).addUint(uint64(len(providerOptions)))
	for _, key := range slices.Sorted(maps.Keys(providerOptions)) {
		k.add(key, providerOptions[key])
	}
	return k.add(lateOnCoreMLModelFolder, modelIdentity).hex(16)
}

// lateOnProbeSession runs the fixed probe batch through one session and hands
// the output to consume. The output is only valid inside the call, matching the
// pattern lateOnStaticRowEncoder.Run already uses. One probe output is 3 MB, so
// a caller that compares two providers should copy the first and read the
// second through this.
func lateOnProbeSession(
	ctx context.Context,
	pool *lateOnStaticRowEncoder,
	session *ort.DynamicAdvancedSession,
	ids []int64,
	attention []int64,
	consume func([]float32) error,
) error {
	// Borrow from the encoder's tensor pool. The probe runs twice and each
	// output is 3 MB. Its own outputs would make 6 MB of garbage, and the
	// encoder would allocate its first output again on the first real batch.
	// takeOutput needs no session, only the pool fields.
	output, err := pool.takeOutput()
	if err != nil {
		return fmt.Errorf("create probe output: %w", err)
	}
	defer pool.releaseOutput(output)
	if err := runLateOnSessionRows(
		ctx,
		session,
		ids,
		attention,
		output,
	); err != nil {
		return err
	}
	rows := semanticModelBatchRows * lateOnSequenceLength * semanticEmbeddingDimensions
	return consume(output.GetData()[:rows])
}

// lateOnRunProbe runs the fixed probe batch and returns a copy of every row.
func lateOnRunProbe(
	ctx context.Context,
	pool *lateOnStaticRowEncoder,
	session *ort.DynamicAdvancedSession,
	ids []int64,
	attention []int64,
) ([]float32, error) {
	var copied []float32
	err := lateOnProbeSession(ctx, pool, session, ids, attention, func(output []float32) error {
		copied = append([]float32(nil), output...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return copied, nil
}

// lateOnVerdictRecheck, lateOnVerdictFaultsBeforeRejection and
// lateOnProviderFaultWindow complete the on-disk record format whose two shared
// spellings semantic_encoder.go declares. They live here because this file
// holds the only parser and the only writer. Do not move them beside those
// two. That file also compiles where no accelerator exists, and there these
// three are unused. A second accelerated target would need a file tagged for
// both targets, not the shared encoder.

// lateOnVerdictRecheck records real work that produced unusable output the
// fixed probe batch does not reproduce. The record reads "recheck <count>
// <unix-seconds>", where the time is when the count last changed. One is
// evidence, not proof: normalizeSemanticVector also rejects a vector whose norm
// cancels exactly, which a healthy provider can produce. The next process
// measures again rather than trusting one sample.
//
// The count must survive a passing probe. Else a provider that agrees on the
// probe and fails on real work would alternate between the two records
// forever, and never get a demotion. The continuous guards would then report
// the same fault on every build, and nothing would change.
const lateOnVerdictRecheck = "recheck"

// lateOnVerdictFaultsBeforeRejection is how many recorded faults stop this
// host from using the accelerated provider. A command records at most one
// (semanticModelFuture.recordFault).
const lateOnVerdictFaultsBeforeRejection = 2

// lateOnProviderFaultWindow is how long one fault stays on the record. Two
// faults inside it demote the provider. A lone fault outside it expires. So a
// host that saw one benign fault (a vector whose norm cancels to zero) returns
// to the cached-verdict path. It then does not pay a second session and two
// full batches on every search.
const lateOnProviderFaultWindow = 7 * 24 * time.Hour

// lateOnProviderVerdictFile names the cached probe result. It is in the Core
// ML model cache directory. The key of that directory covers the model
// identity, the ONNX Runtime version, the provider options and the operating
// system build. So the verdict expires when any of those change.
const lateOnProviderVerdictFile = "provider-verdict"

// lateOnVerdictLocation holds the path of the verdict for the provider in use.
// rejectLateOnAcceleratedProvider runs long after selection, after a vector
// build, scan, or ranking fault (semanticModelFuture.recordFault). Selection
// stores the path, so rejectLateOnAcceleratedProvider does not compute it
// again. An empty value means that selection read no verdict in this process
// (a pinned provider), so there is nothing to reject.
var lateOnVerdictLocation atomic.Value

// rejectLateOnAcceleratedProvider records that the accelerated provider
// produced unusable output on real work.
//
// It does NOT demote on the first fault. One fault writes a counted recheck,
// and the next process measures again. One sample is not proof:
// normalizeSemanticVector also rejects a vector whose norm cancels to zero,
// which a healthy provider can produce. A second fault inside
// lateOnProviderFaultWindow writes the demotion. Only then does the next
// process take the CPU provider without an accelerated session.
//
// It acts only when the accelerated provider is the one in use. It never
// changes a demotion that a peer process already wrote, and it never fails a
// search.
func rejectLateOnAcceleratedProvider(reason string) {
	if semanticProviderName() != lateOnAcceleratedProviderName {
		return
	}
	path, ok := lateOnVerdictLocation.Load().(string)
	if !ok || path == "" {
		return
	}
	// One fault asks for another measurement. A second one, after a probe
	// that passed in between, shows a provider that agrees on the probe batch
	// and fails on real work. So demote it for good.
	record := readLateOnProviderRecord(path)
	if record.verdict == lateOnVerdictRejected {
		// A peer process already settled this. Rewriting the record would
		// downgrade its demotion to a first fault.
		return
	}
	// Read and write are not one step. Two searches that fault at the same
	// moment both read the same count and both write one more. The record then
	// goes up by one, not two, and the demotion needs one more fault. Faults
	// are rare and the window is a week, so the cost is a delay, never a wrong
	// demotion. So this path takes no lock: a reader always sees a whole
	// record, because each write is a rename (writeLateOnProviderVerdict).
	faults := record.faults + 1
	verdict := fmt.Sprintf("%s %d %d", lateOnVerdictRecheck, faults, time.Now().Unix())
	if faults >= lateOnVerdictFaultsBeforeRejection {
		verdict = lateOnVerdictRejected
	}
	slog.Debug(
		"Recorded a semantic provider fault",
		"provider", lateOnAcceleratedProviderName,
		"verdict", verdict,
		"reason", reason,
	)
	writeLateOnProviderVerdict(path, verdict)
}

// lateOnProviderRecord is a parsed verdict file. A settled verdict fills
// verdict and leaves faults at zero; a counted recheck does the opposite. A
// missing, malformed or expired record is the zero value, which means "measure
// again".
type lateOnProviderRecord struct {
	verdict string
	faults  int
	at      int64
}

// readLateOnProviderRecord reads and parses the verdict file once, and is the
// only place that parses it. One reader serves every caller, so each caller
// reads the same record format.
//
// A fault older than lateOnProviderFaultWindow expires. So one benign fault
// does not cost a probe on every search forever.
func readLateOnProviderRecord(path string) lateOnProviderRecord {
	stored, err := os.ReadFile(path)
	if err != nil {
		return lateOnProviderRecord{}
	}
	fields := strings.Fields(string(stored))
	if len(fields) == 0 {
		return lateOnProviderRecord{}
	}
	switch fields[0] {
	case lateOnVerdictTrusted, lateOnVerdictRejected:
		return lateOnProviderRecord{verdict: fields[0]}
	case lateOnVerdictRecheck:
	default:
		return lateOnProviderRecord{}
	}
	if len(fields) != 3 {
		return lateOnProviderRecord{}
	}
	faults, err := strconv.Atoi(fields[1])
	if err != nil || faults < 1 {
		return lateOnProviderRecord{}
	}
	seconds, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return lateOnProviderRecord{}
	}
	if time.Since(time.Unix(seconds, 0)) > lateOnProviderFaultWindow {
		return lateOnProviderRecord{}
	}
	return lateOnProviderRecord{faults: faults, at: seconds}
}

// cachedLateOnProviderVerdict reads a recorded verdict. The cache key
// depends only on the model identity, the provider options, the ONNX Runtime
// version and the operating system build (lateOnCoreMLKey). So this needs no
// session and no loaded runtime. It runs before the accelerated session
// exists, so a rejected host does not compile and destroy a Core ML model on
// every run.
func cachedLateOnProviderVerdict() string {
	directory, err := lateOnRunCoreMLCacheDirectory()
	if err != nil {
		return ""
	}
	path := filepath.Join(directory, lateOnProviderVerdictFile)
	lateOnVerdictLocation.Store(path)
	// A recheck, or anything unreadable, means measure again.
	return readLateOnProviderRecord(path).verdict
}

// verifyLateOnAcceleratedProvider reports whether selection keeps the
// accelerated session. It keeps it when the session agrees with the CPU
// provider on the fixed probe batch and no peer process rejected it.
//
// ONNX Runtime 1.30.0 returns wrong FP16 output from the Core ML MLProgram path
// on macOS 15 ARM64: https://github.com/microsoft/onnxruntime/issues/32569. The
// session still builds and reports no error, so only its numbers show the
// fault. A comparison with the CPU provider on this host needs no stored
// reference vector. Such a vector would need an update whenever the model, the
// tokenizer or the run time changes.
//
// No branch here selects a provider from the operating system version. The
// version and build enter the cache key only, through lateOnHostOSBuild, so a
// system update makes this measure again rather than deciding the answer.
//
// Agreement does not always write "trusted": lateOnProbeVerdict gives the
// record to store.
func verifyLateOnAcceleratedProvider(
	ctx context.Context,
	pool *lateOnStaticRowEncoder,
	modelPath string,
	accelerated *ort.DynamicAdvancedSession,
) (bool, string, error) {
	directory, err := lateOnRunCoreMLCacheDirectory()
	if err != nil {
		return true, "", err
	}
	verdictPath := filepath.Join(directory, lateOnProviderVerdictFile)
	lateOnVerdictLocation.Store(verdictPath)
	// This read is not the one that cachedLateOnProviderVerdict did. During a
	// Core ML compile, a peer process can finish its own check and record a
	// verdict. Using that verdict saves a second probe.
	switch readLateOnProviderRecord(verdictPath).verdict {
	case lateOnVerdictTrusted:
		return true, "cached verdict", nil
	case lateOnVerdictRejected:
		return false, "cached verdict", nil
	}
	ids, attention := lateOnProbeRows()
	acceleratedOutput, err := lateOnRunProbe(ctx, pool, accelerated, ids, attention)
	if err != nil {
		return true, "", fmt.Errorf("probe the accelerated provider: %w", err)
	}
	reference, err := newLateOnStaticSession(modelPath, func(options *ort.SessionOptions) error {
		// The probe is one call while the user waits, so it uses the
		// interactive thread count. On a single thread, the reference is
		// slower than the provider it judges.
		if err := configureLateOnCPUProvider(
			options,
			lateOnCPUInteractiveThreads(runtime.GOMAXPROCS(0)),
		); err != nil {
			return err
		}
		// This session runs once and is destroyed. Its arena would keep the
		// activation memory of a full batch (measured at about 617 MiB) for
		// the life of the process. These hosts then do all their real work
		// through the accelerator and would never grow such an arena.
		if err := options.SetCpuMemArena(false); err != nil {
			return fmt.Errorf("disable the reference CPU arena: %w", err)
		}
		return options.SetMemPattern(false)
	})
	if err != nil {
		return true, "", fmt.Errorf("build the reference session: %w", err)
	}
	// Compare the reference output in place. Copying it would hold a second
	// 3 MB batch alongside the accelerated one for no gain.
	agree, difference := false, ""
	err = lateOnProbeSession(ctx, pool, reference, ids, attention, func(output []float32) error {
		agree, difference = lateOnOutputsAgree(acceleratedOutput, output)
		return nil
	})
	// Release the reference session before the caller measures free memory for
	// its inference concurrency budget.
	closeErr := reference.Destroy()
	if err != nil {
		return true, "", fmt.Errorf("probe the reference provider: %w", err)
	}
	if closeErr != nil {
		return true, "", fmt.Errorf("release the reference session: %w", closeErr)
	}
	// Read the record again here, not at the top. A peer process can record a
	// fault or a rejection while the two probes and the session build run. That
	// record must survive this write. A peer record that lands between this
	// read and the rename is lost, as in rejectLateOnAcceleratedProvider. That
	// costs a delay: the next faults record it again.
	prior := readLateOnProviderRecord(verdictPath)
	verdict, keep, reason := lateOnProbeVerdict(agree, difference, prior)
	writeLateOnProviderVerdict(verdictPath, verdict)
	// Release the probe's own garbage now. The index build samples free memory
	// after this returns, to size its inference concurrency. Probe buffers
	// still held would make that reading low, and the free memory would then
	// rise under it. Two output batches plus one copy is about 9 MiB, against
	// a probe that already cost a session build and two inferences.
	runtime.GC()
	return keep, reason, nil
}

// lateOnProbeVerdict gives the record that the provider probe stores, whether
// selection keeps the accelerated provider, and the reason to log. It uses
// the probe result and the record on disk before the write. It reads and
// writes nothing. So a test can check the rule on every host that builds this
// file, whatever the probe result on that host.
//
// Disagreement rejects the provider, and the difference is the reason.
// Agreement with no fault on the record trusts it. Agreement after a fault
// keeps the count. Without the count, a provider that passes the probe batch
// and fails on real work never gets a demotion. It also keeps the original
// timestamp. A new timestamp would start the window again on every passing
// probe. The count would then never expire, and this host would probe on
// every search. Agreement after a peer process rejected the provider keeps the
// rejection, as rejectLateOnAcceleratedProvider does. That peer saw two faults
// on real work or a probe that disagreed, and one passing probe clears
// neither. Selection keeps the provider only when the record is not a
// rejection.
func lateOnProbeVerdict(
	agree bool,
	difference string,
	prior lateOnProviderRecord,
) (verdict string, keep bool, reason string) {
	if !agree {
		return lateOnVerdictRejected, false, difference
	}
	if prior.verdict == lateOnVerdictRejected {
		return lateOnVerdictRejected, false, "a peer process rejected the provider during the probe"
	}
	if prior.faults > 0 {
		return fmt.Sprintf("%s %d %d", lateOnVerdictRecheck, prior.faults, prior.at), true,
			"matches the CPU provider after an earlier fault"
	}
	return lateOnVerdictTrusted, true, "matches the CPU provider"
}

// writeLateOnProviderVerdict stores the verdict beside the compiled model.
// Processes write it with no lock, so each write has its own temporary file
// (writeCacheFile). A write failure only costs the next process another
// probe, so it never fails the search.
func writeLateOnProviderVerdict(path string, verdict string) {
	if err := writeCacheFile(filepath.Dir(path), filepath.Base(path), verdict+"\n"); err != nil {
		slog.Debug("Could not record the semantic provider verdict", "error", err)
	}
}
