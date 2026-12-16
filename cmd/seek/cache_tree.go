package main

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// This file is the one list of the cache. It holds the allow-list that the GC
// reads (seekCacheTree, corpusCacheNode). It also holds the folder names of
// the cache root and the corpus. It holds the path builders of the root
// folders, the assets, and the GC stamp. The file of each writer declares its
// other names: the corpus files, the Git index copies, the lock files, the
// build, generation, and swap folders. The Core ML compile, which one target
// builds, keeps its names and its node in its own file (coreMLCacheNode). Each
// entry of the tree uses the name that its writer uses. So the GC never
// removes a live path of this binary. Each cache object follows these rules:
//   - its name is a constant or a key from newCacheKey;
//   - a file is written by writeCacheFileAtomic; a folder is built aside (a
//     build folder, a staging folder) and published by one rename. An empty
//     marker (touchCacheMarker), a lock file, and a unit-store segment do not
//     use writeCacheFileAtomic, and their comments give the reason;
//   - a reader trusts it only after its own check (a format version, a
//     fileStamp, a digest), and a failed check rebuilds it;
//   - the index and the state files of a corpus change only under the corpus
//     locks (lock_table.go). Its .used marker and its .size ledger entry take
//     no lock;
//   - the GC keeps each name of the tree, each lock file (isLockFile), and a
//     temporary file of a held name while it is younger than cacheTempMaxAge.
//     It removes an aged one also from the root. It does not go into a folder
//     that it keeps whole (a generation, a corpus before sweepCorpus). Below
//     the root it removes all else.

// Folders of the cache root and of a corpus.
const (
	corporaDir          = "corpora"  // the corpora, the trash, the unit store
	rerankerDir         = "reranker" // ONNX Runtime, the model, and the compiled Core ML model
	semanticRuntimesDir = "semantic" // the vector-engine libraries
	semanticNumKongDir  = "numkong"
	gcTrashDir          = ".trash"     // in corporaDir
	semanticUnitsDir    = "units"      // in corporaDir
	corpusIndexDir      = "index"      // in a corpus: the shards and generations (node.indexDir)
	rerankerModelDir    = "model"      // in rerankerDir: the unpacked model, by its digest
	lateOnModelFileName = "model.onnx" // in lateOnModelDir
	semanticStagingDir  = "semantic"   // in a build folder: the staged vector generation
	overlayStagingDir   = "overlay"    // in a build folder: the staged overlay generation
)

// cacheCorporaDir is the folder of the corpora.
func cacheCorporaDir(cacheRoot string) string { return filepath.Join(cacheRoot, corporaDir) }

// corpusCacheDir is the folder of the corpus id (node.cacheDir).
func corpusCacheDir(cacheRoot string, id corpusID) string {
	return filepath.Join(cacheRoot, corporaDir, string(id))
}

// corpusIndexDirOf is the index folder of the corpus folder cacheDir
// (node.indexDir).
func corpusIndexDirOf(cacheDir string) string { return filepath.Join(cacheDir, corpusIndexDir) }

// corpusIndexGlob matches the index folder of every corpus of the cache.
func corpusIndexGlob(cacheRoot string) string {
	return filepath.Join(cacheCorporaDir(cacheRoot), "*", corpusIndexDir)
}

// semanticStagingDirOf is the staged vector generation of the build folder
// buildDir.
func semanticStagingDirOf(buildDir string) string { return filepath.Join(buildDir, semanticStagingDir) }

// overlayStagingDirOf is the staged overlay generation of the build folder
// buildDir.
func overlayStagingDirOf(buildDir string) string { return filepath.Join(buildDir, overlayStagingDir) }

// gcStampPath is the marker whose time throttles the GC (shouldRunGC).
func gcStampPath(cacheRoot string) string { return filepath.Join(cacheRoot, gcStampFile) }

// corpusUsedPath is the marker whose time is the last use of the corpus
// folder cacheDir (touchUsed).
func corpusUsedPath(cacheDir string) string { return filepath.Join(cacheDir, usedFile) }

// cacheTrashDir is the folder where the GC moves a corpus or an entry before
// it removes it (openTrash).
func cacheTrashDir(cacheRoot string) string {
	return filepath.Join(cacheRoot, corporaDir, gcTrashDir)
}

// cacheUnitsDir is the folder of the unit stores, one for each row-key prefix.
func cacheUnitsDir(cacheRoot string) string {
	return filepath.Join(cacheRoot, corporaDir, semanticUnitsDir)
}

// semanticUnitsDirFor is the store of one row-key prefix
// (semanticRowKeyPrefix): a new model, representation, codec, or inference
// runtime starts a new store.
func semanticUnitsDirFor(cacheRoot string) string {
	return filepath.Join(cacheUnitsDir(cacheRoot), hex.EncodeToString(semanticRowKeyPrefix()[:16]))
}

