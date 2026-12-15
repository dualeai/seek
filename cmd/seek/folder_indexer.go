package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"
	"github.com/sourcegraph/zoekt/query"
)

// maxFolderDeltaShards is the most shards that a folder family can hold above
// its last full build (folderManifest.BaseShards) when a delta starts. Above
// it, the build rebuilds the family in full. The build checks the count only
// when a delta starts, and one delta can add a whole index window of shards.
// The count leaves out the shards of the full build: a full rebuild writes
// them again, so it cannot reduce them.
// folderManifestFileName holds the folderManifest of the last build, in
// format folderManifestVersion.
const (
	maxFolderDeltaShards   = 64
	folderManifestVersion  = 3
	folderManifestFileName = ".folder-manifest"
)

// folderChecksumTable is the CRC-64 table of Zoekt's document checksum
// (FileMatch.Checksum), so a delta can compare a file with its indexed copy.
var folderChecksumTable = crc64.MakeTable(crc64.ISO)

// folderCandidate is one regular file that a folder walk selected, with the
// stat values that the state hash and the folder manifest compare.
type folderCandidate struct {
	name  string
	path  string
	mode  os.FileMode
	size  int64
	mtime int64
	// ctime moves on every write and on every metadata change. So the walk
	// sees a rewrite that keeps the size and puts the old mtime back.
	ctime int64
	dev   uint64
	ino   uint64
	// dataless marks a cloud-only file: it is indexed by name only, so the
	// build never reads its bytes and never makes the system download them.
	dataless bool
}

// heldBytes is the content bytes that the shard document of the file holds,
// with marker as shardHeldBytes takes it. Seek has no bytes of a cloud-only
// file, so the file counts as its marker.
func (c folderCandidate) heldBytes(marker int64) int64 {
	return shardHeldBytes(marker, c.size, c.dataless)
}

// indexedBytes is the content that the index reads for the file: none for a
// file indexed by name only.
func (c folderCandidate) indexedBytes() int64 {
	if c.dataless || !documentContentFits(c.size) {
		return 0
	}
	return c.size
}

// seedFolderDelta links the live family into buildDir for a delta and reports
// whether the delta can run. A full build links no seed, so after a link error
// it cleans buildDir and builds in full, as after a failed delta.
func seedFolderDelta(buildDir, repoName string, paths []string) bool {
	if err := seedFamilyFiles(buildDir, paths); err != nil {
		slog.Debug("Folder delta seed failed; full rebuild", "error", err)
		cleanRepositoryShards(buildDir, repoName)
		return false
	}
	return true
}

// folderFamilyUsable checks the current shard family after the build lock is
// acquired. A peer can publish after the pre-lock scan. One surviving shard is
// not sufficient because the manifest can record more family members.
func folderFamilyUsable(indexDir string) bool {
	sc, err := scanFamilyOptional(indexDir)
	return err == nil && sc.familyComplete()
}

