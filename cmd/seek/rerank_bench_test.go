//go:build cgo && (darwin || linux) && (amd64 || arm64)

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// seekBenchmarkBinaryEnv names the seek executable that BenchmarkCLIProcess
// runs (make test-bench builds it).
const seekBenchmarkBinaryEnv = "SEEK_BENCH_BINARY"

// The benchmarks store their last results here, so the compiler keeps each
// timed call.
var (
	benchmarkLateOnScores    []float32
	benchmarkLateOnInputIDs  []int64
	benchmarkLateOnAttention []int64
	benchmarkLateOnScoreMask [][]bool
)

// BenchmarkCLIProcess times the production executable on 256 files. It times
// a lexical-only search and a search that gives the model no text. It times
// descriptions on a first use and with a provider check. It also times warm
// descriptions: with the default context, with -C 0, and with vector hits.
func BenchmarkCLIProcess(b *testing.B) {
	binary := seekBenchmarkBinary(b)
	requireTools(b)

	root := b.TempDir()
	fixture := filepath.Join(root, "fixture")
	lexicalCache := filepath.Join(root, "lexical-cache")
	semanticCache := filepath.Join(root, "semantic-cache")
	// Write 256 files, twice the model batch: every file holds a query word,
	// and five hold all three.
	for i := range 256 {
		terms := []string{"parse", "request", "handler"}
		if i >= 5 {
			terms = terms[i%len(terms) : i%len(terms)+1]
		}
		writeFileAt(
			b,
			fixture,
			fmt.Sprintf("candidate_%02d.go", i),
			fmt.Sprintf(
				"package fixture\n\n// %s\nfunc candidate%d() {}\n",
				strings.Join(terms, " "),
				i,
			),
		)
	}

	const queryText = "parse request handler"
	lexicalArgs := []string{"--lexical-only", queryText, fixture}
	// RerankIneligibleWarm times a strict search in the cache that holds
	// vectors. A query of punctuation only gives the model no text (the
	// querySupport rows T36 and T41). So the command starts no model. It
	// matches the "()" of every fixture function.
	ineligibleArgs := []string{`\(\)`, fixture}
	if plan, err := planQuery(ineligibleArgs[0], semanticSearch); err != nil || plan.model != nil {
		b.Fatalf("%q plans a model route: model=%t err=%v", ineligibleArgs[0], plan.model != nil, err)
	}
	eligibleArgs := []string{queryText, fixture}
	eligibleDisplayContextZeroArgs := []string{"-C", "0", queryText, fixture}
	// The strict query matches only candidate_00.go. Semantic retrieval can
	// add files before the final scoring.
	semanticExpansionArgs := []string{"candidate0 candidate_00", fixture}

	// Keep the lexical-only no-model check in its own cache, so the semantic
	// data that default searches build cannot reach it.
	output, err := runSeekBenchmarkCommand(
		b.Context(), binary, lexicalCache, fixture, lexicalArgs, false,
	)
	if err != nil || len(output) == 0 {
		b.Fatalf("warm seek %q: output=%q err=%v", lexicalArgs, output, err)
	}
	bundle, err := lateOnRuntimeForPlatform()
	if err != nil {
		b.Fatal(err)
	}
	for _, dir := range []string{lateOnModelDir(lexicalCache), lateOnRuntimeDir(lexicalCache, bundle)} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			b.Fatalf("lexical-only search initialized the re-ranker at %s: %v", dir, err)
		}
	}
	output, err = runSeekBenchmarkCommand(
		b.Context(), binary, semanticCache, fixture, ineligibleArgs, false,
	)
	if err != nil || len(output) == 0 {
		b.Fatalf("warm seek %q: output=%q err=%v", ineligibleArgs, output, err)
	}
	probeArgs := append([]string{"--verbose"}, eligibleArgs...)
	output, err = runSeekBenchmarkCommand(
		b.Context(),
		binary,
		semanticCache,
		fixture,
		probeArgs,
		false,
	)
	if err != nil || len(output) == 0 || bytes.Contains(output, []byte("Re-ranking failed")) {
		b.Fatalf("warm seek %q: output=%q err=%v", probeArgs, output, err)
	}
	semanticExpansionProbeArgs := append([]string{"--verbose"}, semanticExpansionArgs...)
	output, err = runSeekBenchmarkCommand(
		b.Context(),
		binary,
		semanticCache,
		fixture,
		semanticExpansionProbeArgs,
		false,
	)
	if err != nil || len(output) == 0 || bytes.Contains(output, []byte("Re-ranking failed")) {
		b.Fatalf("warm seek %q: output=%q err=%v", semanticExpansionProbeArgs, output, err)
	}

	b.Run("LexicalOnlyWarm", func(b *testing.B) {
		for b.Loop() {
			mustRunSeekBenchmark(b, binary, lexicalCache, fixture, lexicalArgs)
		}
	})
	b.Run("RerankIneligibleWarm", func(b *testing.B) {
		for b.Loop() {
			mustRunSeekBenchmark(b, binary, semanticCache, fixture, ineligibleArgs)
		}
	})
	b.Run("RerankEligibleFirstUse", func(b *testing.B) {
		for b.Loop() {
			b.StopTimer()
			// Remove the extracted run time and the unpacked model, which is
			// what "first use" measures. Keep reranker/coreml: it holds the
			// compiled Core ML model and the provider verdict. A new compile in
			// each iteration would measure the Core ML compiler, not Seek.
			if _, err := os.Stat(lateOnModelDir(semanticCache)); err != nil {
				b.Fatalf("no unpacked model to remove: %v", err)
			}
			entries, err := os.ReadDir(filepath.Join(semanticCache, rerankerDir))
			if err != nil {
				b.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Name() == "coreml" {
					continue
				}
				if err := os.RemoveAll(filepath.Join(semanticCache, rerankerDir, entry.Name())); err != nil {
					b.Fatal(err)
				}
			}
			for _, dir := range []string{lateOnModelDir(semanticCache), lateOnRuntimeDir(semanticCache, bundle)} {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					b.Fatalf("the first use keeps %s: %v", dir, err)
				}
			}
			b.StartTimer()
			mustRunSeekBenchmark(b, binary, semanticCache, fixture, eligibleArgs)
		}
	})
	b.Run("RerankEligibleProviderCheck", func(b *testing.B) {
		// RerankEligibleFirstUse keeps the compiled Core ML model, and the
		// provider verdict is in the same folder, so that case never runs the
		// provider check. Remove the verdict alone to measure the check: a
		// second session on the reference provider and one batch through each.
		// No other benchmark measures this cost.
		for b.Loop() {
			b.StopTimer()
			if removed := removeProviderVerdicts(b, semanticCache); removed == 0 && lateOnProviderHasAccelerator {
				b.Fatal("no provider verdict to remove, so the search would run no provider check")
			}
			b.StartTimer()
			mustRunSeekBenchmark(b, binary, semanticCache, fixture, eligibleArgs)
		}
	})
	b.Run("RerankEligibleWarm", func(b *testing.B) {
		for b.Loop() {
			mustRunSeekBenchmark(b, binary, semanticCache, fixture, eligibleArgs)
		}
	})
	b.Run("RerankEligibleWarmDisplayContextZero", func(b *testing.B) {
		for b.Loop() {
			mustRunSeekBenchmark(b, binary, semanticCache, fixture, eligibleDisplayContextZeroArgs)
		}
	})
	b.Run("RerankSemanticExpansionWarm", func(b *testing.B) {
		for b.Loop() {
			mustRunSeekBenchmark(b, binary, semanticCache, fixture, semanticExpansionArgs)
		}
	})
}

