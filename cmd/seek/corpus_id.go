package main

import (
	"path/filepath"
	"strconv"
)

// corpusHashBytes is the byte length of a corpus ID hash (newCorpusID), and
// corpusHashHexLen is its length in hex. The GC enumerator keeps only the
// entries of the corpora directory with that hex shape (isCorpusHashName).
const (
	corpusHashBytes  = 16
	corpusHashHexLen = corpusHashBytes * 2
)

func newCorpusID(parts ...string) corpusID {
	return corpusID(newCacheKey("seek-corpus-v1").add(parts...).hex(corpusHashBytes))
}

// indexOptionsHash hashes the build options and the format versions that
// decide the shard content. A change of one gives a new corpus ID
// (corpusFormatParts).
func indexOptionsHash() string {
	return newCacheKey("seek-index-options-v1").add(
		"ctags_must_succeed", "true",
		// TrigramMax always equals SizeMax (indexBuildOptions), so size_max
		// covers both.
		"size_max", strconv.FormatInt(documentContentLimit, 10),
		"shard_max", strconv.Itoa(shardMax),
		"document_naming", seekDocumentNamingVersion,
		"zoekt_compatibility", zoektCompatibilityVersion,
	).hex(corpusHashBytes)
}

// gitCorpusStateHash is the state of a Git node: the file identities of its
// work tree and Git common folder, and its repository state
// (repoStateFingerprint). The format versions and build options are in the
// corpus ID (corpusFormatParts), and a state file is read only in its own
// corpus folder, so the state does not repeat them.
func gitCorpusStateHash(paths gitPaths, state repoState) string {
	return newStateHash("seek-git-state-v3").add(
		pathIdentityOrClean(paths.RepoDir),
		pathIdentityOrClean(paths.CommonDir),
		repoStateFingerprint(paths.RepoDir, state),
	).hex(8)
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