// ensureFolderCorpusFreshWithExecution makes the Zoekt family and, when
// enabled, its semantic generation describe one captured folder state. The
// lexical and semantic builds that are due run at the same time. It activates
// the joined descriptor last, under the publish lock. A semantic failure leaves
// the Zoekt family searchable. When a peer holds the build lock, it serves the
// current shards (corpusStale). But when the text index holds the walk state
// and only the vectors miss, it waits for the peer's build (lockBuild). A
// search whose filters select part of the files builds the vectors of those
// files only (semanticDemand). A later search adds the files that it needs. A
// warm search whose vectors hold its files hands its read to the node read
// (demand.warm).
func ensureFolderCorpusFreshWithExecution(ctx context.Context, plan node, execution searchExecution, demand *semanticDemand) (corpusIndexState, error) {
	// A folder corpus has no commit, so the head test does not apply.
	semanticRequired := execution.buildsVectors("")
	// vectorsReady: the bound vectors hold every row of this search; a hit
	// can leave the read in demand.warm.
	vectorsReady := func(state string) bool { return !semanticRequired || demand.ready(ctx, state) }
	cachedState := readStateFile(plan.cacheDir)
	// One scan checks both shard presence and manifest agreement. Presence
	// alone accepts any one surviving shard; the manifest detects missing or
	// changed family members.
	warmScan, warmScanErr := scanFamilyOptional(plan.indexDir)
	if warmScanErr != nil {
		return corpusSearchable, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, warmScanErr)
	}
	hasShards := warmScan.familyComplete()

	var stateHash string
	var selected []folderCandidate
	var selectedCount int
	stateReady := false
	selectedLoaded := false

	// A leftover .swapping marker means that a publish stopped during its swap,
	// and the family may be torn. Skip the warm fast path, so that lockBuild
	// below repairs it (recoverIncompleteSwap).
	swapPending := readCacheFile(plan.cacheDir, swappingMarkerFile) != ""

	// The graph expansion's walk serves every preparation of the command: its
	// state and its files. After a route sees a change, the node walks again.
	if walk, ok := plan.folder.current(); ok {
		stateHash, selected, selectedCount = walk.stateHash, walk.selected, len(walk.selected)
		stateReady, selectedLoaded = true, true
	} else if cachedState != "" && !swapPending {
		var err error
		stateHash, selectedCount, err = folderCorpusFingerprint(ctx, plan)
		if err != nil {
			return corpusSearchable, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, err)
		}
		stateReady = true
	}
	if stateReady && !swapPending {
		if cachedState == stateHash {
			if selectedCount == 0 {
				return corpusKnownEmpty, nil
			}
			if hasShards && vectorsReady(stateHash) {
				return corpusSearchable, nil
			}
		}
	}

	if err := os.MkdirAll(plan.indexDir, 0o755); err != nil {
		return corpusSearchable, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, fmt.Errorf("create folder index directory: %w", err))
	}

	// The text index holds the walk state, and only the vectors miss this
	// search. The warm check above did not return, and it reports ready when
	// the search needs no vectors. A peer that holds the build lock can add
	// them. So wait for its build and check its result (peerReady), and do not
	// serve the shards with no vectors.
	var peerReady func(context.Context) bool
	peerServed := false
	if stateReady && !swapPending && cachedState == stateHash && hasShards {
		peerReady = func(peerCtx context.Context) bool {
			peerServed = demand.ready(peerCtx, stateHash)
			return peerServed
		}
	}
	unlock, ctx, acquired, err := plan.lockBuild(ctx, peerReady)
	switch {
	case peerReady != nil && errors.Is(err, errLockWaitEnded):
		// The user ended the wait. The text index holds the walk state:
		// serve it, as a search that does not wait does.
		return corpusStale, nil
	case err != nil:
		return corpusSearchable, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, err)
	case peerServed:
		// The peer's vectors hold this search: a hit can leave its read in
		// demand.warm.
		return corpusSearchable, nil
	case !acquired:
		// A peer builds and shards exist: serve the last complete index
		// (corpusStale).
		return corpusStale, nil
	}
	defer unlock()

	// The node walks again under the lock when it has no state, or a file
	// count with no file list. It also walks again when a peer published
	// another state.
	walk := !stateReady || (!selectedLoaded && selectedCount > 0)
	if stateReady {
		if latestState := readStateFile(plan.cacheDir); latestState == stateHash {
			if selectedCount == 0 {
				return corpusKnownEmpty, nil
			}
			// A peer can publish a family after the pre-lock scan, so scan
			// again when that scan found no complete family. Use the same test
			// as the warm path: presence alone would accept one surviving shard
			// of a torn family.
			if (hasShards || folderFamilyUsable(plan.indexDir)) && vectorsReady(stateHash) {
				return corpusSearchable, nil
			}
		} else if latestState != cachedState {
			walk = true
		}
	}
	if walk {
		var err error
		stateHash, selected, err = folderCorpusState(ctx, plan)
		if err != nil {
			deleteStateFiles(plan.cacheDir)
			return corpusSearchable, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, err)
		}
		selectedCount = len(selected)
	}
	if readStateFile(plan.cacheDir) == stateHash {
		if selectedCount == 0 {
			return corpusKnownEmpty, nil
		}
		if hasShards && vectorsReady(stateHash) {
			return corpusSearchable, nil
		}
	}

	repoName := folderRepoName(plan)
	// Start a delta build only from the complete family recorded by the last
	// publish. A missing, extra, or resized shard or sidecar requires a full
	// build (matchesManifest). A full build starts in an empty temporary
	// directory.
	sc, scErr := scanFamily(plan.indexDir)
	if scErr != nil {
		return corpusSearchable, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, scErr)
	}
	in := folderBuildInputs{
		stateHash:    stateHash,
		currentState: readStateFile(plan.cacheDir),
		hasShard:     sc.hasShard(familyAll),
		intact:       sc.matchesManifest(),
		vectors:      semanticRequired,
	}
	// present: a valid generation of the state exists; keep: the files that it
	// holds (coveredFiles: nil for every file, empty for none).
	present, keep := false, map[string]struct{}{}
	if in.vectors {
		present, keep = demand.stateCoverage(stateHash)
		in.semanticPresent = present && keep == nil
	}
	build := decideFolderBuild(in)
	if build.tornWarn {
		slog.Warn("Folder shard family does not match its manifest; rebuilding it in full",
			"path", plan.indexDir)
	}
	// The published family is the one this scan describes. Every failure below
	// happens before the publish at the end of this function, so a failure
	// cannot have changed it. Then .state can stay when the family is usable
	// (build.keepState), and with it the delta base. .state alone decides
	// whether the next build can be a delta. Without it, each stopped build
	// would rebuild in full a family that is still correct on disk.
	//
	// dropStateUnlessPublished clears the cached state only when no usable
	// family survives. Every caller below sits before the publish.
	dropStateUnlessPublished := func() {
		if !build.keepState {
			deleteStateFiles(plan.cacheDir)
		}
	}
	semanticSource := plan.folderSemanticSource(stateHash)

	// Build in a temporary directory, then publish under the lock. A delta
	// build needs the prior shards, so seed them with hard links; a full build
	// ignores them.
	var buildDir string
	if build.lexical || build.semantic {
		buildDir, err = newBuildDir(plan.indexDir)
		if err != nil {
			return corpusSearchable, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, err)
		}
		defer discardBuildDir(buildDir)
	}
	if build.delta {
		build.delta = seedFolderDelta(buildDir, repoName, sc.paths(familyAll))
	}
	indexedAny := !build.lexical && selectedCount > 0
	semanticBuilt := false
	semanticCovered := false
	semanticStaging := semanticStagingDirOf(buildDir)
	var lexicalErr, semanticErr error
	if (build.lexical || build.semantic) && selectedCount > 0 {
		if err := checkCtagsCached(); err != nil {
			dropStateUnlessPublished()
			return corpusSearchable, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, err)
		}
	}
	var lexicalBuild func()
	// tombstoned is the content that deltas tombstoned since the last full
	// build, markers the marker bytes of each selected file, and baseShards
	// the shard count of the last full build, for the folder manifest.
	var tombstoned int64
	var markers []int64
	var baseShards int
	if build.lexical && selectedCount > 0 {
		lexicalBuild = func() {
			indexedAny, tombstoned, markers, baseShards, lexicalErr = indexFolderDocuments(
				ctx,
				plan,
				buildDir,
				selected,
				execution.resources.cpuLimit(),
				build.delta,
				in.currentState,
			)
		}
	}
	var semanticBuild func()
	if build.semantic && selectedCount > 0 {
		semanticBuild = func() {
			// The files of a filtered search: found here, beside the text
			// build when the text family is not current (vectorFiles).
			files, partial := demand.vectorFiles(ctx, stateHash, !build.lexical, keep, selected)
			if files == nil {
				// No file is due (vectorFiles). A generation of the state, if
				// any, holds the selection, or the selection failed and the
				// read meets that error. The activation binds that generation.
				semanticCovered = present
				return
			}
			// Folders that hold this one, or that it holds, find its
			// generations by lineage.
			lineage := plan.semanticFolderLineage()
			_ = writeCacheFile(plan.cacheDir, semanticLineageFile, lineage)
			semanticErr = runSemanticBuild(ctx, execution.model, func(embedder semanticModel) error {
				return buildSemanticFolderGeneration(ctx, files, plan.indexDir, lineage, plan.modelPathBase(),
					semanticStaging, semanticSource, embedder, execution.resources, partial)
			})
			semanticBuilt = semanticErr == nil
		}
	}
	runJoinedIndexBuilds(lexicalBuild, semanticBuild)
	if lexicalErr != nil {
		dropStateUnlessPublished()
		// The build loop keeps an add error over a later cancel. A cancel
		// while the producer drains still ends the search, not the index.
		if ctxErr := ctx.Err(); ctxErr != nil {
			lexicalErr = ctxErr
		}
		return corpusSearchable, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, lexicalErr)
	}
	if semanticErr != nil &&
		!execution.semanticDegraded(ctx, plan.displayRoot, "Semantic folder index build failed; keeping lexical search", semanticErr) {
		return corpusSearchable, ctx.Err()
	}

	// The index holds the bytes that each file had when the build read it,
	// under the state of the walk. A file that changed after the walk is a
	// change for the next search. Its stat then differs, so the next delta
	// reads it again.

	activateSemantic := func() {
		removeJoinedGeneration(plan.cacheDir)
		if !semanticRequired {
			return
		}
		var activationErr error
		if semanticBuilt {
			// Validate the new generation once, then bind it. It replaces a
			// partial generation of the state, whose files it holds too.
			activationErr = publishSemanticGeneration(plan.indexDir, semanticStaging, semanticSource, present)
		}
		if activationErr == nil && (semanticBuilt || in.semanticPresent || semanticCovered) {
			activationErr = plan.bindSemanticGenerations(stateHash, semanticSource, "")
		}
		if activationErr != nil {
			semanticErr = activationErr
			slog.Debug(
				"Semantic folder index activation failed; keeping lexical search",
				"provider", semanticProviderName(),
				"error", activationErr,
			)
		}
	}

	if build.lexical {
		// Publish the shard family and state while the publish lock excludes
		// readers. The joined descriptor is the last activation record.
		if err := plan.publishGeneration(ctx, buildDir, func() error {
			if err := writeStateFile(plan.cacheDir, stateHash); err != nil {
				return err
			}
			activateSemantic()
			return nil
		}); err != nil {
			if errors.Is(err, errCorpusEvicted) {
				return corpusSearchable, nil
			}
			return corpusSearchable, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, err)
		}
	} else if semanticRequired && (build.semantic || !plan.joinedGenerationsMatch(stateHash, semanticSource, "")) {
		pub, _, publishErr := corpusLock.waitExisting(ctx, plan.cacheDir, lockExclusive)
		if publishErr != nil {
			if errors.Is(publishErr, errCorpusEvicted) {
				return corpusSearchable, nil
			}
			return corpusSearchable, newCorpusError(corpusKindFolder, plan.root, plan.indexDir, publishErr)
		}
		if readStateFile(plan.cacheDir) == stateHash && folderFamilyUsable(plan.indexDir) {
			activateSemantic()
		}
		pub.release()
	}

	if semanticErr != nil && !build.lexical {
		return corpusSearchable, nil
	}

	// Only a later build reads the folder state manifest. Searchers do not read
	// it, so it can be written after the publish lock is released. With no
	// lexical build, the published state is stateHash, so the manifest of that
	// build stays, with its tombstoned bytes.
	if build.lexical && selectedCount > 0 {
		if err := writeFolderManifest(plan.cacheDir, stateHash, selected, tombstoned, markers, baseShards); err != nil {
			slog.Debug("Failed to write folder manifest", "error", err)
		}
	}
	if !indexedAny {
		return corpusKnownEmpty, nil
	}
	return corpusSearchable, nil
}

