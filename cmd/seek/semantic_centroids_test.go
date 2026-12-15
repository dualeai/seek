package main

import (
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"testing"
)

func TestLateOnSemanticCentroidsAreStableNormalizedAndAnchored(t *testing.T) {
	mask := make([]bool, lateOnSequenceLength)
	embeddings := make([]float32, lateOnSequenceLength*semanticEmbeddingDimensions)
	for token := range 7 {
		mask[token] = true
		embeddings[token*semanticEmbeddingDimensions+token%semanticEmbeddingDimensions] = float32(token + 1)
	}
	var firstWorkspace semanticCentroidWorkspace
	first, err := firstWorkspace.makeUnitEmbedding(embeddings, mask, 0)
	if err != nil {
		t.Fatal(err)
	}
	var secondWorkspace semanticCentroidWorkspace
	second, err := secondWorkspace.makeUnitEmbedding(embeddings, mask, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatal("same semantic tokens produced different centroids")
	}
	if first.fine[0][0] != 1 {
		t.Fatal("first scoreable token did not remain the fixed centroid")
	}
	for index, vector := range first.fine {
		var norm float64
		for _, value := range vector {
			norm += float64(value) * float64(value)
		}
		if math.Abs(norm-1) > 1e-5 {
			t.Fatalf("centroid %d norm=%f, want 1", index, norm)
		}
	}
}

func TestLateOnSemanticCentroidsMatchHandCalculatedOrthonormalCase(t *testing.T) {
	mask := make([]bool, lateOnSequenceLength)
	embeddings := make([]float32, lateOnSequenceLength*semanticEmbeddingDimensions)
	wantFine := make([]semanticVector, 5)
	for token := range 5 {
		mask[token] = true
		embeddings[token*semanticEmbeddingDimensions+token] = 1
		wantFine[token][token] = 1
	}

	var workspace semanticCentroidWorkspace
	got, err := workspace.makeUnitEmbedding(embeddings, mask, 0)
	if err != nil {
		t.Fatal(err)
	}
	for centroid, want := range wantFine {
		assertSemanticVectorClose(t, got.fine[centroid], want)
	}
	assertSemanticVectorClose(t, got.fine[5], wantFine[0])
	assertSemanticVectorClose(t, got.fine[19], wantFine[4])
}

// TestSelectCentroidsMatchesFarthestFirstReference selects the centroids of
// 100 rows of random unit tokens with the NumKong float32 dots kernel. Each
// pick must equal the pick of a float64 reference: the anchor first, then the
// first token that is least similar to the selected ones. The rows hold 128,
// 37, or 21 tokens in one workspace, so a short row reuses the pack of a long
// row.
func TestSelectCentroidsMatchesFarthestFirstReference(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	var workspace semanticCentroidWorkspace
	lengths := []int{lateOnSequenceLength, 37, lateOnSequenceLength, 21}
	for row := range 100 {
		tokens := make([]semanticVector, lengths[row%len(lengths)])
		for token := range tokens {
			tokens[token] = testSemanticRandomUnit(random)
		}
		var got semanticFineVectors
		if err := workspace.selectCentroids(tokens, got[:]); err != nil {
			t.Fatal(err)
		}
		for centroid, token := range farthestFirstReference(tokens, len(got)) {
			if got[centroid] != tokens[token] {
				t.Fatalf("row %d centroid %d is not token %d", row, centroid, token)
			}
		}
	}
}

// farthestFirstReference gives the tokens that farthest-first traversal
// selects from token 0, with each dot product summed in float64. A tie takes
// the first token.
func farthestFirstReference(tokens []semanticVector, count int) []int {
	dot := func(a, b int) float64 {
		var sum float64
		for dimension := range semanticEmbeddingDimensions {
			sum += float64(tokens[a][dimension]) * float64(tokens[b][dimension])
		}
		return sum
	}
	picks := []int{0}
	nearest := make([]float64, len(tokens))
	for token := range tokens {
		nearest[token] = dot(0, token)
	}
	for len(picks) < count {
		selected := 0
		for token := 1; token < len(tokens); token++ {
			if nearest[token] < nearest[selected] {
				selected = token
			}
		}
		picks = append(picks, selected)
		for token := range tokens {
			nearest[token] = max(nearest[token], dot(selected, token))
		}
	}
	return picks
}