// lateOnRuntimeDir is the folder of the ONNX Runtime library of bundle:
// reranker/<version>/<sha256>.
func lateOnRuntimeDir(cacheRoot string, bundle lateOnRuntimeBundle) string {
	return filepath.Join(cacheRoot, rerankerDir, bundle.Version, bundle.SHA256)
}

// lateOnModelDir is the folder of the unpacked model:
// reranker/model/<semanticModelCompatibilityDigest>. The digest names the
// model. With a fixed path, one binary could load the model of another binary
// between its check and its open. That gives wrong vectors with no error.
func lateOnModelDir(cacheRoot string) string {
	return filepath.Join(cacheRoot, rerankerDir, rerankerModelDir, semanticModelCompatibilityDigest)
}

// semanticRuntimeDir is the folder of one vector-engine library:
// semantic/<engine>/<key>, where key names the bundled bytes.
func semanticRuntimeDir(cacheRoot, engineDir, key string) string {
	return filepath.Join(cacheRoot, semanticRuntimesDir, engineDir, key)
}

// semanticGenerationDir is the folder of the semantic generation of source in
// indexDir: semantic-<semanticGenerationKey(source)>.
func semanticGenerationDir(indexDir, source string) string {
	return filepath.Join(indexDir, semanticGenerationPrefix+semanticGenerationKey(source))
}

// cacheTempMaxAge is the age at which a temporary file of a held name, or a
// build folder, is a leftover. Some writers hold no lock (recordCorpusSize, the
// installs, the provider verdict), so a younger one can be in flight. A writer
// ends in seconds, and a live build writes its folder all the time.
const cacheTempMaxAge = time.Hour

// cacheNode is one folder of the allow-list: the names that this binary
// writes in it.
type cacheNode struct {
	// names maps each fixed name of the folder to its node. A nil node is a
	// file, or a folder that the GC keeps whole.
	names map[string]*cacheNode
	// allow reports the other names that this binary writes in dir. The tree
	// cannot list their values: a corpus ID, a Zoekt shard, a segment, a
	// generation. The GC keeps such a folder whole.
	allow func(dir, name string) bool
	// folder is the kind of the folder for the lock rows (isLockFile).
	folder lockFolder
	// keepUnknown keeps every name that the node does not hold. The cache root
	// has it, because other programs also write there. Frameworks name their
	// cache folder after the process, and SEEK_CACHE_DIR can name any folder.
	keepUnknown bool
	// temps are names that this binary writes in the folder but that the GC
	// removes. The temp rule still keeps a young temporary file of each, so a
	// write that runs now can end.
	temps []string
}

// holds reports a name that this binary writes in dir.
func (n *cacheNode) holds(dir, name string) bool {
	if _, ok := n.names[name]; ok || slices.Contains(n.temps, name) {
		return true
	}
	return n.allow != nil && n.allow(dir, name)
}

// cacheFolder is a folder node that holds one name, with child as its node.
func cacheFolder(name string, child *cacheNode) *cacheNode {
	return &cacheNode{names: map[string]*cacheNode{name: child}}
}

// installedFileMarker is the name of the empty marker beside the installed
// file fileName. It trusts the file while one stat sees it as info:
// <fileName>.<fileStampName>.ok (installPrivateAsset).
func installedFileMarker(fileName string, info os.FileInfo) string {
	return fileName + "." + fileStampName(info) + ".ok"
}

// assetCacheNode is the folder dir of one installed asset. It holds the file,
// its temporary files (the temp rule), and the marker of the file as it is now
// (installedFileMarker). A marker of another stamp names a file that is gone.
func assetCacheNode(dir, fileName string) *cacheNode {
	names := map[string]*cacheNode{fileName: nil}
	if info, ok := lstatRegular(filepath.Join(dir, fileName)); ok {
		names[installedFileMarker(fileName, info)] = nil
	}
	return &cacheNode{names: names}
}

// sweepCacheDir calls remove for each name in dir that node does not hold, and
// sweeps each held folder of names the same way. A lock file (isLockFile)
// stays, and so does every name of a node with keepUnknown, other than an aged
// temporary file of a held name. A temporary file of a held name
// (cacheTempBase) stays while it is younger than cacheTempMaxAge. It never
// goes into a symbolic link: DirEntry.IsDir is false for a link. So a held link
// stays as it is, and remove gets a link that is not held, never its target. It
// stops when ctx ends.
func sweepCacheDir(ctx context.Context, dir string, node *cacheNode, now time.Time, remove func(path string)) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		name := entry.Name()
		path := filepath.Join(dir, name)
		if child, ok := node.names[name]; ok {
			if child != nil && entry.IsDir() {
				sweepCacheDir(ctx, path, child, now, remove)
			}
			continue
		}
		// The temp rule comes first: an aged temporary file of a held name
		// goes also from a node that keeps unknown names (the cache root).
		if base, ok := cacheTempBase(name); ok && node.holds(dir, base) {
			if info, err := entry.Info(); err != nil || now.Sub(info.ModTime()) >= cacheTempMaxAge {
				remove(path)
			}
			continue
		}
		if node.keepUnknown || isLockFile(node.folder, name) || (node.allow != nil && node.allow(dir, name)) {
			continue
		}
		remove(path)
	}
}

