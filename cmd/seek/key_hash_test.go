package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"testing"

	"github.com/cespare/xxhash/v2"
)

// stateHashOf is the state hash of one text field, for the tests that check
// the properties of a state hash (determinism, no collision, no cut at a NUL
// byte).
func stateHashOf(s string) string { return newStateHash("test").add(s).hex(8) }

// lengthFramedField is the field framing that the row key and the model
// identity used before keyHash: the 8-byte little-endian length of value,
// then value.
func lengthFramedField(writer hash.Hash, value []byte) {
	var size [8]byte
	binary.LittleEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = writer.Write(size[:])
	_, _ = writer.Write(value)
}

// TestKeyHashKeepsRowKeyAndModelBytes checks that keyHash gives the bytes of
// the framing that wrote the stored row keys and the model identity. A change
// of one of them would embed every stored row again. A state hash must equal
// the xxHash64 of its framed fields, else each corpus builds again once.
func TestKeyHashKeepsRowKeyAndModelBytes(t *testing.T) {
	t.Run("row key prefix", func(t *testing.T) {
		want := sha256.New()
		for _, field := range []string{
			"seek-semantic-row-key-v1",
			semanticModelCompatibility,
			semanticRepresentationCompatibility(),
			semanticVectorCodec,
			semanticInferenceRuntime(),
		} {
			lengthFramedField(want, []byte(field))
		}
		if got := semanticRowKeyPrefix(); hex.EncodeToString(got) != hex.EncodeToString(want.Sum(nil)) {
			t.Fatalf("row key prefix = %x, want %x", got, want.Sum(nil))
		}
	})

	t.Run("model identity", func(t *testing.T) {
		model, tokenizer := []byte("model bytes"), []byte("tokenizer bytes")
		want := sha256.New()
		for _, field := range [][]byte{[]byte(semanticModelAlgorithmRevision), model, tokenizer} {
			lengthFramedField(want, field)
		}
		wantID := semanticModelAlgorithmRevision + "-" + hex.EncodeToString(want.Sum(nil)[:16])
		if got := semanticModelCompatibilityFor(model, tokenizer); got != wantID {
			t.Fatalf("model identity = %q, want %q", got, wantID)
		}
		// The empty fields keep the framing: the length of each field is in
		// the input.
		if semanticModelCompatibilityFor(nil, []byte("ab")) == semanticModelCompatibilityFor([]byte("ab"), nil) {
			t.Fatal("two field lists with the same joined bytes give one model identity")
		}
	})

	t.Run("state hash", func(t *testing.T) {
		want := xxhash.New()
		lengthFramedField(want, []byte("seek-test"))
		lengthFramedField(want, []byte("ab"))
		var value [8]byte
		binary.LittleEndian.PutUint64(value[:], 7)
		_, _ = want.Write(value[:])
		if got := newStateHash("seek-test").add("ab").addUint(7).sum64(); got != want.Sum64() {
			t.Fatalf("state hash = %x, want %x", got, want.Sum64())
		}
	})

	t.Run("content key", func(t *testing.T) {
		content := []byte("compressed library")
		digest := sha256.Sum256(content)
		if got := contentKey(content); got != hex.EncodeToString(digest[:16]) {
			t.Fatalf("content key = %s, want %x", got, digest[:16])
		}
	})
}

// TestKeyHashFramesEachField checks that a key hash keeps two field lists
// apart when their joined bytes are equal, and that sum64 is the big-endian
// head of the state hash.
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