// indexFolderDocuments indexes selected into dir, the build directory. It makes
// a delta on the prior shards in dir when tryDelta holds and the shard cap
// admits the family (folderDeltaShardLimitExceeded). Else, or when the delta
// fails, it makes a full build. It returns the bytes that deltas tombstoned
// since the last full build (zero after a full build). For the folder manifest,
// it also returns the marker bytes of each file by index of selected
// (nameOnlyMarkerBytes). Its fourth result is the shard count of the last full
// build (folderManifest.BaseShards). A read error that can pass fails the build
// with a folderReadError.
func indexFolderDocuments(
	ctx context.Context,
	plan node,
	dir string,
	selected []folderCandidate,
	parallelism int,
	tryDelta bool,
	cachedState string,
) (bool, int64, []int64, int, error) {
	repoName := folderRepoName(plan)
	if tryDelta {
		// The delta reads the manifest of the cached state. A missing one
		// records no base, so the cap then counts every shard.
		var cached *folderManifest
		base := 0
		if manifest, ok := readFolderManifest(plan.cacheDir, cachedState); ok {
			cached = &manifest
			base = manifest.BaseShards
		}
		shardCount := repositoryShardCount(dir, repoName)
		if shardCount > 0 && !folderDeltaShardLimitExceeded(shardCount, base) {
			indexedAny, tombstoned, markers, err := indexFolderDocumentsDelta(ctx, plan, dir, selected, parallelism, cached)
			if err == nil {
				return indexedAny, tombstoned, markers, base, nil
			}
			// Log why the delta fell back to a full build: its payload
			// reached the window, its tombstones need a compaction, or the
			// delta failed.
			switch {
			case errors.Is(err, errDeltaPayloadExceedsWindow):
				slog.Debug("Folder delta payload exceeds window threshold; full rebuild", "error", err)
			case errors.Is(err, errDeltaCompaction):
				slog.Debug("Folder deltas tombstoned as many bytes as the folder holds; full rebuild")
			default:
				slog.Debug("Folder delta indexing failed, falling back to full rebuild", "error", err)
			}
		} else if shardCount > 0 {
			slog.Debug("Folder delta shard limit reached, falling back to full rebuild", "shards", shardCount, "base_shards", base)
		}
	}
	read, done := newReadStop(ctx)
	defer done()
	markers := make([]int64, len(selected))
	fileCh := streamFolderFilesWithMarkers(read.ctx, selected, parallelism, read.stop, markers)
	indexed, err := indexDocuments(read.ctx, dir, repoName, plan.root, fileCh, parallelism)
	if readErr := read.err(); readErr != nil {
		return false, 0, nil, 0, readErr
	}
	if err != nil {
		return indexed, 0, markers, 0, err
	}
	// A full build prunes the older shards (indexDocumentsWithRepository),
	// so dir holds only its shards.
	return indexed, 0, markers, repositoryShardCount(dir, repoName), nil
}

