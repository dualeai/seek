package main

import (
	"path/filepath"
)

// corpusHashBytes is the byte length of a corpus ID hash (newCorpusID), and
// corpusHashHexLen is its length in hex. The GC enumerator keeps only the
// entries of the corpora directory with that hex shape (isCorpusHashName).
const (
	corpusHashBytes  = 16
	corpusHashHexLen = corpusHashBytes * 2
)

// corpusLayoutKeyBytes is the byte length of the layout key at the start of a
// corpus ID (corpusLayoutKey); corpusLayoutKeyHexLen is its length in hex.
const (
	corpusLayoutKeyBytes  = 4
	corpusLayoutKeyHexLen = corpusLayoutKeyBytes * 2
)

// corpusLayoutKey hashes the parts of a corpus ID that every corpus of one kind
// shares in this binary. These are the format versions and the build options
// (corpusFormatParts) and, for a Git node, the reader of committed content. A
// corpus that another committed reader built has another key, so a native delta
// never extends a shard family that another reader made. A change of one part
// gives every corpus of the kind a new name, which a new build fills. The GC
// evicts the corpora of another key (planOtherLayouts), and the budget counts
// them until then. It is computed per call: tests change the build options and
// the Zoekt version, and the hash costs about 1 µs.
func corpusLayoutKey(kind corpusKind) string {
	k := newCacheKey("seek-corpus-layout-v1").add("kind", string(kind)).add(corpusFormatParts()...)
	if kind == corpusKindGit {
		k.add("git_committed_backend", "native-v1")
	}
	return k.hex(corpusLayoutKeyBytes)
}

// corpusLayouts returns a test that reports a corpus ID of this binary: its
// first corpusLayoutKeyHexLen characters are the layout key of a corpus kind.
// It computes the keys once, for the loop of its caller.
func corpusLayouts() func(id corpusID) bool {
	folder, git := corpusLayoutKey(corpusKindFolder), corpusLayoutKey(corpusKindGit)
	return func(id corpusID) bool {
		if len(id) < corpusLayoutKeyHexLen {
			return false
		}
		key := string(id[:corpusLayoutKeyHexLen])
		return key == folder || key == git
	}
}

// newCorpusID names a corpus of kind: its layout key, then a hash of the parts
// that name its root. The ID keeps the corpusHashHexLen hex form that the GC
// enumerator reads (isCorpusHashName).
func newCorpusID(kind corpusKind, parts ...string) corpusID {
	root := newCacheKey("seek-corpus-root-v1").add(parts...).hex(corpusHashBytes - corpusLayoutKeyBytes)
	return corpusID(corpusLayoutKey(kind) + root)
}

// gitCorpusStateHash is the state of a Git node: the file identities of its
// work tree and Git common folder, and its repository state (addRepoState). The
// format versions and build options are in the corpus ID (corpusFormatParts). A
// state file is read only in its own corpus folder, so the state does not
// repeat them.
func gitCorpusStateHash(paths gitPaths, state repoState) string {
	h := newStateHash("seek-git-state-v4").add(
		pathIdentityOrClean(paths.RepoDir),
		pathIdentityOrClean(paths.CommonDir),
	)
	addRepoState(h, paths.RepoDir, state)
	return h.hex(8)
}

// pathIdentityOrClean returns the file identity (dev:ino) of path, so a state
// hash does not depend on the spelling of the path. The path can come from
// the operand, a .git file, a commondir file, or Git output. When stat fails,
// it returns the clean path.
func pathIdentityOrClean(path string) string {
	if id, err := filesystemIdentity(path); err == nil {
		return id
	}
	return filepath.Clean(path)
}
