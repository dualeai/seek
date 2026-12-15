package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"io"

	"github.com/cespare/xxhash/v2"
)

// keyHash hashes a tag and a list of fields into a cache key or a state hash. A
// string or byte field goes in after its length as 8 little-endian bytes. A
// number goes in as 8 little-endian bytes, and a raw field as it is. So two
// different field lists of one call site never give the same input, whatever
// bytes a field holds. The tag is the first field: it names the kind of key and
// its version. Change the tag when the field list of a kind changes.
//
// A cache key (a file or folder name, the row-key prefix) uses SHA-256: a
// collision would serve the data of another key. A state hash uses xxHash64: it
// is compared only with the state file of its own corpus. The folder walk
// hashes every file with it.
//
// The framing is the one of the row key and the unit ID (appendKeyField). So
// the row-key prefix keeps its bytes, and no stored vector is embedded again.
//
// A state hash holds its xxHash64 digest as a value, with no interface, so
// each write is a direct call. newStateHash inlines, so a state hash that its
// caller does not keep stays on the stack. BenchmarkComputeStateHash_Small gave
// 42.4 ns and 1 allocation (the hex string), against 65.0 ns and 4 with a
// hash.Hash digest.
type keyHash struct {
	// sha is the SHA-256 digest of a cache key, nil for a state hash.
	sha *shaKey
	// xx is the xxHash64 digest of a state hash.
	xx  xxhash.Digest
	buf [8]byte
}

// shaKey is the digest of a cache key with its own length buffer. A write
// through the hash.Hash interface moves its buffer to the heap. With that
// buffer in keyHash, each state hash would go to the heap too.
type shaKey struct {
	h   hash.Hash
	buf [8]byte
}

// newCacheKey starts a SHA-256 key of the kind tag.
func newCacheKey(tag string) *keyHash {
	return (&keyHash{sha: &shaKey{h: sha256.New()}}).add(tag)
}

// stateHashStart is a reset xxHash64 digest. Each state hash starts as a copy
// of it, so newStateHash makes no call before add.
var stateHashStart = *xxhash.New()

// newStateHash starts an xxHash64 state hash of the kind tag.
func newStateHash(tag string) *keyHash {
	return (&keyHash{xx: stateHashStart}).add(tag)
}

// add adds each field after its length.
func (k *keyHash) add(fields ...string) *keyHash {
	for _, field := range fields {
		k.addWord(uint64(len(field)))
		if k.sha != nil {
			// The SHA-256 digest copies the string, but a cache key is
			// made a few times per command.
			_, _ = io.WriteString(k.sha.h, field)
		} else {
			_, _ = k.xx.WriteString(field)
		}
	}
	return k
}

// addBytes adds each field after its length.
func (k *keyHash) addBytes(fields ...[]byte) *keyHash {
	for _, field := range fields {
		k.addWord(uint64(len(field)))
		if k.sha != nil {
			_, _ = k.sha.h.Write(field)
		} else {
			_, _ = k.xx.Write(field)
		}
	}
	return k
}

// addUint adds each value as 8 little-endian bytes.
func (k *keyHash) addUint(values ...uint64) *keyHash {
	for _, value := range values {
		k.addWord(value)
	}
	return k
}

// addWord writes value as 8 little-endian bytes: a length or a number.
func (k *keyHash) addWord(value uint64) {
	if k.sha != nil {
		binary.LittleEndian.PutUint64(k.sha.buf[:], value)
		_, _ = k.sha.h.Write(k.sha.buf[:])
		return
	}
	binary.LittleEndian.PutUint64(k.buf[:], value)
	_, _ = k.xx.Write(k.buf[:])
}

// appendKeyField appends one string or byte field of a key: its length
// (appendKeyLength), then the field. A key that hashes one buffer, such as the
// unit ID (makeSemanticUnitIDBuffered), frames its fields with it.
func appendKeyField[T ~string | ~[]byte](buf []byte, field T) []byte {
	return append(appendKeyLength(buf, len(field)), field...)
}

// appendKeyTokenIDs appends each token ID of a row key as 4 little-endian
// bytes (makeSemanticRowKey). The IDs need no length: each has the same width,
// and the row key prefix before them has a fixed size.
func appendKeyTokenIDs(buf []byte, ids []int) []byte {
	for _, id := range ids {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(id))
	}
	return buf
}

// appendKeyLength appends n as 8 little-endian bytes: the length before a
// field of a key.
func appendKeyLength(buf []byte, n int) []byte {
	return binary.LittleEndian.AppendUint64(buf, uint64(n))
}

// sum returns the whole sum: 32 bytes for a cache key, and for a state hash
// its xxHash64 value as 8 big-endian bytes.
func (k *keyHash) sum() []byte {
	if k.sha != nil {
		return k.sha.h.Sum(nil)
	}
	return binary.BigEndian.AppendUint64(nil, k.xx.Sum64())
}

// hex returns the hex of the first bytes bytes of the sum.
func (k *keyHash) hex(bytes int) string {
	if k.sha != nil {
		return hex.EncodeToString(k.sha.h.Sum(nil)[:bytes])
	}
	binary.BigEndian.PutUint64(k.buf[:], k.xx.Sum64())
	return hex.EncodeToString(k.buf[:bytes])
}

// sum64 is the first 8 bytes of the sum, big-endian: the xxHash64 value of a
// state hash.
func (k *keyHash) sum64() uint64 {
	if k.sha != nil {
		return binary.BigEndian.Uint64(k.sha.h.Sum(nil))
	}
	return k.xx.Sum64()
}

// contentKey names one blob by its content: the hex of the first 16 bytes of
// its SHA-256. One blob needs no framing.
func contentKey(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:16])
}
