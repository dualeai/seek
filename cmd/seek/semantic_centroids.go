package main

import (
	"errors"
	"fmt"
	"math"
	"slices"
)

// semanticFineCentroidsPerUnit is the count of stored centroids of a unit,
// which the exact scan reads. semanticRepresentationCompatibility holds it and
// the pass count (zero), so a change cannot reuse an old generation.
const semanticFineCentroidsPerUnit = 20

type semanticFineVectors [semanticFineCentroidsPerUnit]semanticVector

// semanticUnitEmbedding is the stored vectors of one row: the fine centroids
// for exact scoring.
type semanticUnitEmbedding struct {
	fine semanticFineVectors
}

// semanticCentroidWorkspace holds the buffers of one centroid build, so a
// worker reuses them for each row. pack grows when a row needs more packed
// words than any earlier row; the query path never allocates it.
type semanticCentroidWorkspace struct {
	tokens  [lateOnSequenceLength]semanticVector
	nearest [lateOnSequenceLength]float64
	dots    [lateOnSequenceLength]float64
	pack    semanticNumKongPack
}

// makeUnitEmbedding builds the fine centroids of one model output row.
func (workspace *semanticCentroidWorkspace) makeUnitEmbedding(embeddings []float32, mask []bool, row int) (semanticUnitEmbedding, error) {
	tokenCount, err := workspace.loadTokens(embeddings, mask, row)
	if err != nil {
		return semanticUnitEmbedding{}, err
	}
	var result semanticUnitEmbedding
	if err := workspace.selectCentroids(workspace.tokens[:tokenCount], result.fine[:]); err != nil {
		return semanticUnitEmbedding{}, err
	}
	return result, nil
}

// loadTokens copies the normalized vectors of the tokens that mask keeps in
// row into the workspace, and returns their count.
func (workspace *semanticCentroidWorkspace) loadTokens(
	embeddings []float32,
	mask []bool,
	row int,
) (int, error) {
	sequence := len(mask)
	if sequence < 1 || sequence > len(workspace.tokens) || row < 0 ||
		len(embeddings) < (row+1)*sequence*semanticEmbeddingDimensions {
		return 0, fmt.Errorf("LateOn embedding shape is invalid")
	}
	count := 0
	for token, keep := range mask {
		if !keep {
			continue
		}
		offset := (row*sequence + token) * semanticEmbeddingDimensions
		vector := &workspace.tokens[count]
		copy(vector[:], embeddings[offset:offset+semanticEmbeddingDimensions])
		if err := normalizeSemanticVector(vector); err != nil {
			return 0, fmt.Errorf("LateOn token %d: %w", token, err)
		}
		count++
	}
	if count == 0 {
		return 0, fmt.Errorf("LateOn row has no scoreable token")
	}
	return count, nil
}

// selectCentroids keeps the first scoreable token as a fixed anchor. It
// selects the other centroids by farthest-first traversal. Stable token order
// resolves every tie. tokens holds at least one token (loadTokens).
//
// A row of no more tokens than centroids keeps every token. The fine score
// takes the best centroid for each query token (seek_nk_fine_maxsim_f16). So
// the order and the repeats of the centroids change no score.
//
// For a longer row, NumKong's float32 dots kernel gives the dot products of one
// centroid with every token in one call. So the selection makes one dots call
// on the packed tokens for each centroid but the last, which no later pick
// reads. A scalar Go loop took 6.8 to 9.0 % of the busy build CPU samples.
// BenchmarkLateOnSemanticUnitEmbedding gave 20.63 µs per row of 128 tokens,
// against 65.23 µs for the loop and 87.74 µs for one Gram call. At 32 tokens
// it gave 5.75 µs, against 16.67 µs and 8.26 µs. The loop added in float32
// (an error of up to about 3e-6 for one 48-component dot product). NumKong
// adds the float32 products in float64. Each kernel family agrees with a
// float64 sum to 1e-12 of the sum of the absolute products
// (TestSemanticNumKongDotsF32MatchesFloat64Oracle). So two hosts can choose
// another token only at a near tie, and two accepted model providers already
// differ by much more (lateOnProbeAgreementLimit). The generation key holds
// neither the kernel family nor the NumKong version.
func (workspace *semanticCentroidWorkspace) selectCentroids(tokens, destination []semanticVector) error {
	count := len(tokens)
	if count <= len(destination) {
		for centroid := range destination {
			destination[centroid] = tokens[centroid%count]
		}
		return nil
	}
	backend, err := semanticNumKongBackend()
	if err != nil {
		return err
	}
	workspace.pack.packF32Tokens(backend, tokens)
	dots := workspace.dots[:count]
	destination[0] = tokens[0]
	nearest := workspace.nearest[:count]
	semanticNumKongDotsF32(tokens[0][:], &workspace.pack, nearest)
	for centroid := 1; centroid < len(destination); centroid++ {
		selected := 0
		for token := 1; token < count; token++ {
			if nearest[token] < nearest[selected] {
				selected = token
			}
		}
		destination[centroid] = tokens[selected]
		if centroid == len(destination)-1 {
			break
		}
		semanticNumKongDotsF32(tokens[selected][:], &workspace.pack, dots)
		for token := range nearest {
			nearest[token] = max(nearest[token], dots[token])
		}
	}
	return nil
}