func assertSemanticVectorClose(t *testing.T, got, want semanticVector) {
	t.Helper()
	for dimension := range semanticEmbeddingDimensions {
		if math.Abs(float64(got[dimension]-want[dimension])) > 1e-6 {
			t.Fatalf(
				"dimension %d=%g, want %g",
				dimension,
				got[dimension],
				want[dimension],
			)
		}
	}
}

func TestLateOnSemanticCentroidsRejectInvalidRows(t *testing.T) {
	var workspace semanticCentroidWorkspace
	if _, err := workspace.makeUnitEmbedding(nil, nil, 0); err == nil {
		t.Fatal("empty semantic row must fail")
	}
	mask := make([]bool, lateOnSequenceLength)
	mask[0] = true
	embeddings := make([]float32, lateOnSequenceLength*semanticEmbeddingDimensions)
	embeddings[0] = float32(math.NaN())
	if _, err := workspace.makeUnitEmbedding(embeddings, mask, 0); err == nil {
		t.Fatal("non-finite semantic row must fail")
	}
}

func TestNormalizeSemanticVectorHandlesFiniteExtremeValues(t *testing.T) {
	t.Run("smallest subnormal", func(t *testing.T) {
		vector := semanticVector{0: math.SmallestNonzeroFloat32}
		if err := normalizeSemanticVector(&vector); err != nil {
			t.Fatal(err)
		}
		if vector[0] != 1 {
			t.Fatalf("first component=%g, want 1", vector[0])
		}
		for dimension, value := range vector[1:] {
			if value != 0 {
				t.Fatalf("component %d=%g, want 0", dimension+1, value)
			}
		}
	})

	t.Run("largest finite", func(t *testing.T) {
		vector := semanticVector{0: math.MaxFloat32, 1: math.MaxFloat32}
		if err := normalizeSemanticVector(&vector); err != nil {
			t.Fatal(err)
		}
		if vector[0] != vector[1] || vector[0] <= 0 ||
			math.Abs(float64(vector[0])-1/math.Sqrt2) > 1e-6 {
			t.Fatalf("first components=%v, want equal positive values near 1/sqrt(2)", vector[:2])
		}
		for dimension, value := range vector[2:] {
			if value != 0 {
				t.Fatalf("component %d=%g, want 0", dimension+2, value)
			}
		}
	})
}

func TestNormalizeSemanticVectorRejectsInvalidInput(t *testing.T) {
	for _, vector := range []semanticVector{
		{},
		{0: float32(math.NaN())},
		{0: float32(math.Inf(-1))},
		{0: float32(math.Inf(1))},
	} {
		if err := normalizeSemanticVector(&vector); err == nil {
			t.Fatalf("invalid vector %v was accepted", vector[:1])
		}
	}
}

func TestNormalizeSemanticVectorPreservesOrdinaryFloat32Result(t *testing.T) {
	vector := semanticVector{0: 0.3, 1: -0.4, 2: 0.5}
	want := semanticVector{
		0: math.Float32frombits(0x3ed93924),
		1: math.Float32frombits(0xbf10d0c3),
		2: math.Float32frombits(0x3f3504f3),
	}
	if err := normalizeSemanticVector(&vector); err != nil {
		t.Fatal(err)
	}
	if vector != want {
		t.Fatalf("normalized bytes changed: got %v, want %v", vector[:3], want[:3])
	}
}

func BenchmarkLateOnSemanticUnitEmbedding(b *testing.B) {
	for _, tokens := range []int{32, lateOnSequenceLength} {
		b.Run(fmt.Sprintf("tokens-%d", tokens), func(b *testing.B) {
			mask := make([]bool, lateOnSequenceLength)
			embeddings := make([]float32, lateOnSequenceLength*semanticEmbeddingDimensions)
			for token := range tokens {
				mask[token] = true
				for dimension := range semanticEmbeddingDimensions {
					embeddings[token*semanticEmbeddingDimensions+dimension] = float32((token+dimension)%17 + 1)
				}
			}
			var workspace semanticCentroidWorkspace
			b.ReportAllocs()
			for b.Loop() {
				if _, err := workspace.makeUnitEmbedding(embeddings, mask, 0); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
