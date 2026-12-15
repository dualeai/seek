package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/sourcegraph/zoekt/index"
)

// This command protocol is the only reader of committed Git content for the
// builds. The full and the delta committed builds and the semantic build use
// it with captured full object IDs. There is no go-git or zoekt/gitindex
// fallback. Git reads the objects, and index.Builder writes the text-index
// documents to staging.
//
// A full scan uses ls-tree, then one buffered batch-command session. `info`
// gets the blob sizes before `contents` asks for the accepted bodies. So no
// oversize body enters the content stream. Each protocol window handles at
// most gitObjectBatchSize objects. A delta uses one session to size the new
// blobs and read the old ones, and a second session to read the new bodies. A
// malformed or short reply, a write error, or a failed child rejects the
// staged build.
const (
	gitObjectBatchSize = 8192
	gitBatchHeaderMax  = 512
	gitStderrMax       = 32 * 1024
	// cat-file --batch-command needs Git 2.36. A partial clone also needs a Git
	// that honors GIT_NO_LAZY_FETCH (gitHonorsNoLazyFetch).
	minNativeGitMajor = 2
	minNativeGitMinor = 36
)

// errGitBlobMissing reports a blob that the repository does not hold locally.
// In a partial clone, Seek never fetches it (GIT_NO_LAZY_FETCH) and indexes its
// name only; in another repository, it is an error.
var errGitBlobMissing = errors.New("git blob is missing locally")

// errNativeGitDeltaTooLarge stops a diff with more entries than its limit
// (readNativeGitDiff).
var errNativeGitDeltaTooLarge = errors.New("native Git delta has too many changed paths")

// gitObjectID is a full lowercase hexadecimal Git object ID: 40 characters
// for SHA-1, 64 for SHA-256.
type gitObjectID string

// gitTreeEntry is one ls-tree record: the mode, the object ID, and the path.
// A batch request uses only the object ID and the path, so a request that
// does not come from ls-tree leaves the mode empty.
type gitTreeEntry struct {
	mode string
	oid  gitObjectID
	path string
	size int64 // the blob size, with sizes only (readNativeGitTree)
}

// gitBlobInfo is the `info` reply of one blob. oversize marks a blob too large
// for the index; missing marks a blob that a partial clone does not have.
type gitBlobInfo struct {
	entry    gitTreeEntry
	size     int64
	oversize bool
	missing  bool
}

// nameOnly reports a blob whose content Seek does not read.
func (info gitBlobInfo) nameOnly() bool {
	return info.oversize || info.missing
}

// nameOnlyDocument is the index document of a blob whose content Seek does not
// read. A missing blob gets Seek's no-bytes reason, and an oversize one gets
// the too-large reason.
func (info gitBlobInfo) nameOnlyDocument() fileContent {
	if info.missing {
		return fileContent{name: info.entry.path, skipReason: seekNoBytesReason}
	}
	return fileContent{name: info.entry.path, skipReason: index.SkipReasonTooLarge}
}

// gitDiffEntry is one raw diff record. Rename detection is off, so the old and
// the new side have the same path.
type gitDiffEntry struct {
	oldMode string
	newMode string
	oldOID  gitObjectID
	newOID  gitObjectID
	path    string
}

func parseGitObjectID(raw []byte) (gitObjectID, error) {
	if !validGitObjectID(raw) {
		if len(raw) != 40 && len(raw) != 64 {
			return "", fmt.Errorf("git object ID has %d bytes, want 40 or 64", len(raw))
		}
		return "", fmt.Errorf("git object ID is not full lowercase hexadecimal: %q", raw)
	}
	return gitObjectID(raw), nil
}

func validGitObjectID(raw []byte) bool {
	if len(raw) != 40 && len(raw) != 64 {
		return false
	}
	for _, c := range raw {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// parseGitDecimal parses a decimal count of Git output. The caller gives a
// non-empty field (splitGitHeader).
func parseGitDecimal(raw []byte) (int64, bool) {
	const maxInt64 = int64(^uint64(0) >> 1)
	var n int64
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, false
		}
		digit := int64(c - '0')
		if n > (maxInt64-digit)/10 {
			return 0, false
		}
		n = n*10 + digit
	}
	return n, true
}

