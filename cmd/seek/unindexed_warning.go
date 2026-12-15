package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"
	"github.com/sourcegraph/zoekt/query"
	"golang.org/x/sync/errgroup"
)

// zoektNotIndexedMarker is the prefix that Zoekt stores in place of the content
// of a document that it did not index. The reason follows it
// (notIndexedMarker in zoekt/index/shard_builder.go). Zoekt does not export
// it, so TestZoektNotIndexedMarker pins the value.
const zoektNotIndexedMarker = "NOT-INDEXED: "

// zoektSkipExplanation is the text that Zoekt stores after
// zoektNotIndexedMarker for a document that it keeps by name only for reason
// (zoekt/index/document.go, SkipReason.explanation). Zoekt does not export it,
// so TestCountedSkipReasonsMatchZoekt and TestNameOnlyMarkerBytes pin the
// values.
func zoektSkipExplanation(reason index.SkipReason) string {
	switch reason {
	case index.SkipReasonTooLarge:
		return "exceeds the maximum size limit"
	case index.SkipReasonTooSmall:
		return "contains too few trigrams"
	case index.SkipReasonBinary:
		return "contains binary content"
	case index.SkipReasonTooManyTrigrams:
		return "contains too many trigrams"
	}
	return "unknown skip reason"
}

// notIndexedMarkerQuery matches the stored marker of each document that Zoekt
// keeps by name only.
func notIndexedMarkerQuery() query.Q {
	return &query.Substring{Pattern: zoektNotIndexedMarker, Content: true, CaseSensitive: true}
}

// nameOnlyContent reports whether content is a complete NOT-INDEXED marker:
// the content that Zoekt stores for a file that it keeps by name only.
func nameOnlyContent(content []byte) bool {
	return bytes.HasPrefix(content, []byte(zoektNotIndexedMarker)) && bytes.IndexByte(content, '\n') < 0
}

// warnUnindexedFileOperands warns for each file named as an exact path operand
// that has no content match and no searchable content. The index stores the
// reason of each document kept by name only, from Zoekt or from a Seek reader.
// This check only reads it back, so a new Zoekt skip reason needs no change
// here. A document that Seek keeps by name because it has none of its bytes
// carries seekNoBytesReason. The warning states that reason in Seek's own
// words.
//
// The check searches only the nodes that this command opened (openedNodes). A
// search with no failed node opens every plan.
//
// Folder and Git scopes get no such warning: repositories with many binary
// files (images, archives) would print it on every search.
func warnUnindexedFileOperands(
	ctx context.Context,
	plans []node,
	opened *openedNodes,
	operands []string,
	results []corpusSearchResult,
	dirtyByCorpus map[corpusID]dirtyFileSet,
) {
	files := regularFileOperands(operands)
	if len(files) == 0 {
		return
	}
	listings := make(dirListings)
	var byIdentity map[string][]string
	var checks []markerCheck
	for _, plan := range plans {
		if !opened.has(plan.id) {
			continue
		}
		candidates := files
		if plan.rootType == rootTypeFile {
			if byIdentity == nil {
				byIdentity = fileOperandIdentities(files)
			}
			candidates = singleFileOperands(plan.root, files, byIdentity)
		}
		var names, pending []string
		for _, file := range candidates {
			name, ok := corpusFileName(plan, file)
			if !ok || hasContentResult(results, plan.id, name) {
				continue
			}
			// A Git or folder corpus indexes the on-disk name, which can differ
			// in case from the typed one. A single-file corpus matches by file
			// identity, so it needs no lookup. Look it up only now: on a large
			// directory the lookup costs a full directory read.
			if plan.rootType != rootTypeFile {
				if onDisk := realCaseWithin(filepath.Dir(file), file, listings); onDisk != file {
					if diskName, diskOK := corpusFileName(plan, onDisk); diskOK {
						if hasContentResult(results, plan.id, diskName) {
							continue
						}
						file, name = onDisk, diskName
					}
				}
			}
			names = append(names, name)
			pending = append(pending, file)
		}
		if len(names) > 0 {
			checks = append(checks, markerCheck{plan: plan, dirty: dirtyByCorpus[plan.id], names: names, paths: pending})
		}
	}

	// Each check opens its corpus's shards again. Run them in parallel, then
	// warn in plan order.
	reasons := make([][]string, len(checks))
	var group errgroup.Group
	group.SetLimit(runtime.GOMAXPROCS(0))
	for i, check := range checks {
		group.Go(func() error {
			reasons[i] = check.reasons(ctx)
			return nil
		})
	}
	_ = group.Wait()
	for i, check := range checks {
		for j, reason := range reasons[i] {
			if reason != "" {
				slog.Warn("File content is not searchable", "file", check.paths[j], "reason", reason)
			}
		}
	}
}

// markerCheck holds the exact-file operands of one opened corpus that have no
// content match: their corpus names and their paths. It also holds the dirty
// files of the corpus's capture, for its node read.
type markerCheck struct {
	plan  node
	dirty dirtyFileSet
	names []string
	paths []string
}

