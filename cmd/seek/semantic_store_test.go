package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSemanticModelCompatibilityCoversModelAndTokenizer(t *testing.T) {
	first := semanticModelCompatibilityFor([]byte("model-1"), []byte("tokenizer-1"))
	if first == "" || first != semanticModelCompatibilityFor([]byte("model-1"), []byte("tokenizer-1")) {
		t.Fatal("the same model assets produced an unstable compatibility identity")
	}
	if first == semanticModelCompatibilityFor([]byte("model-2"), []byte("tokenizer-1")) {
		t.Fatal("different model bytes produced one compatibility identity")
	}
	if first == semanticModelCompatibilityFor([]byte("model-1"), []byte("tokenizer-2")) {
		t.Fatal("different tokenizer bytes produced one compatibility identity")
	}
}

// testSemanticRowsAndVectors gives the one unit of a 3-line Go file whose path
// is not valid UTF-8, and its embedding: every centroid is (0.6, 0.8).
func testSemanticRowsAndVectors(t *testing.T) ([]semanticUnit, []semanticFineVectors) {
	t.Helper()
	content := []byte("one\ntwo\nthree\n")
	units := extractSemanticUnits("raw/\xff.go", content, nil, nil)
	if len(units) != 1 {
		t.Fatalf("units=%d", len(units))
	}
	units[0].row = 0
	units[0].id = makeSemanticUnitID(units[0])
	vector := semanticVector{}
	vector[0] = 0.6
	vector[1] = 0.8
	return units, []semanticFineVectors{testSemanticUnitEmbedding(vector)}
}

// testSemanticUnitEmbedding gives an embedding whose every fine centroid is
// vector.
func testSemanticUnitEmbedding(vector semanticVector) semanticFineVectors {
	var embedding semanticFineVectors
	for centroid := range embedding {
		embedding[centroid] = vector
	}
	return embedding
}

// testSemanticRowVector returns a fixed unit vector for row, so each row
// of a test generation has its own direction.
func testSemanticRowVector(row int) semanticVector {
	var vector semanticVector
	var norm float64
	for column := range vector {
		value := float32(math.Sin(float64((row+1)*(column+3))) +
			0.5*math.Cos(float64((row+7)*(column+1))))
		vector[column] = value
		norm += float64(value * value)
	}
	scale := float32(1 / math.Sqrt(norm))
	for column := range vector {
		vector[column] *= scale
	}
	return vector
}

// testSemanticFineVectors encodes the fine centroids of each embedding as the
// vectors file stores them.
func testSemanticFineVectors(embeddings []semanticFineVectors) []semanticFineF16Vectors {
	vectors := make([]semanticFineF16Vectors, len(embeddings))
	for row := range embeddings {
		for centroid := range embeddings[row] {
			stored, err := encodeSemanticF16Vector(&embeddings[row][centroid])
			if err != nil {
				panic(err)
			}
			vectors[row][centroid] = stored
		}
	}
	return vectors
}

func testSemanticStoredFineVectors(vector semanticVector) semanticFineF16Vectors {
	return testSemanticFineVectors([]semanticFineVectors{testSemanticUnitEmbedding(vector)})[0]
}

// testSemanticQuery gives a query with one scoring token, vector.
func testSemanticQuery(vector semanticVector) *semanticQueryEmbedding {
	query := &semanticQueryEmbedding{
		tokens:    make([]float32, lateOnSequenceLength*semanticEmbeddingDimensions),
		scoreMask: make([]bool, lateOnSequenceLength),
	}
	copy(query.tokens[:semanticEmbeddingDimensions], vector[:])
	query.scoreMask[0] = true
	return query
}

// noSemanticFloor keeps every scored row.
var noSemanticFloor = float32(math.Inf(-1))

