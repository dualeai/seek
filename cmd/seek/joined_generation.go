package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

const (
	joinedGenerationFile    = ".joined"
	joinedGenerationVersion = 2
	// joinedGenerationMaxBytes bounds the read of a damaged descriptor. A
	// descriptor that Seek writes holds only short hashes, far below it.
	joinedGenerationMaxBytes = 16 << 10
)

// joinedGenerationDescriptor binds a Zoekt state to its base semantic
// generation: the commit of a Git node, the folderSemanticSource of a folder.
// For a dirty Git node, it also binds the overlay of its dirty files. A Git
// node with no commit has an overlay and no base.
type joinedGenerationDescriptor struct {
	Format      uint32 `json:"format"`
	State       string `json:"state"`
	FamilySHA   string `json:"family_sha256"`
	SemanticKey string `json:"semantic_key,omitempty"`
	OverlayKey  string `json:"overlay_key,omitempty"`
}

// semanticOverlaySource names the overlay generation of a Git node state. The
// state hash covers the dirty paths and their stats, so a saved file gives a
// new overlay.
func semanticOverlaySource(state string) string {
	return semanticOverlayPrefix + state
}

const semanticOverlayPrefix = "overlay:"

// joinedKey is the generation key of source, or none for no generation.
func joinedKey(source string) string {
	if source == "" {
		return ""
	}
	return semanticGenerationKey(source)
}

// runJoinedIndexBuilds starts each required index branch before it waits for
// either branch. A nil function disables that branch for an already-current
// index or for --lexical-only.
func runJoinedIndexBuilds(lexical, semantic func()) {
	var builds sync.WaitGroup
	for _, build := range []func(){lexical, semantic} {
		if build != nil {
			builds.Go(build)
		}
	}
	builds.Wait()
}

// readJoinedGeneration reads the joined descriptor in cacheDir. It fails on a
// file that is not regular or is larger than joinedGenerationMaxBytes. It also
// fails on JSON that is not strict (decodeStrictJSON) and on another format.
// Then it fails on no state, on no generation key (semantic or overlay), and on
// a family digest that is not SHA-256 hex.
func readJoinedGeneration(cacheDir string) (joinedGenerationDescriptor, error) {
	path := filepath.Join(cacheDir, joinedGenerationFile)
	file, err := openRegularCacheFile(path)
	if err != nil {
		return joinedGenerationDescriptor{}, err
	}
	defer func() { _ = file.Close() }()
	content, err := io.ReadAll(io.LimitReader(file, joinedGenerationMaxBytes+1))
	if err != nil {
		return joinedGenerationDescriptor{}, err
	}
	if len(content) > joinedGenerationMaxBytes {
		return joinedGenerationDescriptor{}, fmt.Errorf("joined generation descriptor is too large")
	}
	var descriptor joinedGenerationDescriptor
	if err := decodeStrictJSON(content, &descriptor); err != nil {
		return joinedGenerationDescriptor{}, err
	}
	if descriptor.Format != joinedGenerationVersion || descriptor.State == "" ||
		(descriptor.SemanticKey == "" && descriptor.OverlayKey == "") {
		return joinedGenerationDescriptor{}, fmt.Errorf("joined generation descriptor is incomplete")
	}
	if !validSHA256Hex(descriptor.FamilySHA) {
		return joinedGenerationDescriptor{}, fmt.Errorf("joined generation family digest is invalid")
	}
	return descriptor, nil
}

// writeJoinedGenerations writes the descriptor that binds state to the source
// and overlay generations; an empty source or overlay binds none.
func (store corpusStore) writeJoinedGenerations(
	state string,
	source string,
	overlay string,
) error {
	familySHA, err := joinedFamilyDigest(store.indexDir)
	if err != nil {
		return err
	}
	return writeCacheJSON(store.cacheDir, joinedGenerationFile, joinedGenerationDescriptor{
		Format:      joinedGenerationVersion,
		State:       state,
		FamilySHA:   familySHA,
		SemanticKey: joinedKey(source),
		OverlayKey:  joinedKey(overlay),
	})
}

// joinedGenerationsMatch is the fast activation check for a joined index
// (joinedGenerations).
func (store corpusStore) joinedGenerationsMatch(state, source, overlay string) bool {
	_, ok := store.joinedGenerations(state, source, overlay)
	return ok
}