// folderDeltaShardLimitExceeded reports a folder family that a delta must not
// extend. That family has fewer shards than its full base, or more than
// maxFolderDeltaShards shards above it. base is 0 when no manifest records it.
func folderDeltaShardLimitExceeded(current, base int) bool {
	return current < base || current-base > maxFolderDeltaShards
}

// indexFolderDocumentsDelta writes the changed files of the folder into a delta
// on the prior shards in dir. It runs up to parallelism shard jobs at the same
// time. A delta of removals only adds no document; Zoekt then writes only the
// tombstones (indexDeltaDocumentsWithRepository). It returns the bytes that
// deltas tombstoned since the last full build, and the markers of
// indexFolderDocuments. cached is the manifest of the cached state, or nil. It
// returns errDeltaCompaction when the tombstoned bytes reach both the live
// bytes and one shard (deltaNeedsCompaction). The rule runs before the reads,
// with an upper bound of each unread file's shard bytes (unreadFileMarker). It
// runs again after them, with the bytes that each read file's shard document
// holds. It returns errDeltaPayloadExceedsWindow when the changed content
// reaches the build's window, with or without a manifest of the cached state.
// With no such manifest, the dead bytes are what the shards list beyond the
// live files. So a missing, failed, or older manifest does not reset them.
func indexFolderDocumentsDelta(
	ctx context.Context,
	plan node,
	dir string,
	selected []folderCandidate,
	parallelism int,
	cached *folderManifest,
) (bool, int64, []int64, error) {
	repoName := folderRepoName(plan)
	var changedDocs []fileContent
	var changedPaths []string
	var tombstoned int64
	markers := make([]int64, len(selected))
	for i := range markers {
		markers[i] = unreadFileMarker
	}
	if cached != nil {
		manifest := *cached
		tombstoned = manifest.DeadBytes + folderManifestDiff(selected, manifest, markers)
		if deltaNeedsCompaction(tombstoned, folderLiveBytes(selected, markers)) {
			return false, 0, nil, errDeltaCompaction
		}
		var err error
		changedDocs, changedPaths, err = changedFolderDocumentsFromManifest(ctx, selected, manifest, indexWindow(ctx))
		if err != nil {
			return false, 0, nil, err
		}
		setFolderMarkers(selected, changedDocs, markers)
		if deltaNeedsCompaction(tombstoned, folderLiveBytes(selected, markers)) {
			return false, 0, nil, errDeltaCompaction
		}
	} else {
		// With no manifest, the shards give the dead content. They list the
		// content and name bytes of every document since the last full build,
		// and the live files hold the rest.
		oldChecksums, shardBytes, err := enumerateIndexedFolderChecksums(ctx, dir, repoName)
		if err != nil {
			return false, 0, nil, err
		}
		// Before the reads, each file counts at an upper bound of its shard
		// bytes (unreadFileMarker). So these dead bytes are a lower bound, and
		// the rule cannot fire too early.
		if deltaNeedsCompaction(shardBytes-folderLiveBytesWithNames(selected, markers), folderLiveBytes(selected, markers)) {
			return false, 0, nil, errDeltaCompaction
		}
		changedDocs, changedPaths, err = changedFolderDocuments(ctx, selected, oldChecksums, markers, indexWindow(ctx))
		if err != nil {
			return false, 0, nil, err
		}
		for _, doc := range changedDocs {
			shardBytes += int64(len(doc.name)) + heldContentBytes(doc)
		}
		tombstoned = max(shardBytes-folderLiveBytesWithNames(selected, markers), 0)
		if deltaNeedsCompaction(tombstoned, folderLiveBytes(selected, markers)) {
			return false, 0, nil, errDeltaCompaction
		}
	}
	if len(changedPaths) == 0 {
		return len(selected) > 0, tombstoned, markers, nil
	}
	// Both paths stop at the build's window. changedFolderDocumentsFromManifest
	// stops before it reads the file that brings the changed size to it.
	// changedFolderDocuments stops when the changed content reaches it. So the
	// one delta Builder holds less than a window of content until its Finish.
	indexedAny, err := indexDeltaDocuments(dir, repoName, plan.root, changedDocs, parallelism, changedPaths)
	return indexedAny, tombstoned, markers, err
}

// folderLiveBytes returns the content bytes that the shard documents of
// selected hold, with markers by index (folderCandidate.heldBytes).
func folderLiveBytes(selected []folderCandidate, markers []int64) int64 {
	var live int64
	for i, candidate := range selected {
		live += candidate.heldBytes(markers[i])
	}
	return live
}

// folderLiveBytesWithNames is folderLiveBytes with the name bytes, as Zoekt
// counts a document in zoekt.RepoStats.ContentBytes.
func folderLiveBytesWithNames(selected []folderCandidate, markers []int64) int64 {
	live := folderLiveBytes(selected, markers)
	for _, candidate := range selected {
		live += int64(len(candidate.name))
	}
	return live
}