// seekCacheTree is the allow-list of the cache root: every path that this
// binary writes there, with the keys of this binary. A key that cannot be
// computed keeps its whole folder. The corpus folders are left to runGC, which
// sweeps a corpus of this layout (sweepCorpus) and evicts one of another
// layout (evictForGC). It writes nothing: it builds keys and paths, stats the
// installed assets, and reads the provider verdict. So a dry run can call it.
func seekCacheTree(cacheRoot string) *cacheNode {
	reranker := &cacheNode{names: map[string]*cacheNode{
		rerankerModelDir: cacheFolder(semanticModelCompatibilityDigest, assetCacheNode(lateOnModelDir(cacheRoot), lateOnModelFileName)),
	}}
	if bundle, err := lateOnRuntimeForPlatform(); err == nil {
		reranker.names[bundle.Version] = cacheFolder(bundle.SHA256, assetCacheNode(lateOnRuntimeDir(cacheRoot, bundle), bundle.FileName))
	} else {
		reranker.keepUnknown = true // no runtime folder of this binary can be named
	}
	if name, node := coreMLCacheNode(cacheRoot); node != nil {
		reranker.names[name] = node
	}
	return &cacheNode{folder: inCacheRoot, keepUnknown: true, names: map[string]*cacheNode{
		gcStampFile: nil,
		corporaDir: {
			allow: func(_, name string) bool { return isCorpusHashName(name) },
			names: map[string]*cacheNode{
				gcTrashDir: nil, // openTrash empties it
				semanticUnitsDir: cacheFolder(filepath.Base(semanticUnitsDirFor(cacheRoot)), &cacheNode{
					// The budget evicts the segments, oldest first; a
					// temporary segment also ends in the extension.
					allow: func(_, name string) bool { return strings.HasSuffix(name, semanticUnitsSegmentExt) },
				}),
			},
		},
		rerankerDir: reranker,
		semanticRuntimesDir: {names: map[string]*cacheNode{
			semanticNumKongDir: cacheFolder(semanticNumKongAssetKey(), assetCacheNode(
				semanticRuntimeDir(cacheRoot, semanticNumKongDir, semanticNumKongAssetKey()), semanticNumKongRuntimeFileName)),
		}},
	}}
}

// corpusCacheNode is the allow-list of one corpus folder of this layout
// (sweepCorpus). The lock files stay through isLockFile. A private Git index
// copy of any stamp, and its walked marker, stay (isGitIndexCopyName): only
// pruneIndexCopies knows the current stamp.
var corpusCacheNode = &cacheNode{folder: inCorpus, allow: func(_, name string) bool { return isGitIndexCopyName(strings.TrimSuffix(name, gitIndexWalkedSuffix)) }, names: map[string]*cacheNode{
	usedFile: nil, corpusSizeFile: nil, stateFile: nil, headFile: nil, emptyFile: nil,
	// The marker of a torn swap must stay: recoverIncompleteSwap repairs the
	// family when it finds it.
	swappingMarkerFile:     nil,
	folderManifestFileName: nil, uncommittedManifestFileName: nil, committedGitStateFile: nil,
	lexicalMissingBlobsFile: nil, semanticMissingBlobsFile: nil, joinedGenerationFile: nil,
	semanticLineageFile: nil, bm25StatsFile: nil,
	corpusIndexDir: {names: map[string]*cacheNode{familyManifestFile: nil}, allow: indexNameAllowed},
}}

// indexNameAllowed admits the shards of the family and a build folder that is
// younger than cacheTempMaxAge. It also admits each semantic generation whose
// name is the key of the source in its own manifest. A build of this binary can
// bind such a generation or copy its rows, also when no descriptor binds it. A
// text-only rebuild removes the descriptor and keeps the generation. Every
// input of the key is also a check of the manifest. So a name that is not the
// key is a generation that no build of this binary can use. A build folder goes
// only after an hour, also under the build lock. Another kernel that gives the
// root the same device and inode uses the same folder, and its build holds no
// lock of this kernel.
func indexNameAllowed(dir, name string) bool {
	switch {
	case strings.HasSuffix(name, shardSuffix), strings.HasSuffix(name, metaSuffix):
		return true
	case strings.HasPrefix(name, buildDirPrefix):
		info, err := os.Lstat(filepath.Join(dir, name))
		return err == nil && time.Since(info.ModTime()) < cacheTempMaxAge
	case strings.HasPrefix(name, semanticGenerationPrefix):
		path := filepath.Join(dir, name)
		manifest, err := readSemanticManifestUnchecked(path)
		return err == nil && semanticGenerationDir(dir, manifest.Source) == path
	}
	return false
}