func (id gitObjectID) String() string { return string(id) }

func requireNativeGitVersion(ctx context.Context) error {
	out, err := gitVersion(ctx)
	if err != nil {
		return err
	}
	if major, minor, _, ok := gitVersionNumbers(out); ok &&
		(major > minNativeGitMajor || major == minNativeGitMajor && minor >= minNativeGitMinor) {
		return nil
	}
	return fmt.Errorf(
		"direct Git indexing requires Git %d.%d or later",
		minNativeGitMajor,
		minNativeGitMinor,
	)
}

// boundedGitStderr keeps both ends of Git stderr. Git often puts the cause at
// the start and cleanup details at the end.
type boundedGitStderr struct {
	head  []byte
	tail  []byte
	total int
}

func (b *boundedGitStderr) Write(p []byte) (int, error) {
	n := len(p)
	b.total += n
	half := gitStderrMax / 2
	if len(b.head) < half {
		take := min(half-len(b.head), len(p))
		b.head = append(b.head, p[:take]...)
		p = p[take:]
	}
	if len(p) > 0 {
		b.tail = append(b.tail, p...)
		if len(b.tail) > half {
			b.tail = append(b.tail[:0], b.tail[len(b.tail)-half:]...)
		}
	}
	return n, nil
}

func (b *boundedGitStderr) String() string {
	if b.total <= gitStderrMax {
		return strings.TrimSpace(string(append(append([]byte(nil), b.head...), b.tail...)))
	}
	var out bytes.Buffer
	out.Grow(len(b.head) + len(b.tail) + 64)
	out.Write(bytes.TrimSpace(b.head))
	out.WriteString("\n... Git stderr truncated ...\n")
	out.Write(bytes.TrimSpace(b.tail))
	return strings.TrimSpace(out.String())
}

// nativeGitReadError wraps a read error of a Git child with operation. It
// returns the context error when the search was canceled.
func nativeGitReadError(ctx context.Context, operation string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return fmt.Errorf("%s: %w", operation, err)
}

// readExactEOF reports an error unless reader is at its end, so trailing
// output of Git fails the read.
func readExactEOF(reader io.Reader) error {
	var one [1]byte
	n, err := reader.Read(one[:])
	switch {
	case n != 0:
		return fmt.Errorf("unexpected trailing Git output")
	case errors.Is(err, io.EOF):
		return nil
	case err != nil:
		return err
	default:
		return fmt.Errorf("git output did not reach EOF")
	}
}