// folderManifestDiff compares selected with the manifest in one pass; both
// are sorted by name. It copies the marker of each unchanged entry to markers,
// by index of selected. A changed file keeps its marker of unreadFileMarker
// until it is read. It returns the held bytes of the entries that a delta to
// selected tombstones: each changed and each removed file. It reads no file.
func folderManifestDiff(selected []folderCandidate, manifest folderManifest, markers []int64) int64 {
	var tombstoned int64
	selectedIndex, manifestIndex := 0, 0
	for selectedIndex < len(selected) && manifestIndex < len(manifest.Files) {
		candidate, old := selected[selectedIndex], manifest.Files[manifestIndex]
		switch {
		case candidate.name == old.Name:
			if folderManifestFileMatchesCandidate(old, candidate) {
				markers[selectedIndex] = old.Marker
			} else {
				tombstoned += old.heldBytes()
			}
			selectedIndex++
			manifestIndex++
		case candidate.name < old.Name:
			selectedIndex++
		default:
			tombstoned += old.heldBytes()
			manifestIndex++
		}
	}
	for _, old := range manifest.Files[manifestIndex:] {
		tombstoned += old.heldBytes()
	}
	return tombstoned
}

// setFolderMarkers sets the marker of each read document in markers, by index
// of selected.
func setFolderMarkers(selected []folderCandidate, docs []fileContent, markers []int64) {
	if len(docs) == 0 {
		return
	}
	read := make(map[string]int64, len(docs))
	for _, doc := range docs {
		read[doc.name] = nameOnlyMarkerBytes(doc)
	}
	for i, candidate := range selected {
		if marker, ok := read[candidate.name]; ok {
			markers[i] = marker
		}
	}
}

// enumerateIndexedFolderChecksums returns the content checksum of each live
// document of repoName in indexDir. It also returns the content and name
// bytes that its shards hold, with the tombstoned documents
// (zoekt.RepoStats.ContentBytes).
func enumerateIndexedFolderChecksums(ctx context.Context, indexDir, repoName string) (map[string]uint64, int64, error) {
	searchers, err := loadShards(indexDir)
	if err != nil {
		return nil, 0, err
	}
	defer closeShards(searchers)

	// Every document: 0 would become Zoekt's default of 100,000 (SetDefaults).
	opts := zoekt.SearchOptions{ShardMaxMatchCount: math.MaxInt}
	oldChecksums := make(map[string]uint64)
	var shardBytes int64
	for _, searcher := range searchers {
		list, err := zoektList(ctx, searcher)
		if err != nil {
			return nil, 0, err
		}
		for _, repo := range list.Repos {
			if repo.Repository.Name == repoName {
				shardBytes += repo.Stats.ContentBytes
			}
		}
		result, err := zoektSearch(ctx, searcher, &query.Const{Value: true}, &opts)
		if err != nil {
			return nil, 0, err
		}
		for _, file := range result.Files {
			if file.Repository != repoName {
				continue
			}
			if len(file.Checksum) != crc64.Size {
				return nil, 0, fmt.Errorf("indexed checksum missing for %s", file.FileName)
			}
			oldChecksums[file.FileName] = binary.BigEndian.Uint64(file.Checksum)
		}
	}
	return oldChecksums, shardBytes, nil
}

// changedFolderDocuments finds the changed files by content checksum, for a
// cached state with no matching manifest. It reads every selected file and
// sets its marker bytes in markers, by index (nameOnlyMarkerBytes). It keeps
// only the changed documents. It returns errDeltaPayloadExceedsWindow when
// the content that they hold reaches window, as the manifest path does
// (changedFolderDocumentsFromManifest). The one delta Builder holds them all
// until its Finish.
func changedFolderDocuments(ctx context.Context, selected []folderCandidate, oldChecksums map[string]uint64, markers []int64, window int64) ([]fileContent, []string, error) {
	changedDocs := make([]fileContent, 0, 1)
	changedPaths := make([]string, 0, 1)
	seen := make(map[string]struct{}, len(selected))
	var changedContent int64
	keep := func(doc fileContent) error {
		changedContent += heldContentBytes(doc)
		if changedContent >= window {
			return errDeltaPayloadExceedsWindow
		}
		changedDocs = append(changedDocs, doc)
		return nil
	}

	for i, candidate := range selected {
		seen[candidate.name] = struct{}{}
		doc, err := readFolderDocument(ctx, candidate)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err
		}
		if err != nil {
			if _, ok := oldChecksums[candidate.name]; ok {
				changedPaths = append(changedPaths, candidate.name)
			}
			continue
		}
		markers[i] = nameOnlyMarkerBytes(doc)
		if doc.skipReason != index.SkipReasonNone {
			// Zoekt checksums its marker, not the file, so this path cannot
			// tell whether the name-only document changed. The manifest path
			// can.
			changedPaths = append(changedPaths, candidate.name)
			if err := keep(doc); err != nil {
				return nil, nil, err
			}
			continue
		}
		checksum := crc64.Checksum(doc.content, folderChecksumTable)
		oldChecksum, ok := oldChecksums[candidate.name]
		if !ok || oldChecksum != checksum {
			changedPaths = append(changedPaths, candidate.name)
			if err := keep(doc); err != nil {
				return nil, nil, err
			}
		}
	}

	for name := range oldChecksums {
		if _, ok := seen[name]; !ok {
			changedPaths = append(changedPaths, name)
		}
	}
	return changedDocs, changedPaths, nil
}

// folderManifest records the stat values of each file of the last folder
// build, so the next build reads only new and changed files.
type folderManifest struct {
	Version int    `json:"version"`
	State   string `json:"state"`
	// DeadBytes is the content that deltas tombstoned since the last full
	// build (deltaNeedsCompaction).
	DeadBytes int64 `json:"dead_bytes"`
	// BaseShards is the shard count of the last full build, or 0 when the
	// build that wrote the manifest did not know it. The delta cap counts
	// only the shards above it (folderDeltaShardLimitExceeded).
	BaseShards int                   `json:"base_shards,omitempty"`
	Files      []folderManifestEntry `json:"files"`
}