func BenchmarkLateOnModelStartup_WarmRuntime(b *testing.B) {
	b.Setenv("SEEK_CACHE_DIR", b.TempDir())
	warm, err := newLateOnSemanticModel(b.Context())
	if err != nil {
		b.Fatal(err)
	}
	if err := warm.Close(); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		scorer, err := newLateOnSemanticModel(b.Context())
		if err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		closeErr := scorer.Close()
		b.StartTimer()
		if closeErr != nil {
			b.Fatal(closeErr)
		}
	}
}

func BenchmarkLateOnScoring_Top20(b *testing.B) {
	benchmarkLateOnScoring(b, 20)
}

func BenchmarkLateOnScoring_FullBatch(b *testing.B) {
	benchmarkLateOnScoring(b, semanticModelBatchRows)
}

func benchmarkLateOnScoring(b *testing.B, documentCount int) {
	b.Setenv("SEEK_CACHE_DIR", b.TempDir())
	scorer, err := newLateOnSemanticModel(b.Context())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := scorer.Close(); err != nil {
			b.Errorf("close scorer: %v", err)
		}
	})

	documents := lateOnBenchmarkDocuments(documentCount)
	const modelQuery = "find the request parser and handler"
	scores, err := scoreWithTestSemanticEmbedder(b.Context(), scorer, modelQuery, documents)
	if err != nil || len(scores) != len(documents) {
		b.Fatalf("warm scorer: scores=%d err=%v", len(scores), err)
	}
	benchmarkLateOnScores = scores

	b.ReportAllocs()
	for b.Loop() {
		benchmarkLateOnScores, err = scoreWithTestSemanticEmbedder(
			b.Context(),
			scorer,
			modelQuery,
			documents,
		)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSemanticModelPass100k measures the production indexing scheduler
// with a fixed set of prepared model rows. Each pass gets the live resources of
// a command and the model's call cost. So the calls wait at the CPU gate, as
// in a build. Setup, model creation, and one warm provider call stay outside
// the timer. The timed pass includes input packing, model inference, and the
// production fine vector calculation.
func BenchmarkSemanticModelPass100k(b *testing.B) {
	b.Setenv("SEEK_CACHE_DIR", b.TempDir())
	scorer, err := newLateOnSemanticModel(b.Context())
	if err != nil {
		b.Fatal(err)
	}
	embedder := scorer
	b.Cleanup(func() {
		if err := scorer.Close(); err != nil {
			b.Errorf("close scorer: %v", err)
		}
	})

	const rowCount = 100_000
	units := make([]semanticUnit, rowCount)
	modelInputs := make([]int, rowCount*lateOnSequenceLength)
	for row := range units {
		modelInput := modelInputs[row*lateOnSequenceLength : (row+1)*lateOnSequenceLength]
		modelInput[0] = lateOnCLSTokenID
		for index := 1; index < len(modelInput)-1; index++ {
			modelInput[index] = 100 + (row*17+index*31)%49_000
		}
		modelInput[len(modelInput)-1] = lateOnSEPTokenID
		units[row] = semanticUnit{row: uint64(row), modelInput: modelInput}
	}
	if vectors, err := embedder.EmbedSemanticUnits(b.Context(), units[:semanticModelBatchRows]); err != nil ||
		len(vectors) != semanticModelBatchRows {
		b.Fatalf("warm semantic model: vectors=%d error=%v", len(vectors), err)
	}
	callCPUs := embedder.SemanticCallCPUs(b.Context())

	for b.Loop() {
		b.StopTimer()
		batchCount := (len(units) + semanticModelBatchRows - 1) / semanticModelBatchRows
		batches := make(chan semanticBuildBatch, batchCount)
		for sequence := range batchCount {
			start := sequence * semanticModelBatchRows
			end := min(start+semanticModelBatchRows, len(units))
			batches <- semanticBuildBatch{units: units[start:end]}
		}
		close(batches)
		encoded := make(chan semanticEncodedBatch)
		ctx, cancel := context.WithCancel(b.Context())
		resources := liveSearchResources().withModelCallCost(callCPUs)
		b.StartTimer()
		go encodeSemanticBatches(ctx, embedder, batches, encoded, cancel, resources)
		completed := 0
		var modelErr error
		for batch := range encoded {
			completed += len(batch.embeddings)
			if modelErr == nil && batch.err != nil {
				modelErr = batch.err
			}
		}
		b.StopTimer()
		cancel()
		if modelErr != nil {
			b.Fatal(modelErr)
		}
		if completed != rowCount {
			b.Fatalf("completed model rows=%d, want %d", completed, rowCount)
		}
		b.StartTimer()
	}
}

func BenchmarkLateOnDocumentTokenization_Top20Truncated(b *testing.B) {
	benchmarkLateOnDocumentTokenization(b, 20)
}

func BenchmarkLateOnDocumentTokenization_FullBatchTruncated(b *testing.B) {
	benchmarkLateOnDocumentTokenization(b, semanticModelBatchRows)
}

func benchmarkLateOnDocumentTokenization(b *testing.B, documentCount int) {
	tokenizer, punctuation := openLateOnTestTokenizer(b)
	documents := lateOnBenchmarkTruncatedDocuments(documentCount)
	// A limit far above one model row gives the document's full token count.
	encoded, err := encodeLateOnDocument(tokenizer, documents[0], 1<<20)
	if err != nil {
		b.Fatal(err)
	}
	if len(encoded) <= lateOnSequenceLength {
		b.Fatalf("benchmark document has %d tokens; want more than %d", len(encoded), lateOnSequenceLength)
	}

	benchmarkLateOnInputIDs, benchmarkLateOnAttention, benchmarkLateOnScoreMask, err =
		tokenizeLateOnDocuments(
			b.Context(),
			tokenizer,
			punctuation,
			documents,
		)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(documents) * len(documents[0].Text)))
	b.ReportAllocs()
	for b.Loop() {
		benchmarkLateOnInputIDs, benchmarkLateOnAttention, benchmarkLateOnScoreMask, err =
			tokenizeLateOnDocuments(
				b.Context(),
				tokenizer,
				punctuation,
				documents,
			)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLateOnRuntimeCache(b *testing.B) {
	bundle, err := lateOnRuntimeForPlatform()
	if err != nil {
		b.Fatal(err)
	}

	b.Run("Cold", func(b *testing.B) {
		cache := b.TempDir()
		b.Setenv("SEEK_CACHE_DIR", cache)
		b.ReportAllocs()
		for b.Loop() {
			b.StopTimer()
			if err := os.RemoveAll(filepath.Join(cache, rerankerDir)); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			path, err := ensureLateOnRuntime(bundle)
			if err != nil {
				b.Fatalf("cold runtime: %v", err)
			}
			b.StopTimer()
			// The cache held no runtime, so a file at path is a new install.
			if _, err := os.Stat(path); err != nil {
				b.Fatalf("cold runtime not installed: %v", err)
			}
			b.StartTimer()
		}
	})
	b.Run("Warm", func(b *testing.B) {
		b.Setenv("SEEK_CACHE_DIR", b.TempDir())
		path, err := ensureLateOnRuntime(bundle)
		if err != nil {
			b.Fatalf("prepare runtime: %v", err)
		}
		installed, err := os.Stat(path)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ensureLateOnRuntime(bundle); err != nil {
				b.Fatalf("warm runtime: %v", err)
			}
			// An install renames a new file over the path.
			b.StopTimer()
			if warm, err := os.Stat(path); err != nil || !os.SameFile(installed, warm) {
				b.Fatalf("warm runtime installed again: err=%v", err)
			}
			b.StartTimer()
		}
	})
}

