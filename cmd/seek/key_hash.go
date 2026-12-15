package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"io"

	"github.com/cespare/xxhash/v2"
)

// keyHash hashes a tag and a list of fields into a cache key or a state hash.
// A string or byte field goes in after its length as 8 little-endian bytes, a
// number as 8 little-endian bytes, and a raw field as it is. So two different
// field lists of one call site never give the same input, whatever bytes a
// field holds. The tag is the first field: it names the kind of key and its
// version. Change the tag when the field list of a kind changes.
//
// A cache key (a file or folder name, the row-key prefix) uses SHA-256: a
// collision would serve the data of another key. A state hash uses xxHash64:
// it is compared only with the state file of its own corpus, and the folder
// walk hashes every file with it.
//
// The framing is the one of the row key and the unit ID
// (appendSemanticUnitIDField). So the row-key prefix keeps its bytes, and no
// stored vector is embedded again.
type keyHash struct {
	h   hash.Hash
	buf [8]byte
}

// newCacheKey starts a SHA-256 key of the kind tag.
func newCacheKey(tag string) *keyHash { return (&keyHash{h: sha256.New()}).add(tag) }

// newStateHash starts an xxHash64 state hash of the kind tag.
func newStateHash(tag string) *keyHash { return (&keyHash{h: xxhash.New()}).add(tag) }

// add adds each field after its length.
func (k *keyHash) add(fields ...string) *keyHash {
	for _, field := range fields {
		binary.LittleEndian.PutUint64(k.buf[:], uint64(len(field)))
		_, _ = k.h.Write(k.buf[:])
		// xxhash.Digest writes a string with no copy (io.StringWriter): the
		// folder walk adds every file name. The SHA-256 digest copies it,
		// but a cache key is made a few times per command.
		_, _ = io.WriteString(k.h, field)
	}
	return k
}

// addBytes adds each field after its length.
func (k *keyHash) addBytes(fields ...[]byte) *keyHash {
	for _, field := range fields {
		binary.LittleEndian.PutUint64(k.buf[:], uint64(len(field)))
		_, _ = k.h.Write(k.buf[:])
		_, _ = k.h.Write(field)
	}
	return k
}

// addUint adds each value as 8 little-endian bytes.
func (k *keyHash) addUint(values ...uint64) *keyHash {
	for _, value := range values {
		binary.LittleEndian.PutUint64(k.buf[:], value)
		_, _ = k.h.Write(k.buf[:])
	}
	return k
}

// addRaw adds fixed with no length. Use it only for a value that has the same
// length at this place in every call (a fixed-size array).
func (k *keyHash) addRaw(fixed []byte) *keyHash {
	_, _ = k.h.Write(fixed)
	return k
}

// sum returns the whole sum.
func (k *keyHash) sum() []byte { return k.h.Sum(nil) }

// hex returns the hex of the first bytes bytes of the sum.
func (k *keyHash) hex(bytes int) string { return hex.EncodeToString(k.h.Sum(nil)[:bytes]) }

// sum64 is the first 8 bytes of the sum, big-endian: the xxHash64 value of a
// state hash. It does not allocate for a state hash.
func (k *keyHash) sum64() uint64 { return binary.BigEndian.Uint64(k.h.Sum(k.buf[:0])) }

// contentKey names one blob by its content: the hex of the first 16 bytes of
// its SHA-256. One blob needs no framing. The value of the USearch library is
// a field of every semantic manifest (semanticUSearchCompatibility), so it
// must not change: a new value would make every stored generation unusable
// and embed it again.
func contentKey(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:16])
}