func normalizedLateOnSemanticTokens(
	embeddings []float32,
	mask []bool,
	row int,
) ([]semanticVector, error) {
	var workspace semanticCentroidWorkspace
	count, err := workspace.loadTokens(embeddings, mask, row)
	if err != nil {
		return nil, err
	}
	return append([]semanticVector(nil), workspace.tokens[:count]...), nil
}

// errDegenerateSemanticVector marks model output that has no usable
// direction. The run-time provider check tests one row once, so a provider
// fault that depends on the input can still reach the index build. Callers use
// this error to record a provider rejection, not only to fail the build.
var errDegenerateSemanticVector = errors.New("model output is degenerate")

// normalizeSemanticVector scales vector to unit length. A non-finite value or
// a zero norm gives errDegenerateSemanticVector.
func normalizeSemanticVector(vector *semanticVector) error {
	var squaredNorm float64
	for _, value := range vector {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return fmt.Errorf("%w: vector has a non-finite value", errDegenerateSemanticVector)
		}
		squaredNorm += float64(value) * float64(value)
	}
	// Each square of a finite float32 is finite in float64, and so is the sum
	// of 48 of them: only a zero norm remains.
	if squaredNorm == 0 {
		return fmt.Errorf("%w: vector has zero or invalid norm", errDegenerateSemanticVector)
	}
	scale64 := 1 / math.Sqrt(squaredNorm)
	scale32 := float32(scale64)
	if !math.IsInf(float64(scale32), 0) {
		// Normal model output takes the float32 product, which gives the
		// stored bytes. The float64 path handles a scale that float32 cannot
		// hold.
		for dimension := range vector {
			vector[dimension] *= scale32
		}
	} else {
		for dimension, value := range vector {
			vector[dimension] = float32(float64(value) * scale64)
		}
	}
	if err := validateNormalizedSemanticVector(vector); err != nil {
		return fmt.Errorf("normalized vector %w", err)
	}
	return nil
}

// semanticQueryTokenVectors returns the normalized vector of each scoring
// token of query, one 128-token window after another. A window with no scoring
// token adds no vector.
func semanticQueryTokenVectors(query *semanticQueryEmbedding) ([]semanticVector, error) {
	if _, err := semanticQueryTokenCount(query); err != nil {
		return nil, err
	}
	var vectors []semanticVector
	for window := range len(query.scoreMask) / lateOnSequenceLength {
		mask := query.scoreMask[window*lateOnSequenceLength : (window+1)*lateOnSequenceLength]
		if !slices.Contains(mask, true) {
			continue
		}
		tokens, err := normalizedLateOnSemanticTokens(query.tokens, mask, window)
		if err != nil {
			return nil, err
		}
		vectors = append(vectors, tokens...)
	}
	return vectors, nil
}

func semanticQueryTokenCount(query *semanticQueryEmbedding) (int, error) {
	if !validSemanticQuery(query) {
		return 0, fmt.Errorf("semantic query embedding is invalid")
	}
	count := 0
	for _, score := range query.scoreMask {
		if score {
			count++
		}
	}
	if count == 0 {
		return 0, fmt.Errorf("semantic query embedding has no scoring token")
	}
	return count, nil
}