// folderManifestEntry is the stat record of one file in a folderManifest.
type folderManifestEntry struct {
	Name     string      `json:"name"`
	Mode     os.FileMode `json:"mode"`
	Size     int64       `json:"size"`
	Mtime    int64       `json:"mtime"`
	Ctime    int64       `json:"ctime"`
	Dev      uint64      `json:"dev"`
	Ino      uint64      `json:"ino"`
	Dataless bool        `json:"dataless,omitempty"`
	// Marker is the size of the NOT-INDEXED marker that the shard holds in
	// place of the content, as the read found it (nameOnlyMarkerBytes). The
	// read finds one for content with a NUL byte, of one or two bytes, or
	// that it cannot read. Zero means that the shard holds the content.
	Marker int64 `json:"marker,omitempty"`
}

// heldBytes is the content bytes that the shard document of the file holds
// (shardHeldBytes). writeFolderManifest stores no negative marker, so a
// negative marker of a damaged manifest counts as none.
func (file folderManifestEntry) heldBytes() int64 {
	return shardHeldBytes(max(file.Marker, 0), file.Size, file.Dataless)
}

// readFolderManifest reads the folder manifest of cacheDir. It reports false
// when the manifest is missing or damaged, or has another version or state.
func readFolderManifest(cacheDir, expectedState string) (folderManifest, bool) {
	var manifest folderManifest
	if expectedState == "" {
		return manifest, false
	}
	data, err := os.ReadFile(filepath.Join(cacheDir, folderManifestFileName))
	if err != nil || json.Unmarshal(data, &manifest) != nil {
		return folderManifest{}, false
	}
	return manifest, manifest.Version == folderManifestVersion && manifest.State == expectedState
}

// writeFolderManifest writes the manifest of selected, with deadBytes, the
// marker bytes of each file by index, and baseShards. It stores an
// unreadFileMarker as zero, because a manifest never stores that value.
func writeFolderManifest(cacheDir, state string, selected []folderCandidate, deadBytes int64, markers []int64, baseShards int) error {
	manifest := folderManifest{
		Version:    folderManifestVersion,
		State:      state,
		DeadBytes:  deadBytes,
		BaseShards: baseShards,
		Files:      make([]folderManifestEntry, len(selected)),
	}
	for i, candidate := range selected {
		manifest.Files[i] = folderManifestEntry{
			Name:     candidate.name,
			Mode:     candidate.mode,
			Size:     candidate.size,
			Mtime:    candidate.mtime,
			Ctime:    candidate.ctime,
			Dev:      candidate.dev,
			Ino:      candidate.ino,
			Dataless: candidate.dataless,
			Marker:   max(markers[i], 0),
		}
	}
	// The encoder writes the encoded manifest to the file in one write.
	return writeCacheFileAtomic(cacheDir, folderManifestFileName, 0o600, publishReplace, func(f *os.File) error {
		return json.NewEncoder(f).Encode(manifest)
	})
}