// joinedGenerations checks the descriptor, the Zoekt family-manifest digest,
// and the manifest of each bound generation. These are the base generation and
// the overlay that a dirty Git node binds. An empty source or overlay binds
// none. It does not open the row or vector files: the open
// (openSemanticGeneration) checks them. It gives the checked manifest of the
// bound base generation (zero with no source); a folder search reads its
// Partial flag (semanticDemand).
func (store corpusStore) joinedGenerations(state, source, overlay string) (semanticManifest, bool) {
	descriptor, err := readJoinedGeneration(store.cacheDir)
	if err != nil || descriptor.State != state ||
		descriptor.SemanticKey != joinedKey(source) || descriptor.OverlayKey != joinedKey(overlay) {
		return semanticManifest{}, false
	}
	familySHA, err := joinedFamilyDigest(store.indexDir)
	if err != nil || familySHA != descriptor.FamilySHA {
		return semanticManifest{}, false
	}
	var base semanticManifest
	for _, bound := range []string{source, overlay} {
		if bound == "" {
			continue
		}
		manifest, err := readSemanticManifest(semanticGenerationDir(store.indexDir, bound), bound)
		if err != nil {
			return semanticManifest{}, false
		}
		if bound == source {
			base = manifest
		}
	}
	return base, true
}

// joinedFamilyDigest gives the SHA-256 of the Zoekt family manifest of
// indexDir in hexadecimal. The descriptor records it, so a publish that changes
// the family unbinds the generations.
func joinedFamilyDigest(indexDir string) (string, error) {
	file, err := openRegularCacheFile(filepath.Join(indexDir, familyManifestFile))
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// publishSemanticGeneration moves the build in stagingDir to the generation
// of source and checks it. A valid generation of source stays, and the
// function discards the build, unless replace is set. A generation that holds
// a name-only file whose blob arrived is valid but stale. The build after that
// arrival sets replace, and so does a build that grows a partial generation.
// With replace, the function does not open the old generation.
func publishSemanticGeneration(indexDir, stagingDir, source string, replace bool) error {
	finalDir := semanticGenerationDir(indexDir, source)
	if !replace && validateSemanticGeneration(indexDir, source) == nil {
		discardBuildDir(stagingDir)
		return nil
	}
	if err := os.RemoveAll(finalDir); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(stagingDir, finalDir); err != nil {
		return fmt.Errorf("publish semantic generation: %w", err)
	}
	if err := validateSemanticGeneration(indexDir, source); err != nil {
		return fmt.Errorf("validate published semantic generation: %w", err)
	}
	return nil
}

func semanticGenerationPresent(indexDir, source string) bool {
	return validateSemanticGeneration(indexDir, source) == nil
}

// validateSemanticGeneration opens a generation the way a search does. The
// build hashed each artifact while it wrote it. The checks recorded then let
// the open trust the files that the build wrote.
func validateSemanticGeneration(indexDir, source string) error {
	generation, err := openSemanticGeneration(semanticGenerationDir(indexDir, source), source)
	if err != nil {
		return err
	}
	return generation.Close()
}

// openJoinedSemanticGeneration opens the source generation. The caller holds
// the node's read lock and has matched the joined descriptor; this function
// does not read or select the descriptor itself. An open error clears the
// descriptor.
func (store corpusStore) openJoinedSemanticGeneration(
	source string,
) (*semanticGeneration, error) {
	generation, err := openSemanticGeneration(semanticGenerationDir(store.indexDir, source), source)
	if err != nil {
		removeJoinedGeneration(store.cacheDir)
		return nil, err
	}
	return generation, nil
}

// bindSemanticGenerations binds the base generation and the overlay; either
// may be empty. It removes every other generation of the node, because no
// search reads a superseded overlay after a new one binds. The caller must
// hold the publish lock.
func (store corpusStore) bindSemanticGenerations(
	state string,
	source string,
	overlay string,
) error {
	if err := store.writeJoinedGenerations(state, source, overlay); err != nil {
		return fmt.Errorf("activate joined generation: %w", err)
	}
	var live []string
	for _, bound := range []string{source, overlay} {
		if bound != "" {
			live = append(live, semanticGenerationDir(store.indexDir, bound))
		}
	}
	// The windows that only the replaced generations hold go to the unit
	// store first. So a later build copies them and does not embed them
	// again.
	archiveSupersededUnits(store.indexDir, live...)
	removeSemanticGenerationsExcept(store.indexDir, live...)
	return nil
}

func removeJoinedGeneration(cacheDir string) {
	removeCacheFile(cacheDir, joinedGenerationFile)
}

// removeSemanticGenerationsExcept removes every semantic generation directory
// of indexDir (semanticGenerationDirsIn) that keep does not name. The caller
// must hold the publish lock.
func removeSemanticGenerationsExcept(indexDir string, keep ...string) {
	for _, dir := range semanticGenerationDirsIn(indexDir) {
		if !slices.Contains(keep, dir) {
			_ = os.RemoveAll(dir)
		}
	}
}
