package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestWriteCacheFileAtomic checks each publish mode of the one cache writer.
// replace puts the new bytes over a file. ifAbsent makes a missing name, and
// keeps a present one with fs.ErrExist. A failed write keeps the old bytes. No
// case leaves a temporary file.
func TestWriteCacheFileAtomic(t *testing.T) {
	failed := errors.New("write failed")
	for _, tc := range []struct {
		name     string
		old      string // "" = no file at the name
		mode     publishMode
		writeErr error
		wantErr  error
		want     string
	}{
		{name: "replace over a file", old: "old", mode: publishReplace, want: "new"},
		{name: "replace on a missing name", mode: publishReplace, want: "new"},
		{name: "ifAbsent on a missing name", mode: publishIfAbsent, want: "new"},
		{name: "ifAbsent on a present name", old: "old", mode: publishIfAbsent, wantErr: fs.ErrExist, want: "old"},
		{name: "failed write", old: "old", mode: publishReplace, writeErr: failed, wantErr: failed, want: "old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, stateFile)
			if tc.old != "" {
				if err := os.WriteFile(path, []byte(tc.old), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err := writeCacheFileAtomic(dir, stateFile, 0o600, tc.mode, func(f *os.File) error {
				_, _ = f.WriteString("new")
				return tc.writeErr
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != tc.want {
				t.Fatalf("file = %q (err %v), want %q", got, err, tc.want)
			}
			requireOnlyFile(t, dir, stateFile)
		})
	}
}

// requireOnlyFile fails unless dir holds name and nothing else. So it finds a
// temporary file that a writer left, whatever the shape of its name.
func requireOnlyFile(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != name {
		names := make([]string, len(entries))
		for i, entry := range entries {
			names[i] = entry.Name()
		}
		t.Fatalf("the folder holds %v, want only %s", names, name)
	}
}

// TestCacheTempNameNamesItsRecord captures the temporary file that
// writeCacheFileAtomic writes. The file is in the folder of the record, and
// the collector reads the name of the record from its name (cacheTempBase). So
// the GC keeps a young temporary file of a held name and removes an aged one.
func TestCacheTempNameNamesItsRecord(t *testing.T) {
	dir := t.TempDir()
	var tmp string
	if err := writeCacheFileAtomic(dir, stateFile, 0o600, publishReplace, func(f *os.File) error {
		tmp = f.Name()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if base, ok := cacheTempBase(filepath.Base(tmp)); filepath.Dir(tmp) != dir || !ok || base != stateFile {
		t.Fatalf("temporary file %s gives the record %q (ok %t), want %s in %s", tmp, base, ok, stateFile, dir)
	}
}

// TestWriteCacheFileConcurrentWriters writes one record from 800 goroutines
// (16 values, 50 writers each), as processes with no exclusive lock do. Every
// write succeeds, the record is the whole value of one writer, and no
// temporary file stays.
func TestWriteCacheFileConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	values := make(map[string]bool, 16)
	var wait sync.WaitGroup
	errs := make(chan error, 16*50)
	for index := range 16 {
		value := strings.Repeat(fmt.Sprint(index%10), 1+index*97)
		values[value] = true
		for range 50 {
			wait.Go(func() { errs <- writeCacheFile(dir, bm25StatsFile, value) })
		}
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a concurrent write failed: %v", err)
		}
	}
	got, err := os.ReadFile(filepath.Join(dir, bm25StatsFile))
	if err != nil || !values[string(got)] {
		t.Fatalf("record is not one whole value: %d bytes, err %v", len(got), err)
	}
	requireOnlyFile(t, dir, bm25StatsFile)
}

// TestWriteCacheFileModeUnderNarrowUmask writes a record under a umask that
// removes the owner write bit. The record still has mode 0600, so the owner
// can replace it. The test is not parallel, because the umask is a process
// setting.
func TestWriteCacheFileModeUnderNarrowUmask(t *testing.T) {
	dir := t.TempDir()
	old := syscall.Umask(0o277)
	t.Cleanup(func() { syscall.Umask(old) })
	if err := writeCacheFile(dir, corpusSizeFile, "1"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, corpusSizeFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("record mode %#o, want 0600", info.Mode().Perm())
	}
}

// TestFileStampNameFollowsTheFile checks that the stamp name of a file stays
// while the file stays. It changes after a write that changes the size, with
// the modification time set one second later.
func TestFileStampNameFollowsTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	stat := func() os.FileInfo {
		t.Helper()
		info, ok := lstatRegular(path)
		if !ok {
			t.Fatalf("%s is not a regular file", path)
		}
		return info
	}
	first := fileStampName(stat())
	if again := fileStampName(stat()); again != first {
		t.Fatalf("stamp name of one file changed: %s then %s", first, again)
	}
	if err := os.WriteFile(path, []byte("three"), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if fileStampName(stat()) == first {
		t.Fatal("stamp name did not change after a write")
	}
}

// TestBarrierOrFsyncFallsBackAndRetries gives barrierOrFsync a barrier that a
// signal stops once and that the file system does not implement. Its fsync also
// stops once for a signal. The sync retries each EINTR and ends with fsync.
// Another barrier error (EIO) returns as is, with no fsync.
func TestBarrierOrFsyncFallsBackAndRetries(t *testing.T) {
	for _, unsupported := range []error{syscall.ENOTSUP, syscall.ENOTTY, syscall.EINVAL} {
		barriers, fsyncs := 0, 0
		err := barrierOrFsync(
			func() error {
				if barriers++; barriers == 1 {
					return syscall.EINTR
				}
				return unsupported
			},
			func() error {
				if fsyncs++; fsyncs == 1 {
					return syscall.EINTR
				}
				return nil
			},
		)
		if err != nil || barriers != 2 || fsyncs != 2 {
			t.Fatalf("%v: err=%v barriers=%d fsyncs=%d, want nil, 2, 2", unsupported, err, barriers, fsyncs)
		}
	}
	fsyncs := 0
	err := barrierOrFsync(func() error { return syscall.EIO }, func() error { fsyncs++; return nil })
	if !errors.Is(err, syscall.EIO) || fsyncs != 0 {
		t.Fatalf("EIO: err=%v fsyncs=%d, want EIO and no fsync", err, fsyncs)
	}
}