// parseNativeGitTreeRecord parses one NUL-terminated `ls-tree -z` record. It
// accepts the blob modes 100644, 100755, and 120000, and the submodule mode
// 160000 with the type commit. With sizes, the record comes from `ls-tree -l`,
// and the header ends with a size field. ls-tree pads the blob size to a
// column. It prints "-" for a submodule, and "BAD" for a blob that is not in
// the local object store (a partial clone). A missing blob has size 0: the
// build keeps its name only.
func parseNativeGitTreeRecord(record []byte, sizes bool) (gitTreeEntry, error) {
	if len(record) == 0 || record[len(record)-1] != 0 {
		return gitTreeEntry{}, fmt.Errorf("git tree record has no final NUL")
	}
	record = record[:len(record)-1]
	tab := bytes.IndexByte(record, '\t')
	if tab < 0 || tab == len(record)-1 {
		return gitTreeEntry{}, fmt.Errorf("malformed Git tree record")
	}
	header := record[:tab]
	path := record[tab+1:]
	var size int64
	if sizes {
		cut := bytes.LastIndexByte(header, ' ')
		if cut < 0 {
			return gitTreeEntry{}, fmt.Errorf("malformed Git tree header %q", header)
		}
		sizeRaw := header[cut+1:]
		header = bytes.TrimRight(header[:cut], " ")
		if raw := string(sizeRaw); raw != "-" && raw != "BAD" {
			parsed, ok := parseGitDecimal(sizeRaw)
			if !ok {
				return gitTreeEntry{}, fmt.Errorf("malformed Git tree size %q", sizeRaw)
			}
			size = parsed
		}
	}
	modeRaw, typeRaw, oidRaw, ok := splitGitHeader(header)
	if !ok {
		return gitTreeEntry{}, fmt.Errorf("malformed Git tree header %q", header)
	}
	var mode string
	wantType := "blob"
	switch string(modeRaw) {
	case "100644":
		mode = "100644"
	case "100755":
		mode = "100755"
	case "120000":
		mode = "120000"
	case "160000":
		mode = "160000"
		wantType = "commit"
	default:
		return gitTreeEntry{}, fmt.Errorf("unsupported Git tree mode %q", modeRaw)
	}
	if string(typeRaw) != wantType {
		return gitTreeEntry{}, fmt.Errorf("git tree mode %s has type %q, want %q", modeRaw, typeRaw, wantType)
	}
	oid, err := parseGitObjectID(oidRaw)
	if err != nil {
		return gitTreeEntry{}, fmt.Errorf("git tree object: %w", err)
	}
	return gitTreeEntry{mode: mode, oid: oid, path: string(path), size: size}, nil
}

// readNativeGitTree runs `git ls-tree` on the captured commit and passes its
// records to consume in groups of at most gitObjectBatchSize. With sizes, it
// lists the blob sizes too (`ls-tree -l`, gitTreeEntry.size).
func readNativeGitTree(
	ctx context.Context,
	repoDir string,
	snapshot gitObjectID,
	sizes bool,
	consume func([]gitTreeEntry) error,
) error {
	args := []string{"ls-tree", "-r", "-z", "--full-tree", "--no-abbrev"}
	if sizes {
		args = append(args, "-l")
	}
	stream, err := startGitStream(ctx, repoDir, "git ls-tree", false, append(args, snapshot.String())...)
	if err != nil {
		return err
	}
	reader := stream.out
	chunk := make([]gitTreeEntry, 0, gitObjectBatchSize)
	var longRecord []byte
	for {
		record, readErr := reader.ReadSlice(0)
		if errors.Is(readErr, bufio.ErrBufferFull) {
			longRecord = append(longRecord, record...)
			continue
		}
		if len(longRecord) > 0 {
			longRecord = append(longRecord, record...)
			record = longRecord
			longRecord = nil
		}
		if len(record) > 0 {
			if errors.Is(readErr, io.EOF) {
				stream.abort()
				return nativeGitReadError(ctx, "read git ls-tree", fmt.Errorf("truncated Git tree record"))
			}
			entry, parseErr := parseNativeGitTreeRecord(record, sizes)
			if parseErr != nil {
				stream.abort()
				return parseErr
			}
			chunk = append(chunk, entry)
			if len(chunk) == gitObjectBatchSize {
				if err := consume(chunk); err != nil {
					stream.abort()
					return err
				}
				chunk = make([]gitTreeEntry, 0, gitObjectBatchSize)
			}
		}
		switch {
		case readErr == nil:
			continue
		case errors.Is(readErr, io.EOF):
			if len(chunk) > 0 {
				if err := consume(chunk); err != nil {
					stream.abort()
					return err
				}
			}
			return stream.finish()
		default:
			stream.abort()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("read git ls-tree: %w", readErr)
		}
	}
}

func readNativeGitBatchHeader(reader *bufio.Reader) ([]byte, error) {
	header, err := reader.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) || len(header) > gitBatchHeaderMax+1 {
		return nil, fmt.Errorf("git cat-file header exceeds %d bytes", gitBatchHeaderMax)
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	// With no error, ReadSlice gives a slice that ends in the newline.
	return header[:len(header)-1], nil
}

