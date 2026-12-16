package main

import (
	"encoding/binary"
	"encoding/hex"
	"testing"
)

// TestKeyHashKeepsRowKeyAndModelBytes checks keyHash against fixed expected
// values. A change of the bytes of a cache key would embed every stored row
// again. A change of a state hash would build each corpus again once. Tools
// outside seek gave the three fixed values: shasum -a 256 for SHA-256, and
// xxhsum -H64 for xxHash64. For the cache key and the state hash, the input is
// the framed fields. Each field comes after its length as 8 little-endian
// bytes, and a number is 8 little-endian bytes. For the content key, the input
// is the blob. The row-key prefix subtest checks the order of its fields
// against a cache key of the same fields.
func TestKeyHashKeepsRowKeyAndModelBytes(t *testing.T) {
	t.Run("cache key", func(t *testing.T) {
		const want = "8c4f2b7fec4df9d1ff70cbe1814f94dd33c6fa6e7d9b9354af2de88e74f49f4d"
		if got := hex.EncodeToString(newCacheKey("seek-semantic-row-key-v1").add("a", "b").sum()); got != want {
			t.Fatalf("cache key = %s, want %s", got, want)
		}
	})

	// The row-key prefix is a cache key of these fields, in this order. The
	// cache-key subtest above pins the framing of such a key.
	t.Run("row key prefix", func(t *testing.T) {
		want := newCacheKey("seek-semantic-row-key-v1").add(
			semanticModelCompatibility,
			semanticRepresentationCompatibility(),
			semanticVectorCodec,
			semanticInferenceRuntime(),
		).sum()
		if got := semanticRowKeyPrefix(); hex.EncodeToString(got) != hex.EncodeToString(want) {
			t.Fatalf("row key prefix = %x, want %x", got, want)
		}
	})

	t.Run("state hash", func(t *testing.T) {
		const want uint64 = 0xdfee5812a74d1e95
		if got := newStateHash("seek-test").add("ab").addUint(7).sum64(); got != want {
			t.Fatalf("state hash = %x, want %x", got, want)
		}
	})

	// A content key is the first 16 bytes of the SHA-256 of the blob, with no
	// framing.
	t.Run("content key", func(t *testing.T) {
		const want = "0b35a688eb85e905c69f4bf7740d4b60"
		if got := contentKey([]byte("compressed library")); got != want {
			t.Fatalf("content key = %s, want %s", got, want)
		}
	})
}

// TestKeyHashFramesEachField checks that a key hash keeps apart two field
// lists with equal joined bytes. It also checks that the tag is in the key,
// and that sum64 is the big-endian head of the state hash.
func TestKeyHashFramesEachField(t *testing.T) {
	if newCacheKey("t").add("ab", "c").hex(16) == newCacheKey("t").add("a", "bc").hex(16) {
		t.Fatal("cache key: two field lists with the same joined bytes give one key")
	}
	if newStateHash("t").add("ab", "c").hex(8) == newStateHash("t").add("a", "bc").hex(8) {
		t.Fatal("state hash: two field lists with the same joined bytes give one hash")
	}
	if newCacheKey("t").add("a").hex(16) == newCacheKey("u").add("a").hex(16) {
		t.Fatal("the tag is not in the key")
	}
	state := newStateHash("t").add("a").addUint(7)
	var head [8]byte
	binary.BigEndian.PutUint64(head[:], state.sum64())
	if got := hex.EncodeToString(head[:]); got != state.hex(8) {
		t.Fatalf("sum64 = %s, hex(8) = %s", got, state.hex(8))
	}
}
