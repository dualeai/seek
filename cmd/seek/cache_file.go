package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// retryEINTR runs call again while it fails with EINTR: a signal can end a
// blocking system call, such as a sync, before the call ends.
func retryEINTR(call func() error) error {
	for {
		if err := call(); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// barrierOrFsync runs the sync call barrier. When the file system does not
// implement it, it runs the plain fsync(2) call fsync. On SMB, NFS, and FUSE
// such a call can fail with ENOTSUP, ENOTTY, or EINVAL. Go's File.Sync falls
// back to fsync(2) on ENOTSUP for the same reason. A cache on such a file
// system then stays usable. Both calls retry EINTR.
func barrierOrFsync(barrier, fsync func() error) error {
	err := retryEINTR(barrier)
	if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOTTY) || errors.Is(err, syscall.EINVAL) {
		return retryEINTR(fsync)
	}
	return err
}

// cacheTempInfix joins the name of a cache file and the random part of its
// temporary file: <name>.tmp-<random> (writeCacheFileAtomic). The collector
// reads that one shape (cacheTempBase).
const cacheTempInfix = ".tmp-"

// publishMode is how writeCacheFileAtomic puts a written file in place.
type publishMode uint8

const (
	// publishReplace renames the file over any file at the name.
	publishReplace publishMode = iota
	// publishIfAbsent links the file to the name only when the name does
	// not exist. Else the error wraps fs.ErrExist, and the file at the name
	// stays.
	publishIfAbsent
)

// writeCacheFileAtomic writes dir/name through a temporary file of its own,
// dir/<name>.tmp-<random>. write fills it. Then the file gets mode perm under
// any umask (setTempMode), closes, and mode puts it in place. A failed step
// removes the temporary file, and publishIfAbsent removes it after the link.
// Two writers never share a temporary file. So a writer needs no lock to
// publish a whole file, and a reader sees the old file or a whole new one.
//
// It does not sync. A file that a later process trusts with no check that
// fails closed syncs in write (syncFileBarrier) before the publish. Every
// other cache file has a check that rebuilds it.
//
// A write of a file that publishes a corpus gives the corpus a publish number
// for the budget step of the command (notePublish).
func writeCacheFileAtomic(dir, name string, perm os.FileMode, mode publishMode, write func(*os.File) error) error {
	tmp, err := os.CreateTemp(dir, name+cacheTempInfix+"*")
	if err != nil {
		return err
	}
	err = errors.Join(write(tmp), setTempMode(tmp, perm), tmp.Close())
	if err == nil {
		publish := os.Rename
		if mode == publishIfAbsent {
			publish = os.Link
		}
		err = publish(tmp.Name(), filepath.Join(dir, name))
	}
	if err != nil || mode == publishIfAbsent {
		_ = os.Remove(tmp.Name())
	}
	if err == nil {
		notePublish(dir, name)
	}
	return err
}

// setTempMode gives the temporary file f the mode perm. os.CreateTemp makes it
// with mode 0600 less the umask, so a usual umask leaves a 0600 file with no
// change to make. It reads the mode first: on a loaded macOS host a chmod took
// about 85 µs, and a stat of the open file 0.5 µs.
func setTempMode(f *os.File, perm os.FileMode) error {
	if info, err := f.Stat(); err == nil && info.Mode().Perm() == perm {
		return nil
	}
	return f.Chmod(perm)
}

// writeCacheFile writes value to dir/name with mode 0600
// (writeCacheFileAtomic). Only the cache owner reads the cache.
func writeCacheFile(dir, name, value string) error {
	return writeCacheFileAtomic(dir, name, 0o600, publishReplace, func(f *os.File) error {
		_, err := f.WriteString(value)
		return err
	})
}

// writeCacheJSON writes v as JSON and a line end to dir/name with mode 0600
// (writeCacheFileAtomic). Every JSON cache record goes through it. The encoder
// writes the whole record in one write.
func writeCacheJSON(dir, name string, v any) error {
	return writeCacheFileAtomic(dir, name, 0o600, publishReplace, func(f *os.File) error {
		return json.NewEncoder(f).Encode(v)
	})
}

// readCacheFile reads small cached text and removes outer white space.
func readCacheFile(dir, name string) string {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// removeCacheFile removes dir/name (best effort). The collector removes a
// temporary file that a killed writer left (cacheTempBase), outside a folder
// that the GC keeps whole.
func removeCacheFile(dir, name string) { _ = os.Remove(filepath.Join(dir, name)) }

// cacheTempBase gives the name of the file whose temporary file is name.
func cacheTempBase(name string) (string, bool) {
	base, _, ok := strings.Cut(name, cacheTempInfix)
	return base, ok
}

// touchCacheMarker sets the modification time of the empty marker at path to
// now. It makes the marker when it is missing. The GC and the budget eviction
// read the time of a corpus's use (corpusUsedPath). The GC reads the time of
// the last GC (gcStampPath). Other readers need only the marker to exist. An
// empty file is whole when it exists, so it needs no temporary file.
func touchCacheMarker(path string) error {
	now := time.Now()
	err := os.Chtimes(path, now, now)
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// mkdirCache makes dir with mode 0700, and fixes the mode of a folder that
// exists with another mode. Each caller makes a private folder: an asset
// folder, a Core ML key folder or a vector generation. It checks first, so a
// warm start writes no metadata.
func mkdirCache(dir string) error {
	const perm = 0o700
	if err := os.MkdirAll(dir, perm); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if info.Mode().Perm() != perm {
		return os.Chmod(dir, perm)
	}
	return nil
}

// fileStamp is a file as one stat saw it. A later stat that finds the same
// device, inode, mtime, and ctime sees the same file (the caller keeps the size
// and compares it too). A write, a truncate, a chmod, a link, or a rename over
// the path changes one of them. A user process cannot set the ctime back. The
// semantic manifest stores the stamp of its rows file (RowsCheck).
type fileStamp struct {
	Device  uint64 `json:"device"`
	Inode   uint64 `json:"inode"`
	MtimeNs int64  `json:"mtime_ns"`
	CtimeNs int64  `json:"ctime_ns"`
}

// fileStampOf gives the stamp of info. Seek builds for darwin and linux only,
// where the os package gives a *syscall.Stat_t for every FileInfo.
func fileStampOf(info os.FileInfo) fileStamp {
	st := info.Sys().(*syscall.Stat_t)
	return fileStamp{
		Device:  uint64(st.Dev),
		Inode:   st.Ino,
		MtimeNs: statMtimeNano(*st),
		CtimeNs: statCtimeNano(*st),
	}
}

// fileStampName names a file as one stat saw it: a hash of its size and its
// fileStamp. A cache file that trusts another file by its stat carries this
// name (an installed asset's marker, a private Git index copy).
func fileStampName(info os.FileInfo) string {
	s := fileStampOf(info)
	return newCacheKey("seek-file-stamp-v1").addUint(uint64(info.Size()), s.Device, s.Inode, uint64(s.MtimeNs), uint64(s.CtimeNs)).hex(16)
}

// lstatRegular returns the stat of path when it is a regular file; it follows
// no symbolic link.
func lstatRegular(path string) (os.FileInfo, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	return info, true
}

// openRegularCacheFile opens path when it is a regular file. It fails when path
// is a symbolic link, or when the file changes between the check and the open.
func openRegularCacheFile(path string) (*os.File, error) {
	info, ok := lstatRegular(path)
	if !ok {
		return nil, fmt.Errorf("%s is missing or not a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		_ = file.Close()
		return nil, fmt.Errorf("%s changed while opening", path)
	}
	return file, nil
}

// decodeStrictJSON decodes content into v and fails on an unknown field, a
// duplicate key, or bytes after the value. A cache record that holds one entry
// per file decodes with json.Unmarshal instead: this check is a second full
// pass. The check reads the first value only; the decode finds bytes after it.
func decodeStrictJSON(content []byte, v any) error {
	if err := validateJSONValue(json.NewDecoder(bytes.NewReader(content))); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	return requireJSONEOF(decoder)
}

// validateJSONValue reads one JSON value and rejects an object with a
// duplicate key. Decoder.Token returns an error for a token out of place. So a
// value never starts with a closing delimiter, and an object key is always a
// string. The token after the last member or element closes its object or
// array.
func validateJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := make(map[string]struct{})
		for decoder.More() {
			nameToken, err := decoder.Token()
			if err != nil {
				return err
			}
			name, _ := nameToken.(string)
			if _, exists := seen[name]; exists {
				return fmt.Errorf("duplicate JSON field %q", name)
			}
			seen[name] = struct{}{}
			if err := validateJSONValue(decoder); err != nil {
				return err
			}
		}
		if _, err := decoder.Token(); err != nil {
			return fmt.Errorf("JSON object is not closed")
		}
	case json.Delim('['):
		for decoder.More() {
			if err := validateJSONValue(decoder); err != nil {
				return err
			}
		}
		if _, err := decoder.Token(); err != nil {
			return fmt.Errorf("JSON array is not closed")
		}
	}
	return nil
}

func requireJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("JSON has trailing data")
		}
		return err
	}
	return nil
}