// splitGitHeader splits a Git header "a b c" into its three fields. It reports
// false when a field is empty or the header does not have exactly two spaces.
func splitGitHeader(header []byte) (a, b, c []byte, ok bool) {
	a, rest, first := bytes.Cut(header, []byte{' '})
	b, c, second := bytes.Cut(rest, []byte{' '})
	return a, b, c, first && second && len(a) > 0 && len(b) > 0 && len(c) > 0 && bytes.IndexByte(c, ' ') < 0
}

// parseNativeGitBatchHeader checks one cat-file reply header for the blob want
// and returns its size. A "missing" reply gives errGitBlobMissing. A non-nil
// wantSize is the size of the info reply: the contents reply must give it
// again.
func parseNativeGitBatchHeader(header []byte, want gitObjectID, wantSize *int64) (int64, error) {
	if oid, ok := bytes.CutSuffix(header, []byte(" missing")); ok && string(want) == string(oid) {
		return 0, errGitBlobMissing
	}
	oidRaw, typeRaw, sizeRaw, ok := splitGitHeader(header)
	if !ok {
		return 0, fmt.Errorf("malformed Git cat-file reply %q", header)
	}
	if !validGitObjectID(oidRaw) {
		return 0, fmt.Errorf("git cat-file reply object is not a full lowercase object ID: %q", oidRaw)
	}
	if string(want) != string(oidRaw) {
		return 0, fmt.Errorf("git cat-file returned object %s, want %s", oidRaw, want)
	}
	if string(typeRaw) != "blob" {
		return 0, fmt.Errorf("git cat-file returned type %q for %s, want blob", typeRaw, want)
	}
	size, ok := parseGitDecimal(sizeRaw)
	if !ok {
		return 0, fmt.Errorf("invalid Git blob size %q for %s", sizeRaw, want)
	}
	if wantSize != nil && size != *wantSize {
		return 0, fmt.Errorf("git blob %s size changed from %d to %d", want, *wantSize, size)
	}
	return size, nil
}

// readNativeGitBlobs gives the entries to consume in input order. It does not
// ask for the bodies of name-only blobs (oversize or missing). For each other
// document, it takes readSemaphore weight before it calls consume. After a
// successful call, the consumer releases the weight. A binary blob goes to
// consume by name only, with its weight already released. This function
// releases the current weight when the read or consume fails.
func readNativeGitBlobs(
	ctx context.Context,
	repoDir string,
	infos []gitBlobInfo,
	consume func(fileContent) error,
) error {
	if len(infos) == 0 {
		return nil
	}
	if !slices.ContainsFunc(infos, func(info gitBlobInfo) bool { return !info.nameOnly() }) {
		for _, info := range infos {
			if err := consume(info.nameOnlyDocument()); err != nil {
				return err
			}
		}
		return nil
	}
	batch, err := startNativeGitBatch(ctx, repoDir)
	if err != nil {
		return err
	}
	for start := 0; start < len(infos); start += gitObjectBatchSize {
		end := min(start+gitObjectBatchSize, len(infos))
		if err := batch.read(infos[start:end], consume); err != nil {
			return err
		}
	}
	return batch.close()
}

