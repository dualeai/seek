package main

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// statMtimeNano returns the modification time in nanoseconds from a Stat_t.
func statMtimeNano(s syscall.Stat_t) int64 {
	return s.Mtimespec.Nano()
}

// statCtimeNano returns the status change time in nanoseconds from a Stat_t.
func statCtimeNano(s syscall.Stat_t) int64 {
	return s.Ctimespec.Nano()
}

// sfDataless is SF_DATALESS (sys/stat.h): a cloud-only file whose content is
// not on disk.
const sfDataless = 0x40000000

// statDataless reports whether st is a dataless file: its flags hold
// SF_DATALESS.
func statDataless(st *unix.Stat_t) bool {
	return st.Flags&sfDataless != 0
}

// syncFileData writes the data of f to the drive (fsync(2)). On macOS it does
// not flush the drive cache: syncFileBarrier orders the writes.
func syncFileData(f *os.File) error {
	return retryEINTR(func() error { return unix.Fsync(int(f.Fd())) })
}

// syncFileBarrier writes the data of f to the drive and puts a barrier after it
// (fcntl F_BARRIERFSYNC). So a later write, such as the rename that publishes
// the file or its folder, reaches the disk after it. On a 64 KiB file, the
// median of 20 runs was 0.67 ms, against 4.01 ms for F_FULLFSYNC (File.Sync).
// A file system that has no barrier gets fsync(2) (barrierOrFsync).
func syncFileBarrier(f *os.File) error {
	return barrierOrFsync(
		func() error { _, err := unix.FcntlInt(f.Fd(), unix.F_BARRIERFSYNC, 0); return err },
		func() error { return unix.Fsync(int(f.Fd())) },
	)
}