func lateOnBenchmarkDocuments(count int) []rerankDocument {
	documents := make([]rerankDocument, count)
	for i := range documents {
		text := fmt.Sprintf(
			"func parseRequestHandler%d(request Request) error {\n"+
				"    parsed, err := parseRequest(request)\n"+
				"    if err != nil { return err }\n"+
				"    return handleRequest(parsed)\n"+
				"}\n",
			i,
		)
		matchAt := strings.Index(text, "parseRequest")
		documents[i] = rerankDocument{
			Path:     fmt.Sprintf("cmd/server/handler_%02d.go", i),
			Language: "Go",
			Symbol:   fmt.Sprintf("function parseRequestHandler%d", i),
			Text:     text,
			matchAt:  matchAt,
			matchEnd: matchAt + len("parseRequest"),
		}
	}
	return documents
}

// lateOnBenchmarkTruncatedDocuments returns count documents whose text holds
// more tokens than one model row, so the tokenizer cuts each one around its
// match.
func lateOnBenchmarkTruncatedDocuments(count int) []rerankDocument {
	const match = "parseRequestHandler"
	before := strings.Repeat("prefixContextValue ", 55)
	after := strings.Repeat(" suffixContextValue", 55)
	text := before + match + after
	documents := make([]rerankDocument, count)
	for i := range documents {
		documents[i] = rerankDocument{
			Path: fmt.Sprintf(
				"platform/services/router/src/internal/request/handlers/component_%02d/parse_request_handler.go",
				i,
			),
			Language: "Go",
			Symbol:   "function parseRequestHandler",
			Text:     text,
			matchAt:  len(before),
			matchEnd: len(before) + len(match),
		}
	}
	return documents
}