func parseNativeGitDiffHeader(header, path []byte, oidLength int) (gitDiffEntry, error) {
	if len(header) == 0 || header[0] != ':' || len(path) == 0 {
		return gitDiffEntry{}, fmt.Errorf("malformed Git raw diff record")
	}
	fields := bytes.Split(header[1:], []byte{' '})
	if len(fields) != 5 || len(fields[4]) != 1 {
		return gitDiffEntry{}, fmt.Errorf("malformed Git raw diff header %q", header)
	}
	oldMode := string(fields[0])
	newMode := string(fields[1])
	validMode := func(mode string) bool {
		switch mode {
		case "000000", "100644", "100755", "120000", "160000":
			return true
		default:
			return false
		}
	}
	if !validMode(oldMode) || !validMode(newMode) {
		return gitDiffEntry{}, fmt.Errorf("unsupported Git raw diff modes %q and %q", oldMode, newMode)
	}
	oldOID, err := parseGitObjectID(fields[2])
	if err != nil || len(fields[2]) != oidLength {
		return gitDiffEntry{}, fmt.Errorf("invalid old Git raw diff object %q", fields[2])
	}
	newOID, err := parseGitObjectID(fields[3])
	if err != nil || len(fields[3]) != oidLength {
		return gitDiffEntry{}, fmt.Errorf("invalid new Git raw diff object %q", fields[3])
	}
	status := fields[4][0]
	switch status {
	case 'A':
		if oldMode != "000000" || newMode == "000000" {
			return gitDiffEntry{}, fmt.Errorf("invalid Git add modes %s -> %s", oldMode, newMode)
		}
	case 'D':
		if oldMode == "000000" || newMode != "000000" {
			return gitDiffEntry{}, fmt.Errorf("invalid Git delete modes %s -> %s", oldMode, newMode)
		}
	case 'M', 'T':
		if oldMode == "000000" || newMode == "000000" {
			return gitDiffEntry{}, fmt.Errorf("invalid Git %c modes %s -> %s", status, oldMode, newMode)
		}
	default:
		return gitDiffEntry{}, fmt.Errorf("unsupported Git raw diff status %q", fields[4])
	}
	return gitDiffEntry{
		oldMode: oldMode,
		newMode: newMode,
		oldOID:  oldOID,
		newOID:  newOID,
		path:    string(path),
	}, nil
}

// readNativeGitNULRecord reads one NUL-terminated record without its NUL. It
// reports false at the end of the output, and io.ErrUnexpectedEOF for a last
// record with no NUL.
func readNativeGitNULRecord(reader *bufio.Reader) ([]byte, bool, error) {
	record, err := reader.ReadBytes(0)
	switch {
	case err == nil:
		return record[:len(record)-1], true, nil
	case errors.Is(err, io.EOF) && len(record) == 0:
		return nil, false, nil
	case errors.Is(err, io.EOF):
		return nil, false, io.ErrUnexpectedEOF
	default:
		return nil, false, err
	}
}

// readNativeGitDiff returns raw changes from baseOID to targetOID. Rename
// detection is off, so a rename is one delete and one add. One entry more than
// maxEntries stops Git and returns errNativeGitDeltaTooLarge.
func readNativeGitDiff(
	ctx context.Context,
	repoDir string,
	baseOID gitObjectID,
	targetOID gitObjectID,
	maxEntries int,
) ([]gitDiffEntry, error) {
	stream, err := startGitStream(ctx, repoDir, "git diff-tree", false,
		"diff-tree",
		"-r",
		"--no-commit-id",
		"--raw",
		"-z",
		"--no-abbrev",
		"--no-renames",
		"--ignore-submodules=none",
		baseOID.String(),
		targetOID.String(),
		"--",
	)
	if err != nil {
		return nil, err
	}
	reader := stream.out
	entries := make([]gitDiffEntry, 0, min(maxEntries, gitObjectBatchSize))
	for {
		header, ok, err := readNativeGitNULRecord(reader)
		if err != nil {
			stream.abort()
			return nil, nativeGitReadError(ctx, "read Git raw diff header", err)
		}
		if !ok {
			if err := stream.finish(); err != nil {
				return nil, err
			}
			return entries, nil
		}
		path, ok, err := readNativeGitNULRecord(reader)
		if err != nil || !ok {
			stream.abort()
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return nil, nativeGitReadError(ctx, "read Git raw diff path", err)
		}
		entry, err := parseNativeGitDiffHeader(header, path, len(targetOID))
		if err != nil {
			stream.abort()
			return nil, err
		}
		entries = append(entries, entry)
		if len(entries) > maxEntries {
			stream.abort()
			return nil, errNativeGitDeltaTooLarge
		}
	}
}