// writeTestSemanticGeneration writes a generation of units to dir with no
// model. It sends embeddings to the row collector of the build
// (collectSemanticBatches) and writes the manifest. It returns the manifest
// that it reads back from dir.
func writeTestSemanticGeneration(
	ctx context.Context,
	dir string,
	source string,
	units []semanticUnit,
	embeddings []semanticFineVectors,
) (semanticManifest, error) {
	if err := ctx.Err(); err != nil {
		return semanticManifest{}, err
	}
	if len(units) != len(embeddings) {
		return semanticManifest{}, fmt.Errorf(
			"semantic row count %d does not match embedding count %d",
			len(units),
			len(embeddings),
		)
	}
	if err := mkdirCache(dir); err != nil {
		return semanticManifest{}, err
	}
	batchCount := (len(units) + semanticModelBatchRows - 1) / semanticModelBatchRows
	encoded := make(chan semanticEncodedBatch, batchCount)
	for sequence := range batchCount {
		start := sequence * semanticModelBatchRows
		end := min(start+semanticModelBatchRows, len(units))
		encoded <- semanticEncodedBatch{
			units:      append([]semanticUnit(nil), units[start:end]...),
			embeddings: embeddings[start:end],
		}
	}
	close(encoded)
	copied := make(chan []semanticCopiedRow)
	close(copied)
	done := make(chan semanticBuildOutput, 1)
	buildCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	collectSemanticBatches(encoded, copied, dir, cancel, done)
	output := <-done
	if output.err != nil {
		return semanticManifest{}, output.err
	}
	if err := writeSemanticGenerationFromParts(buildCtx, dir, source, "", units, output.vectorsArtifact, nil); err != nil {
		return semanticManifest{}, err
	}
	return readSemanticManifestUnchecked(dir)
}

func TestSemanticGenerationRoundTrip(t *testing.T) {
	units, embeddings := testSemanticRowsAndVectors(t)
	embeddings[0] = testSemanticGoldenEmbedding()
	dir := filepath.Join(t.TempDir(), ".build-semantic")
	manifest, err := writeTestSemanticGeneration(t.Context(), dir, "head-1", units, embeddings)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Format != 7 || manifest.Rows != 1 || manifest.Dimensions != 48 ||
		manifest.VectorCodec != "f16-le-rne-v1" ||
		manifest.VectorStride != 1_920 {
		t.Fatalf("manifest=%+v", manifest)
	}
	got, err := openSemanticGeneration(dir, "head-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = got.Close() })
	wantRows := append([]semanticUnit(nil), units...)
	for index := range wantRows {
		wantRows[index].text = nil
	}
	if !reflect.DeepEqual(got.rows, wantRows) {
		t.Fatalf("rows changed:\nwant=%+v\ngot=%+v", wantRows, got.rows)
	}
	// The golden binary16 codes of -0.5, 0.5, sqrt(0.5), 1, and -1
	// (TestSemanticF16LittleEndianGolden).
	wantVectors := make([]semanticFineF16Vectors, 1)
	wantVectors[0][0][0], wantVectors[0][0][1], wantVectors[0][0][2] = 0xb800, 0x3800, 0x39a8
	for centroid := 1; centroid < 19; centroid++ {
		wantVectors[0][centroid][centroid] = semanticF16One
	}
	wantVectors[0][19][47] = 0xbc00
	if !reflect.DeepEqual(got.vectors, wantVectors) {
		t.Fatalf("vectors changed: want=%v got=%v", wantVectors, got.vectors)
	}
	for _, name := range []string{semanticManifestFile, semanticRowsFile, semanticVectorsFile} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s mode=%o, want private", name, info.Mode().Perm())
		}
	}
}

func TestSemanticGenerationZeroRowsRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "semantic")
	manifest, err := writeTestSemanticGeneration(t.Context(), dir, "head-empty", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Rows != 0 || manifest.VectorsFile.Bytes != 0 {
		t.Fatalf("manifest=%+v", manifest)
	}
	generation, err := openSemanticGeneration(dir, "head-empty")
	if err != nil {
		t.Fatal(err)
	}
	if len(generation.rows) != 0 || len(generation.vectors) != 0 || len(generation.vectorMap) != 0 {
		t.Fatalf("empty generation has rows=%d vectors=%d mapped=%d", len(generation.rows), len(generation.vectors), len(generation.vectorMap))
	}
	if err := generation.Close(); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkReadSemanticRows(b *testing.B) {
	encoded, _ := semanticRowsBenchmarkFixture(b)
	b.SetBytes(int64(len(encoded)))
	b.ReportAllocs()
	for b.Loop() {
		decoded, err := parseSemanticRows(encoded, 4_096, true)
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(decoded)
	}
}

func BenchmarkReadVerifiedSemanticRows(b *testing.B) {
	encoded, artifact := semanticRowsBenchmarkFixture(b)
	b.SetBytes(int64(len(encoded)))
	b.ReportAllocs()
	for b.Loop() {
		decoded, err := verifySemanticRows(encoded, artifact.SHA256, 4_096)
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(decoded)
	}
}

func BenchmarkOpenSemanticGeneration(b *testing.B) {
	for _, rowCount := range []int{4_096, 204_694} {
		b.Run(fmt.Sprintf("rows-%d", rowCount), func(b *testing.B) {
			dir, source := writeSemanticOpenBenchmarkGeneration(b, rowCount)
			b.Run("open", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					generation, err := openSemanticGeneration(dir, source)
					if err != nil {
						b.Fatal(err)
					}
					if err := generation.Close(); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

func writeSemanticOpenBenchmarkGeneration(
	b *testing.B,
	rowCount int,
) (string, string) {
	b.Helper()
	dir := b.TempDir()
	source := fmt.Sprintf("open-benchmark-%d", rowCount)
	units := make([]semanticUnit, rowCount)
	for row := range units {
		units[row] = semanticUnit{
			row: uint64(row), path: fmt.Sprintf("pkg/%06d/source.go", row/4),
			start: uint64(row % 4), end: uint64(row%4 + 1),
			kind: semanticUnitSymbol, parserResult: semanticParserCTags,
			language: "Go", symbol: fmt.Sprintf("Symbol%d", row),
		}
		units[row].id = makeSemanticUnitID(units[row])
	}
	vectorBytes, ok := checkedSemanticVectorBytes(uint64(rowCount))
	if !ok {
		b.Fatal("vector byte count overflow")
	}
	vectorsPath := filepath.Join(dir, semanticVectorsFile)
	vectorsFile, err := os.OpenFile(vectorsPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		b.Fatal(err)
	}
	if err := vectorsFile.Truncate(int64(vectorBytes)); err != nil {
		_ = vectorsFile.Close()
		b.Fatal(err)
	}
	if err := vectorsFile.Close(); err != nil {
		b.Fatal(err)
	}
	if err := writeSemanticGenerationFromParts(
		b.Context(), dir, source, "", units, semanticSizedArtifact{Bytes: vectorBytes}, nil,
	); err != nil {
		b.Fatal(err)
	}
	return dir, source
}

func semanticRowsBenchmarkFixture(b *testing.B) ([]byte, semanticArtifact) {
	b.Helper()
	const rowCount = 4_096
	rows := make([]semanticUnit, rowCount)
	for row := range rows {
		rows[row] = semanticUnit{
			row:          uint64(row),
			path:         fmt.Sprintf("pkg/%04d/source.go", row/4),
			start:        uint64(row % 4),
			end:          uint64(row%4 + 1),
			kind:         semanticUnitSymbol,
			parserResult: semanticParserCTags,
			language:     "Go",
			symbol:       fmt.Sprintf("function Symbol%d", row),
		}
		rows[row].id = makeSemanticUnitID(rows[row])
	}
	path := filepath.Join(b.TempDir(), semanticRowsFile)
	artifact, err := writeSemanticRows(path, rows)
	if err != nil {
		b.Fatal(err)
	}
	encoded, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	return encoded, artifact
}

// TestVerifySemanticRowsChecksTheDigest tests the full check of rows.bin. The
// check parses valid bytes. It rejects the bytes after a change of one path
// byte, which keeps each row valid.
func TestVerifySemanticRowsChecksTheDigest(t *testing.T) {
	rows := []semanticUnit{{
		row: 0, path: "main.go", start: 1, end: 2, kind: semanticUnitSymbol,
		parserResult: semanticParserCTags, language: "Go",
	}}
	rows[0].id = makeSemanticUnitID(rows[0])
	path := filepath.Join(t.TempDir(), semanticRowsFile)
	artifact, err := writeSemanticRows(path, rows)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := verifySemanticRows(encoded, artifact.SHA256, 1)
	if err != nil || len(decoded) != 1 || decoded[0].path != "main.go" {
		t.Fatalf("decoded rows=%v err=%v, want the row of main.go", decoded, err)
	}
	// The decoded strings share the memory of encoded, so the change goes
	// to a copy (parseSemanticRows).
	changed := slices.Clone(encoded)
	changed[semanticRowsHeaderBytes+semanticRowFixedBytes] = 'n'
	if _, err := verifySemanticRows(changed, artifact.SHA256, 1); err == nil ||
		!strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("changed rows.bin: err=%v, want a checksum mismatch", err)
	}
}

// TestReadSemanticRowsRejectsWrongRowIndex gives the second row of a valid
// rows.bin the index 7. The read that trusts the file (no full check) must
// still fail: the row selection uses the position of a row as its index
// (semanticSelectedRows).
func TestReadSemanticRowsRejectsWrongRowIndex(t *testing.T) {
	rows := []semanticUnit{
		{row: 0, path: "main.go", start: 0, end: 1, kind: semanticUnitSymbol, parserResult: semanticParserCTags},
		{row: 1, path: "main.go", start: 10, end: 20, kind: semanticUnitSymbol, parserResult: semanticParserCTags},
	}
	path := filepath.Join(t.TempDir(), semanticRowsFile)
	if _, err := writeSemanticRows(path, rows); err != nil {
		t.Fatal(err)
	}
	encoded, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseSemanticRows(encoded, 2, false); err != nil {
		t.Fatalf("valid rows: %v", err)
	}
	// Row 1 starts at byte 10, so the check below tells its index field
	// from its start field.
	second := semanticRowsHeaderBytes + semanticRowFixedBytes + len(rows[0].path)
	if index := binary.LittleEndian.Uint64(encoded[second:]); index != 1 {
		t.Fatalf("the offset of row 1 holds %d, not its index 1", index)
	}
	binary.LittleEndian.PutUint64(encoded[second:], 7)
	if _, err := parseSemanticRows(encoded, 2, false); err == nil {
		t.Fatal("rows.bin with index 7 at position 1 was accepted")
	}
}

func TestSemanticGenerationKeyIncludesSource(t *testing.T) {
	first := semanticGenerationKey("head-1")
	if first != semanticGenerationKey("head-1") {
		t.Fatal("same identity changed the generation key")
	}
	if first == semanticGenerationKey("head-2") {
		t.Fatal("different source must change the generation key")
	}
	if len(first) != 32 {
		t.Fatalf("key length=%d, want 32", len(first))
	}
}

func TestSemanticFormatFourManifestIsIncompatible(t *testing.T) {
	units, embeddings := testSemanticRowsAndVectors(t)
	manifest, err := writeTestSemanticGeneration(
		t.Context(), t.TempDir(), "head-format", units, embeddings,
	)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Format = 4
	if err := validateSemanticManifest(manifest, "head-format"); err == nil {
		t.Fatal("format 4 semantic manifest stayed compatible")
	}
}

func TestSemanticManifestRejectsWrongVectorContract(t *testing.T) {
	units, embeddings := testSemanticRowsAndVectors(t)
	manifest, err := writeTestSemanticGeneration(
		t.Context(), t.TempDir(), "head-contract", units, embeddings,
	)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		change func(*semanticManifest)
	}{
		{name: "codec", change: func(value *semanticManifest) { value.VectorCodec = "f32-le-v1" }},
		// A generation with 16-bit fixed-point fine vectors has the same stride
		// and length; only its codec tag tells it apart.
		{name: "SNORM16 codec", change: func(value *semanticManifest) { value.VectorCodec = "snorm16-le-rne-s32767-v1" }},
		{name: "stride", change: func(value *semanticManifest) { value.VectorStride++ }},
		{name: "bytes", change: func(value *semanticManifest) { value.VectorsFile.Bytes++ }},
		{name: "representation", change: func(value *semanticManifest) { value.Representation = "anchored-spherical-f32-v1" }},
		// A run-time upgrade can change the numbers the model produces, so a
		// new run time must not reuse the vectors of an older one.
		{name: "runtime", change: func(value *semanticManifest) { value.Runtime = "0.0.0-other" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			changed := manifest
			test.change(&changed)
			if err := validateSemanticManifest(changed, "head-contract"); err == nil {
				t.Fatal("wrong vector contract stayed compatible")
			}
		})
	}
}

func TestOpenSemanticGenerationRejectsDamage(t *testing.T) {
	units, embeddings := testSemanticRowsAndVectors(t)
	tests := []struct {
		name   string
		damage func(*testing.T, string)
		source string
	}{
		{name: "wrong source", source: "head-2"},
		{name: "truncated vectors", source: "head-1", damage: func(t *testing.T, dir string) {
			t.Helper()
			path := filepath.Join(dir, semanticVectorsFile)
			if err := os.Truncate(path, 4); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "extra vector byte", source: "head-1", damage: func(t *testing.T, dir string) {
			t.Helper()
			path := filepath.Join(dir, semanticVectorsFile)
			file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, writeErr := file.Write([]byte{0})
			if err := errors.Join(writeErr, file.Close()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "changed rows", source: "head-1", damage: func(t *testing.T, dir string) {
			t.Helper()
			path := filepath.Join(dir, semanticRowsFile)
			file, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.WriteAt([]byte{'X'}, 0); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
		}},
		// The last byte of rows.bin is the last language byte of the last row
		// ("Go"), which has no symbol. The changed file keeps a valid row
		// layout, so only the full check (hash and unit IDs) finds the change.
		{name: "changed language byte", source: "head-1", damage: func(t *testing.T, dir string) {
			t.Helper()
			path := filepath.Join(dir, semanticRowsFile)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, writeErr := file.WriteAt([]byte{'X'}, info.Size()-1)
			if err := errors.Join(writeErr, file.Close()); err != nil {
				t.Fatal(err)
			}
			// A coarse file clock can keep the recorded times after the write;
			// a new time makes the open check the hash.
			later := time.Now().Add(time.Minute)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "invalid row count", source: "head-1", damage: func(t *testing.T, dir string) {
			t.Helper()
			path := filepath.Join(dir, semanticManifestFile)
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var manifest semanticManifest
			if err := json.Unmarshal(content, &manifest); err != nil {
				t.Fatal(err)
			}
			manifest.Rows = math.MaxUint64
			content, err = json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, content, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink artifact", source: "head-1", damage: func(t *testing.T, dir string) {
			t.Helper()
			path := filepath.Join(dir, semanticVectorsFile)
			backup := filepath.Join(dir, "vectors-copy")
			if err := os.Rename(path, backup); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(backup, path); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "semantic")
			if _, err := writeTestSemanticGeneration(t.Context(), dir, "head-1", units, embeddings); err != nil {
				t.Fatal(err)
			}
			if test.damage != nil {
				test.damage(t, dir)
			}
			if generation, err := openSemanticGeneration(dir, test.source); err == nil {
				_ = generation.Close()
				t.Fatal("damaged generation must fail")
			}
		})
	}
}

func TestMappedSemanticF16RejectsAccessedDamage(t *testing.T) {
	units, embeddings := testSemanticRowsAndVectors(t)
	tests := []struct {
		name   string
		damage []byte
	}{
		{name: "NaN code", damage: []byte{0x00, 0x7e}},
		{name: "infinite code", damage: []byte{0x00, 0x7c}},
		{name: "norm above tolerance", damage: []byte{0x00, 0x3c}},
		{name: "zero norm", damage: make([]byte, semanticEmbeddingDimensions*2)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "semantic")
			if _, err := writeTestSemanticGeneration(t.Context(), dir, "head-damage", units, embeddings); err != nil {
				t.Fatal(err)
			}
			file, err := os.OpenFile(filepath.Join(dir, semanticVectorsFile), os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, writeErr := file.WriteAt(test.damage, 0)
			if err := errors.Join(writeErr, file.Close()); err != nil {
				t.Fatal(err)
			}
			generation, err := openSemanticGeneration(dir, "head-damage")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = generation.Close() })
			if _, err := exactSemanticSearch(
				t.Context(), generation.vectors, testSemanticQuery(embeddings[0][0]), nil, noSemanticFloor,
			); err == nil {
				t.Fatal("damaged accessed vector was accepted")
			}
		})
	}
}

func TestDecodeSemanticManifestRejectsUnknownAndDuplicateFields(t *testing.T) {
	for _, content := range []string{
		`{"format":1,"format":1}`,
		`{"unknown":1}`,
		`{} {}`,
	} {
		var manifest semanticManifest
		if err := decodeStrictJSON([]byte(content), &manifest); err == nil {
			t.Fatalf("manifest %q must fail", content)
		}
	}
}

// testLargeSemanticManifest returns a valid manifest with the row count rows.
func testLargeSemanticManifest(t *testing.T, rows uint64) semanticManifest {
	t.Helper()
	manifest := semanticManifest{
		Format:         semanticFormatVersion,
		Source:         "head",
		Model:          semanticModelCompatibility,
		Extractor:      semanticExtractorID,
		Representation: semanticRepresentationCompatibility(),
		VectorCodec:    semanticVectorCodec,
		VectorStride:   semanticFineVectorBytesPerUnit,
		Runtime:        semanticInferenceRuntime(),
		Dimensions:     semanticEmbeddingDimensions,
		Rows:           rows,
	}
	manifest.RowsFile.Bytes, _ = checkedSemanticRowsMinimumBytes(rows)
	manifest.RowsFile.SHA256 = strings.Repeat("0", sha256.Size*2)
	manifest.VectorsFile.Bytes, _ = checkedSemanticVectorBytes(rows)
	return manifest
}

// TestValidateSemanticManifestChecksMinimumRowsLength makes a valid manifest
// of 1,765,377 rows invalid with a 16-byte row file. The check of the lengths
// must reject it, so a read does not allocate the rows of a short file.
func TestValidateSemanticManifestChecksMinimumRowsLength(t *testing.T) {
	manifest := testLargeSemanticManifest(t, 1_765_377)
	if err := validateSemanticManifest(manifest, "head"); err != nil {
		t.Fatalf("the manifest before the change: %v", err)
	}
	manifest.RowsFile.Bytes = 16
	if err := validateSemanticManifest(manifest, "head"); err == nil || !strings.Contains(err.Error(), "invalid lengths") {
		t.Fatalf("short row file: %v, want the length error before row allocation", err)
	}
}

// TestValidSHA256Hex pins the digest rule that the semantic manifest, the
// joined generation descriptor, and the runtime manifest share.
func TestValidSHA256Hex(t *testing.T) {
	digest := sha256.Sum256([]byte("seek"))
	lower := hex.EncodeToString(digest[:])
	for _, test := range []struct {
		value string
		want  bool
	}{
		{lower, true},
		{strings.ToUpper(lower), true},
		{lower[:63], false},
		{lower[:40], false},
		{lower + "00", false},
		{lower[:63] + "g", false},
		{"", false},
	} {
		if got := validSHA256Hex(test.value); got != test.want {
			t.Errorf("validSHA256Hex(%q)=%t, want %t", test.value, got, test.want)
		}
	}
}

func TestWriteSemanticGenerationRejectsInvalidRows(t *testing.T) {
	units, embeddings := testSemanticRowsAndVectors(t)
	units[0].row = 1
	_, err := writeTestSemanticGeneration(t.Context(), t.TempDir(), "head", units, embeddings)
	if err == nil {
		t.Fatal("out-of-order row must fail")
	}
}

// TestWriteSemanticGenerationHonorsCancellation gives the generation writer a
// canceled context and valid empty parts: it returns the cancellation and
// writes no manifest.
func TestWriteSemanticGenerationHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := t.TempDir()
	err := writeSemanticGenerationFromParts(ctx, dir, "head", "", nil, semanticSizedArtifact{}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v, want cancellation", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, semanticManifestFile)); !os.IsNotExist(statErr) {
		t.Fatalf("a canceled write left a manifest: %v", statErr)
	}
}

// TestExactSemanticSearchStableOrder keeps the rows that reach the floor, a
// row exactly at the floor included, best first; a lower row breaks a tie.
func TestExactSemanticSearchStableOrder(t *testing.T) {
	vectors := make([]semanticFineF16Vectors, 4)
	vectors[0] = testSemanticStoredFineVectors(semanticVector{0: 1})
	vectors[1] = testSemanticStoredFineVectors(semanticVector{0: 0.5, 1: float32(math.Sqrt(0.75))})
	vectors[2] = testSemanticStoredFineVectors(semanticVector{0: 1})
	vectors[3] = testSemanticStoredFineVectors(semanticVector{0: -1})
	query := semanticVector{}
	query[0] = 1
	// binary16 stores 0.5 exactly, so row 1 scores 0.5.
	half := float32(0.5)
	hits, err := exactSemanticSearch(t.Context(), vectors, testSemanticQuery(query), nil, half)
	if err != nil {
		t.Fatal(err)
	}
	want := []semanticHit{{row: 0, score: 1}, {row: 2, score: 1}, {row: 1, score: half}}
	if !reflect.DeepEqual(hits, want) {
		t.Fatalf("hits=%+v, want %+v", hits, want)
	}
}

// TestExactSemanticSearchParallelMatchesSerialExpected scores 2,048 rows with
// one query token. A worker takes 512 row-token pairs, so GOMAXPROCS 4 gives
// four workers of 512 rows. Row 600 of the second worker scores below row
// 1,024 of the third: the merge must sort the hits of all workers. Row 1,024 is
// also the first row of its worker, so a split that loses a row fails. Each scan
// runs with no row list, and with a list of every row as a filtered scan has.
func TestExactSemanticSearchParallelMatchesSerialExpected(t *testing.T) {
	vectors := make([]semanticFineF16Vectors, 2_048)
	other := testSemanticStoredFineVectors(semanticVector{2: 1})
	for row := range vectors {
		vectors[row] = other
	}
	best := semanticVector{0: 1}
	vectors[17] = testSemanticStoredFineVectors(best)
	vectors[1_024] = testSemanticStoredFineVectors(best)
	third := semanticVector{0: 0.5, 1: float32(math.Sqrt(0.75))}
	vectors[600] = testSemanticStoredFineVectors(third)
	vectors[2_047] = testSemanticStoredFineVectors(third)
	query := testSemanticQuery(best)
	// binary16 stores 0.5 exactly, so rows 600 and 2,047 score 0.5.
	half := float32(0.5)
	want := []semanticHit{
		{row: 17, score: 1},
		{row: 1_024, score: 1},
		{row: 600, score: half},
		{row: 2_047, score: half},
	}

	every := make([]uint64, len(vectors))
	for row := range every {
		every[row] = uint64(row)
	}

	previous := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	for _, workers := range []int{1, 4} {
		runtime.GOMAXPROCS(workers)
		for _, rows := range [][]uint64{nil, every} {
			// The floor drops the 2,044 rows that score 0.
			hits, err := exactSemanticSearch(t.Context(), vectors, query, rows, half)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(hits, want) {
				t.Fatalf("%d workers, %d listed rows: hits=%+v, want %+v", workers, len(rows), hits, want)
			}
		}
	}
}

func TestExactSemanticSearchCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := exactSemanticSearch(ctx, make([]semanticFineF16Vectors, 10_000), nil, nil, noSemanticFloor)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v, want cancellation", err)
	}
}

func TestExactSemanticSearchRejectsInvalidMappedVector(t *testing.T) {
	vectors := []semanticFineF16Vectors{testSemanticStoredFineVectors(semanticVector{0: 1})}
	vectors[0][3][0] = 0x7e00
	query := semanticVector{}
	query[0] = 1
	if _, err := exactSemanticSearch(t.Context(), vectors, testSemanticQuery(query), nil, noSemanticFloor); err == nil {
		t.Fatal("invalid semantic vector must fail")
	}
}

var semanticExactBenchmarkHits []semanticHit

// BenchmarkExactSemanticRange isolates stored-vector validation and MaxSim
// scoring at the retrieval radius. It keeps vectors resident in heap memory,
// so it does not measure route planning, worker merge, mmap page faults, or
// query preparation. Each query size takes the floor per scoring token of a
// 3-word description, such as "request authentication flow", times its token
// count. With the real model, that description has 6 scoring tokens and an
// empty-document score of 0.35 per token (semanticRetrievalFloor).
func BenchmarkExactSemanticRange(b *testing.B) {
	const rowCount = 328
	description := &semanticQueryEmbedding{
		tokens:     make([]float32, lateOnSequenceLength*semanticEmbeddingDimensions),
		scoreMask:  make([]bool, lateOnSequenceLength),
		emptyScore: 0.35 * 6,
	}
	for token := range 6 {
		description.scoreMask[token] = true
	}
	floorPerToken := semanticRetrievalFloor(description.emptyScore, 6) / 6
	vectors := make([]semanticFineF16Vectors, rowCount)
	for row := range vectors {
		for centroid := range vectors[row] {
			vector := testSemanticRowVector(row*semanticFineCentroidsPerUnit + centroid + 1)
			stored, err := encodeSemanticF16Vector(&vector)
			if err != nil {
				b.Fatal(err)
			}
			vectors[row][centroid] = stored
		}
	}
	for _, tokenCount := range []int{2, 32, 128} {
		b.Run(fmt.Sprintf("tokens-%d", tokenCount), func(b *testing.B) {
			query := make([]semanticVector, tokenCount)
			for token := range query {
				query[token] = testSemanticRowVector(token*31 + 11)
			}
			packed, err := prepareSemanticFineQuery(query)
			if err != nil {
				b.Fatal(err)
			}
			floor := floorPerToken * float32(tokenCount)
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				hits, err := exactSemanticRange(ctx, vectors, &packed, nil, 0, len(vectors), floor)
				if err != nil {
					b.Fatal(err)
				}
				semanticExactBenchmarkHits = hits
			}
		})
	}
}