// changedFolderDocumentsFromManifest compares selected files with the manifest
// and reads only new and changed files. It returns errDeltaPayloadExceedsWindow
// when the stat size of the files whose content it reads reaches window. The
// caller then uses a windowed full rebuild. A file removed after the walk
// gives only its path; another read error stops the comparison.
func changedFolderDocumentsFromManifest(
	ctx context.Context,
	selected []folderCandidate,
	manifest folderManifest,
	window int64,
) ([]fileContent, []string, error) {
	// Both slices are sorted by name: the walk sorts the selected files, and
	// the manifest keeps their order.
	changedDocs := make([]fileContent, 0, 1)
	changedPaths := make([]string, 0, 1)
	selectedIndex := 0
	manifestIndex := 0
	var estContent int64

	readCandidate := func(candidate folderCandidate) error {
		// A name-only file reads no content, so it adds nothing to the payload.
		if content := candidate.indexedBytes(); content > 0 {
			estContent += content
			if estContent >= window {
				return errDeltaPayloadExceedsWindow
			}
		}
		changedPaths = append(changedPaths, candidate.name)
		doc, err := readFolderDocument(ctx, candidate)
		if err == nil {
			changedDocs = append(changedDocs, doc)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}

	for selectedIndex < len(selected) && manifestIndex < len(manifest.Files) {
		candidate := selected[selectedIndex]
		old := manifest.Files[manifestIndex]
		switch {
		case candidate.name == old.Name:
			if !folderManifestFileMatchesCandidate(old, candidate) {
				if err := readCandidate(candidate); err != nil {
					return nil, nil, err
				}
			}
			selectedIndex++
			manifestIndex++
		case candidate.name < old.Name:
			if err := readCandidate(candidate); err != nil {
				return nil, nil, err
			}
			selectedIndex++
		default:
			changedPaths = append(changedPaths, old.Name)
			manifestIndex++
		}
	}

	for ; selectedIndex < len(selected); selectedIndex++ {
		if err := readCandidate(selected[selectedIndex]); err != nil {
			return nil, nil, err
		}
	}

	for ; manifestIndex < len(manifest.Files); manifestIndex++ {
		changedPaths = append(changedPaths, manifest.Files[manifestIndex].Name)
	}
	return changedDocs, changedPaths, nil
}

func folderManifestFileMatchesCandidate(file folderManifestEntry, candidate folderCandidate) bool {
	return file.Mode == candidate.mode &&
		file.Size == candidate.size &&
		file.Mtime == candidate.mtime &&
		file.Ctime == candidate.ctime &&
		file.Dev == candidate.dev &&
		file.Ino == candidate.ino &&
		file.Dataless == candidate.dataless
}

// fileInfoIdentity returns the device, inode, and mtime in nanoseconds of
// info. Seek builds for darwin and linux only, where the os package gives a
// *syscall.Stat_t for every FileInfo.
func fileInfoIdentity(info os.FileInfo) (uint64, uint64, int64) {
	st := info.Sys().(*syscall.Stat_t)
	return uint64(st.Dev), st.Ino, statMtimeNano(*st)
}

// newFolderStateHasher starts the state hash of a folder node with the root
// type and the root identity. The format versions and build options are in
// the corpus ID (corpusFormatParts).
func newFolderStateHasher(plan node) *keyHash {
	h := newStateHash("seek-folder-state-v5").add(string(plan.rootType))
	if id, err := filesystemIdentity(plan.root); err == nil {
		h.add("root_identity", id)
	}
	return h
}

// appendFolderCandidateHash adds one file: its name, then its mode, size,
// mtime, ctime, device, inode, and dataless mark as numbers, with no text
// form.
func appendFolderCandidateHash(h *keyHash, c folderCandidate) {
	dataless := uint64(0)
	if c.dataless {
		dataless = 1
	}
	h.add("file", c.name).addUint(uint64(c.mode), uint64(c.size), uint64(c.mtime), uint64(c.ctime), c.dev, c.ino, dataless)
}

// finishFolderStateHash gives the state hash of h: 16 hex digits.
func finishFolderStateHash(h *keyHash) string { return h.hex(8) }

// streamFolderFilesWithMarkers returns a channel that yields file contents for
// each folder candidate. The output channel has no buffer. Two limits bound
// the memory in use, whichever is tighter:
//   - the worker count (each worker holds at most one fileContent),
//   - the readBudgetBytes weight budget of readSemaphore (see caps.go).
//
// Each yielded fileContent carries readWeight of the candidate's stat size as
// its readSemaphore weight; a name-only document carries zero. The consumer
// (indexDocuments) releases that weight after Builder.Add, or after Finish for
// a document that fills a shard of its own. A caller must drain the channel or
// cancel ctx.
//
// Synchronous folder-delta reads use readFolderDocument and have zero weight.
// readSemaphore does not limit those reads.
//
// A read error that can pass (folderReadError) calls fail and stops the
// stream. The build then publishes nothing, so the next search reads the file
// again.
//
// It also sets markers[i], the marker bytes of the document of candidates[i]
// (nameOnlyMarkerBytes). Each worker writes its own indexes, and the channel
// closes after every worker ends.
func streamFolderFilesWithMarkers(
	ctx context.Context,
	candidates []folderCandidate,
	parallelism int,
	fail context.CancelCauseFunc,
	markers []int64,
) <-chan fileContent {
	workers := fileReadWorkerCount(parallelism, len(candidates))
	out := make(chan fileContent)
	work := make(chan int, workers)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range work {
				if ctx.Err() != nil {
					continue
				}
				markers[i] = readOneFolderFileStreaming(ctx, candidates[i], out, fail)
			}
		})
	}

	go func() {
	feed:
		for i := range candidates {
			select {
			case work <- i:
			case <-ctx.Done():
				break feed
			}
		}
		close(work)
		wg.Wait()
		close(out)
	}()

	return out
}

// readOneFolderFileStreaming reads one candidate (readFolderDocument) and
// sends its document. A file whose content the index reads (indexedBytes)
// takes readSemaphore weight before the read. A document with content keeps
// the weight, and after a send the consumer releases it. A name-only document
// carries no weight: the reader releases it before the send. A read error
// that can pass calls fail and sends nothing. It returns the marker bytes of
// the document (nameOnlyMarkerBytes), or zero when it sends none.
func readOneFolderFileStreaming(
	ctx context.Context,
	candidate folderCandidate,
	out chan<- fileContent,
	fail context.CancelCauseFunc,
) int64 {
	weight := readWeight(candidate.indexedBytes())
	if weight > 0 {
		if err := readSemaphore.Acquire(ctx, weight); err != nil {
			return 0 // ctx cancelled.
		}
	}
	doc, err := readWeightedFolderDocument(ctx, candidate, weight)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// Removed after the walk: the next search's delta drops it.
		return 0
	case err != nil:
		fail(err)
		return 0
	}
	// The consumer owns the document after the send.
	marker := nameOnlyMarkerBytes(doc)
	select {
	case out <- doc:
		return marker
	case <-ctx.Done():
		readSemaphore.Release(doc.weight)
		return 0
	}
}

// readWeightedFolderDocument reads candidate (readFolderDocument) with its
// readSemaphore weight already taken. A document with content keeps the
// weight; any other outcome releases it.
func readWeightedFolderDocument(ctx context.Context, candidate folderCandidate, weight int64) (fileContent, error) {
	doc, err := readFolderDocument(ctx, candidate)
	if err == nil && doc.skipReason == index.SkipReasonNone {
		doc.weight = weight
		return doc, nil
	}
	readSemaphore.Release(weight)
	return doc, err
}

