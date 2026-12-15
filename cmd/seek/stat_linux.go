package main

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// statMtimeNano returns the modification time in nanoseconds from a Stat_t.
func statMtimeNano(s syscall.Stat_t) int64 {
	return s.Mtim.Nano()
}

// statCtimeNano returns the status change time in nanoseconds from a Stat_t.
func statCtimeNano(s syscall.Stat_t) int64 {
	return s.Ctim.Nano()
}

// statDataless reports false: Linux has no cloud-only file flag.
func statDataless(*unix.Stat_t) bool {
	return false
}

// syncFileData writes the data of f to the drive (fdatasync(2)).
func syncFileData(f *os.File) error {
	return barrierOrFsync(
		func() error { return unix.Fdatasync(int(f.Fd())) },
		func() error { return unix.Fsync(int(f.Fd())) },
	)
}

// syncFileBarrier writes the data of f to the drive (syncFileData). It returns
// after the drive has the data, so a later rename that publishes the file or
// its folder comes after it.
func syncFileBarrier(f *os.File) error { return syncFileData(f) }
