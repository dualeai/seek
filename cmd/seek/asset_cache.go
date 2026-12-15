//go:build cgo && (darwin || linux) && (amd64 || arm64)

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
)

// installPrivateAsset installs the asset in the zstd frame compressed as
// fileName in directory, and returns its path. The frame holds the decoded
// size and an XXH64 checksum, and the decoder fails on a mismatch of either. So
// the install checks what it writes and needs no expected digest. The decoded
// count must equal the size: a second frame after the first would give more
// bytes.
//
// The install trusts a regular file of that size whose marker exists
// (installedFileTrusted). That check is two lstat calls and no read. Before,
// each start read and hashed the installed file. For ONNX Runtime on
// darwin/arm64 that was 43.9 MB, 15 to 22 ms of CPU in each model process. The
// marker name
// holds the stamp of the file (installedFileMarker, fileStampName). A write, a
// truncate, a chmod, or a link sets a new ctime, which a user process cannot
// set back. A rename over the path gives a new inode. So a change through the
// file system makes the next start install the file again. A storage fault
// that keeps the stat values is not found, as for rows.bin.
//
// The install decodes into a temporary file, syncs it with a barrier, and
// renames it over the path (writeCacheFileAtomic). So after a crash or a power
// loss the path holds the old file, no file, or the whole new file. Then it
// makes the marker of the file that it finds at the path. A later rename by a
// peer gives a file with another marker name, so a marker never trusts a file
// that it does not name. Processes install with no lock: each writes the same
// bytes, and the last rename wins. The folder and the file get mode 0700.
//
// The GC of another seek version removes the folders of this version at once,
// in place. A folder make, a temporary file, or a rename then fails with
// ENOENT. After such a failure the install makes the folder and writes the
// file once more.
func installPrivateAsset(directory, fileName string, compressed []byte) (string, error) {
	var frame zstd.Header
	if err := frame.Decode(compressed); err != nil {
		return "", fmt.Errorf("read the embedded frame of %s: %w", fileName, err)
	}
	if !frame.HasFCS || !frame.HasCheckSum {
		return "", fmt.Errorf("the embedded frame of %s has no content size or no checksum", fileName)
	}
	size := int64(frame.FrameContentSize)
	path := filepath.Join(directory, fileName)
	if installedFileTrusted(path, size) {
		return path, nil
	}
	install := func() error {
		if err := mkdirCache(directory, 0o700); err != nil {
			return err
		}
		return writeCacheFileAtomic(directory, fileName, 0o700, publishReplace, func(f *os.File) error {
			return writePrivateAsset(f, compressed, size)
		})
	}
	err := install()
	if errors.Is(err, fs.ErrNotExist) {
		err = install()
	}
	if err != nil {
		// A peer process can install the same file at the same time.
		if installedFileTrusted(path, size) {
			return path, nil
		}
		return "", fmt.Errorf("install private asset: %w", err)
	}
	if info, ok := lstatRegular(path); ok {
		_ = touchCacheMarker(filepath.Join(directory, installedFileMarker(fileName, info)))
	}
	return path, nil
}

// writePrivateAsset decodes the zstd frame compressed into f, checks that it
// gave size bytes, and syncs f with a barrier (installPrivateAsset). Tests
// replace it to remove the install folder during the write, as the GC of
// another seek version does. No file-system event marks that time.
var writePrivateAsset = func(f *os.File, compressed []byte, size int64) error {
	decoder, err := zstd.NewReader(bytes.NewReader(compressed), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return err
	}
	defer decoder.Close()
	written, err := io.Copy(f, decoder)
	if err == nil && written != size {
		err = fmt.Errorf("decoded %d bytes, want %d", written, size)
	}
	if err != nil {
		return err
	}
	return syncFileBarrier(f)
}

// installedFileTrusted reports whether path is a regular file of size bytes
// whose marker exists (installedFileMarker).
func installedFileTrusted(path string, size int64) bool {
	info, ok := lstatRegular(path)
	if !ok || info.Size() != size {
		return false
	}
	_, err := os.Lstat(filepath.Join(filepath.Dir(path), installedFileMarker(filepath.Base(path), info)))
	return err == nil
}

// installSemanticRuntime installs the bundled library of a vector engine in
// its folder (semanticRuntimeDir, installPrivateAsset) and returns its path.
// engine names the library in errors (USearch, NumKong). engineDir and key
// name its folder, as the GC names it (seekCacheTree).
func installSemanticRuntime(engine, engineDir, key string, compressed []byte, fileName string) (string, error) {
	cacheRoot, err := seekUserCacheRoot()
	if err != nil {
		return "", err
	}
	path, err := installPrivateAsset(semanticRuntimeDir(cacheRoot, engineDir, key), fileName, compressed)
	if err != nil {
		return "", fmt.Errorf("load %s runtime: %w", engine, err)
	}
	return path, nil
}