// reasons searches the current copies of the corpus for Zoekt's marker. For
// each name, it returns Zoekt's stored reason, or "" when the file's content
// is searchable. When the search fails, it returns nil and no file gets a
// warning.
func (check markerCheck) reasons(ctx context.Context) []string {
	matches, err := searchPlannedCorpusParsed(ctx, check.plan, check.dirty, notIndexedMarkerQuery(), defaultSearchConfig())
	if err != nil {
		slog.Debug("Skipped the not-indexed check", "root", check.plan.displayRoot, "error", err)
		return nil
	}
	reasons := make([]string, len(check.names))
	for i, name := range check.names {
		reasons[i] = unindexedReason(matches, name, check.paths[i])
		if reasons[i] == zoektNotIndexedMarker+zoektSkipExplanation(seekNoBytesReason) {
			// Seek's no-bytes reason (seekNoBytesReason), in its own words.
			reasons[i] = zoektNotIndexedMarker + "its content is not on disk or cannot be read"
		}
	}
	return reasons
}

// regularFileOperands returns the canonical paths of the operands that are
// regular files, with the case the user typed.
func regularFileOperands(operands []string) []string {
	var files []string
	for _, operand := range operands {
		abs, err := filepath.Abs(operand)
		if err != nil {
			continue
		}
		info, err := os.Stat(abs)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, canonicalCorpusPath(abs))
	}
	return files
}

// fileOperandIdentities maps the file identity of each file operand to the
// operands that name that file.
func fileOperandIdentities(files []string) map[string][]string {
	byIdentity := make(map[string][]string, len(files))
	for _, file := range files {
		if identity, err := filesystemIdentity(file); err == nil {
			byIdentity[identity] = append(byIdentity[identity], file)
		}
	}
	return byIdentity
}

// singleFileOperands returns the file operands that can name root, the file of
// a single-file corpus. These name the same file, or the same path when the
// stat of root fails. One identity per corpus keeps the work linear in the
// operands. A stat of each corpus and operand pair took 2 s of a 2.9 s search
// of 1,000 file operands.
func singleFileOperands(root string, files []string, byIdentity map[string][]string) []string {
	if identity, err := filesystemIdentity(root); err == nil {
		return byIdentity[identity]
	}
	var same []string
	for _, file := range files {
		if file == root {
			same = append(same, file)
		}
	}
	return same
}

// hasContentResult reports whether results hold a content match for name in
// one corpus. The results hold only current copies. A match on the file name
// alone does not count: a name-only document matches by name while its
// content is not searchable.
func hasContentResult(results []corpusSearchResult, id corpusID, name string) bool {
	for _, result := range results {
		if result.corpusID == id && result.file.FileName == name && hasContentMatch(result.file) {
			return true
		}
	}
	return false
}

// hasContentMatch reports whether a result matches file content, not only the
// file name. Zoekt's stored marker is searchable text, so a query such as
// "bin" matches it. A match on a marker line does not count, and
// unindexedReason decides that case.
func hasContentMatch(file zoekt.FileMatch) bool {
	for _, match := range file.LineMatches {
		if !match.FileName && !markerLine(match) {
			return true
		}
	}
	return false
}

// corpusFileName returns the corpus-relative name of path when plan indexes it.
func corpusFileName(plan node, path string) (string, bool) {
	if plan.rootType == rootTypeFile {
		// The root has the on-disk letter case; the typed path can differ.
		return filepath.Base(plan.root), plan.root == path || sameFile(plan.root, path)
	}
	rel, ok := relWithin(plan.root, path)
	if !ok {
		return "", false
	}
	for skipped := range folderSkipDirs(plan) {
		if pathWithin(skipped, path) {
			return "", false
		}
	}
	return filepath.ToSlash(rel), true
}

// unindexedReason returns Zoekt's stored reason when the current copy of the
// document for name holds only the not-indexed marker, and "" otherwise. The
// files hold only current copies. A real file can hold the marker text. Then
// its stored line has a newline or the same bytes as the file on disk, and it
// does not count.
func unindexedReason(files []zoekt.FileMatch, name string, path string) string {
	for _, file := range files {
		if file.FileName != name {
			continue
		}
		line, ok := onlyMarkerLine(file)
		if !ok || fileHoldsExactly(path, line) {
			continue
		}
		return string(line)
	}
	return ""
}

// fileHoldsExactly reports whether the file on disk has exactly these bytes.
// It reads the file only when the sizes are equal.
func fileHoldsExactly(path string, content []byte) bool {
	info, err := os.Stat(path)
	if err != nil || info.Size() != int64(len(content)) {
		return false
	}
	onDisk, err := os.ReadFile(path)
	return err == nil && bytes.Equal(onDisk, content)
}

// onlyMarkerLine returns the first line when it is a complete marker document.
func onlyMarkerLine(file zoekt.FileMatch) ([]byte, bool) {
	if len(file.LineMatches) != 1 || !markerLine(file.LineMatches[0]) {
		return nil, false
	}
	return file.LineMatches[0].Line, true
}

// markerLine reports whether a line match can be a complete marker document:
// line 1 that holds a complete marker (nameOnlyContent).
func markerLine(match zoekt.LineMatch) bool {
	return match.LineNumber == 1 && nameOnlyContent(match.Line)
}