// streamFolderFilesInOrder is streamFolderFilesWithMarkers that sends the
// documents in the order of candidates, for the vector build. Name order keeps
// the rows of one folder adjacent. So a path or file: filter selects long runs
// of rows, which the exact scan reads with no gather copy
// (seek_nk_fine_maxsim_f16). The same files also get the same rows at each
// build. The scan breaks a score tie by the lower row (compareSemanticHits), so
// the printed order does not depend on read times. A partial generation
// (semanticDemand) takes this order too, so its rows keep the order of a full
// generation, and a tie picks the same row. The reads still run on parallelism
// workers. The dispatcher takes the weight of each file in order, before its
// read starts. So the earliest document that is not sent always holds its
// weight, and its read can always finish. No read waits for the weight of a
// later document that waits for its send.
func streamFolderFilesInOrder(
	ctx context.Context,
	candidates []folderCandidate,
	parallelism int,
	fail context.CancelCauseFunc,
) <-chan fileContent {
	workers := fileReadWorkerCount(parallelism, len(candidates))
	type readJob struct {
		candidate folderCandidate
		weight    int64
		result    chan fileContent
	}
	out := make(chan fileContent)
	work := make(chan readJob)
	queue := make(chan chan fileContent, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for job := range work {
				doc, err := readWeightedFolderDocument(ctx, job.candidate, job.weight)
				switch {
				case errors.Is(err, fs.ErrNotExist):
					// Removed after the walk: the next search's delta drops it.
					doc = fileContent{}
				case err != nil:
					fail(err)
					doc = fileContent{}
				}
				job.result <- doc
			}
		})
	}
	go func() {
		defer close(queue)
		defer func() {
			close(work)
			wg.Wait()
		}()
		for _, candidate := range candidates {
			weight := readWeight(candidate.indexedBytes())
			if weight > 0 {
				if err := readSemaphore.Acquire(ctx, weight); err != nil {
					return // ctx cancelled.
				}
			}
			result := make(chan fileContent, 1)
			select {
			case queue <- result:
			case <-ctx.Done():
				readSemaphore.Release(weight)
				return
			}
			work <- readJob{candidate: candidate, weight: weight, result: result}
		}
	}()
	go func() {
		defer close(out)
		for result := range queue {
			doc := <-result
			if doc.name == "" {
				continue
			}
			select {
			case out <- doc:
			case <-ctx.Done():
				readSemaphore.Release(doc.weight)
				for result := range queue {
					readSemaphore.Release((<-result).weight)
				}
				return
			}
		}
	}()
	return out
}

// readFolderDocument returns the document for one candidate, with no
// readSemaphore weight. The document holds the content of the file. It is
// name-only when the file is cloud-only, too large for the index, unreadable
// for a lasting reason (folderReadIsLasting), or starts with binary content. A
// file removed after the walk returns an fs.ErrNotExist error. A read error
// that can pass returns a folderReadError.
func readFolderDocument(ctx context.Context, candidate folderCandidate) (fileContent, error) {
	if candidate.dataless {
		return fileContent{name: candidate.name, skipReason: seekNoBytesReason}, nil
	}
	if !documentContentFits(candidate.size) {
		return fileContent{name: candidate.name, skipReason: index.SkipReasonTooLarge}, nil
	}
	content, binary, err := readFolderFile(ctx, candidate)
	if errors.Is(err, fs.ErrNotExist) {
		return fileContent{}, err
	}
	if err != nil && !folderReadIsLasting(err) {
		return fileContent{}, &folderReadError{path: candidate.path, err: err}
	}
	if err != nil {
		// An unreadable file stays searchable by name.
		slog.Debug("Indexing an unreadable folder file by name only", "path", candidate.path, "error", err)
		return fileContent{name: candidate.name, skipReason: seekNoBytesReason}, nil
	}
	if binary {
		return fileContent{name: candidate.name, skipReason: index.SkipReasonBinary}, nil
	}
	return fileContent{name: candidate.name, content: content}, nil
}

// folderOpenFile opens a folder file for reading. Tests replace it to fail one
// chosen file with EMFILE. A test cannot make this fault on disk, because a
// lower file limit fails every open of the process. Tests also replace it to
// write a file between the text read and the vector read of one build. No
// file-system event marks that time.
var folderOpenFile = openWorkTreeFile

var errFolderFileGrew = errors.New("file grew beyond its stat size")

// folderReadError is a read error that can pass (EMFILE, EIO, ESTALE, a
// network timeout). It stops a folder build, which then publishes nothing. A
// Git text build keeps the dirty file by name instead, except on EMFILE or
// ENFILE (dirtyFailure).
type folderReadError struct {
	path string
	err  error
}

func (e *folderReadError) Error() string { return fmt.Sprintf("read %s: %v", e.path, e.err) }
func (e *folderReadError) Unwrap() error { return e.err }

// readStop is a read context that a reader cancels with a *folderReadError.
type readStop struct {
	ctx  context.Context
	stop context.CancelCauseFunc
}

// newReadStop gives a read context of ctx. The returned func ends it with no
// cause (stop(nil)).
func newReadStop(ctx context.Context) (readStop, func()) {
	readCtx, stop := context.WithCancelCause(ctx)
	return readStop{ctx: readCtx, stop: stop}, func() { stop(nil) }
}

// err gives the *folderReadError that ended the read, or nil: a cancel with
// no cause (a window that is full) is no read error.
func (r readStop) err() error {
	if readErr, ok := errors.AsType[*folderReadError](context.Cause(r.ctx)); ok {
		return readErr
	}
	return nil
}

// folderReadIsLasting reports a read error that a retry in the same build
// would see again: the file stays searchable by name. The fix of each error
// changes the state hash: a chmod changes the ctime, and a file that grew has
// a new size. ELOOP comes from the Lstat of the dirty reader when a directory
// of the path is a symlink loop.
func folderReadIsLasting(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, errFolderFileGrew) ||
		errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.ELOOP)
}

// readFolderFile reads one candidate. binary is true, with no content, when the
// file starts with binary content (readContent); the rest is not read. A file
// that shrank returns the bytes that the read found, and a file that grew
// returns errFolderFileGrew. The caller first checks that the size fits the
// index (documentContentFits).
func readFolderFile(ctx context.Context, candidate folderCandidate) (content []byte, binary bool, err error) {
	file, err := folderOpenFile(ctx, candidate.path)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = file.Close() }()

	content, binary, _, err = readContent(file, candidate.size)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, false, err
	}
	if binary {
		return nil, true, nil
	}

	var extra [1]byte
	extraN, err := file.Read(extra[:])
	if err != nil && err != io.EOF {
		return nil, false, err
	}
	if extraN > 0 {
		return nil, false, errFolderFileGrew
	}
	return content, false, nil
}

func folderRepoName(plan node) string {
	return "folder_" + string(plan.id)
}