// TestSemanticContentIDUsesRawBytes checks the content ID rule of the search
// (checkedSemanticCandidate). A row matches the shard bytes of its file when
// its content ID is the SHA-256 of the raw bytes. The SHA-256 of the bytes
// with U+FFFD in place of 0xff does not match. Both digests come from
// "shasum -a 256".
func TestSemanticContentIDUsesRawBytes(t *testing.T) {
	content := []byte{'a', 0xff, 'b'}
	for _, test := range []struct {
		name    string
		digest  string
		wantErr bool
	}{
		{name: "raw bytes", digest: "01ce0241d2a0e71a4fecd5a8d71157fe2787197732fc15d889cbcf36c38e3c68"},
		{name: "U+FFFD", digest: "05087813392efc16fe8ff448920c6328e53af865df39419436659d9ffda90f7b", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			digest, err := hex.DecodeString(test.digest)
			if err != nil {
				t.Fatal(err)
			}
			var contentID semanticContentID
			copy(contentID[:], digest)
			unit := extractSemanticUnitsWithID(string([]byte{'x', 0xff}), content, contentID, nil, nil)[0]
			if _, err := checkedSemanticCandidate(unit, content, "Go"); (err != nil) != test.wantErr {
				t.Fatalf("error=%v, want error=%t", err, test.wantErr)
			}
		})
	}
}

// TestFullCheckRejectsRowWithWrongID writes a rows.bin whose hash matches the
// manifest but whose row holds a wrong unit ID. The manifest records no rows
// check, so the search open runs the full check, and that check fails.
func TestFullCheckRejectsRowWithWrongID(t *testing.T) {
	units, embeddings := testSemanticRowsAndVectors(t)
	dir := filepath.Join(t.TempDir(), "semantic")
	if _, err := writeTestSemanticGeneration(t.Context(), dir, "head", units, embeddings); err != nil {
		t.Fatal(err)
	}
	manifest, err := readSemanticManifestUnchecked(dir)
	if err != nil {
		t.Fatal(err)
	}
	broken := slices.Clone(units)
	broken[0].id[0] ^= 0xff
	path := filepath.Join(dir, semanticRowsFile)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	artifact, err := writeSemanticRows(path, broken)
	if err != nil {
		t.Fatal(err)
	}
	manifest.RowsFile = artifact
	manifest.RowsCheck = fileStamp{}
	if err := writeCacheJSON(dir, semanticManifestFile, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := openSemanticGeneration(dir, "head"); err == nil {
		t.Fatal("a row with a wrong unit ID passed the full check")
	}
}