func seekBenchmarkBinary(b *testing.B) string {
	b.Helper()
	path := os.Getenv(seekBenchmarkBinaryEnv)
	if path == "" {
		b.Skipf("%s is not set", seekBenchmarkBinaryEnv)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		b.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		b.Fatalf("benchmark binary %q is not executable: %v", path, err)
	}
	return path
}

func mustRunSeekBenchmark(
	b *testing.B,
	binary, cache, directory string,
	args []string,
) {
	b.Helper()
	if _, err := runSeekBenchmarkCommand(
		b.Context(),
		binary,
		cache,
		directory,
		args,
		true,
	); err != nil {
		b.Fatalf("seek %q: %v", args, err)
	}
}

// runSeekBenchmarkCommand runs binary in directory with NO_COLOR and cache as
// SEEK_CACHE_DIR. It returns stdout and stderr together, or nothing with
// discardOutput.
func runSeekBenchmarkCommand(
	ctx context.Context,
	binary, cache, directory string,
	args []string,
	discardOutput bool,
) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = directory
	cmd.Env = append(
		os.Environ(),
		"NO_COLOR=1",
		"SEEK_CACHE_DIR="+cache,
	)
	if discardOutput {
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		return nil, cmd.Run()
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := cmd.Run()
	return output.Bytes(), err
}

// removeProviderVerdicts deletes every recorded provider verdict under the
// re-ranker folder of the cache and keeps the compiled models beside them. So
// the next run repeats the provider check but not the Core ML compile. It
// returns the count of verdicts that it removed. The file name is a literal:
// only the darwin/arm64 build declares it.
func removeProviderVerdicts(b *testing.B, cacheDir string) int {
	b.Helper()
	removed := 0
	err := filepath.WalkDir(filepath.Join(cacheDir, rerankerDir), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Name() != "provider-verdict" {
			return err
		}
		removed++
		return os.Remove(path)
	})
	if err != nil && !os.IsNotExist(err) {
		b.Fatal(err)
	}
	return removed
}
