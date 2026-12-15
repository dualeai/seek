package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// TestFirstInterruptEndsALeaseWait opens a work-tree file while another
// process holds a write lease on it. That process ignores the break signal,
// as a slow Samba or NFS server does. The open waits with no time limit of
// its own, and the first interrupt ends the wait with errLockWaitEnded.
func TestFirstInterruptEndsALeaseWait(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leased.txt")
	writeFixtureFile(t, path, "leased\n")
	holder := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLeaseHolderHelper$")
	holder.Env = append(os.Environ(), leaseHolderHelperEnv+"="+path)
	stdin, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = holder.Wait()
	}()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); strings.TrimSpace(line) != "leased" {
		t.Skipf("this host gives no write lease: %q %v", line, err)
	}
	waits := newLockWaits(t.Context())
	ctx, cancel := context.WithCancel(withLockWaits(t.Context(), waits))
	defer cancel()
	_, waiting := captureTestLogsWithSignal(t, slog.LevelWarn, leaseBreak.line, path)
	ended := false
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-waiting:
		case <-ctx.Done():
			return
		}
		if ended = waits.endRunning(); !ended {
			// The interrupt cannot end a wait that is not counted: the
			// context ends it, so the test fails instead of hanging.
			cancel()
		}
	}()
	file, err := openWorkTreeFile(ctx, path)
	if err == nil {
		_ = file.Close()
	}
	cancel()
	<-stopped
	if !ended || !errors.Is(err, errLockWaitEnded) {
		t.Fatalf("open under a lease at an interrupt: ended=%v err=%v, want errLockWaitEnded", ended, err)
	}
}

// TestLeaseHolderHelper is the child process of
// TestFirstInterruptEndsALeaseWait. It opens the file at the path in
// leaseHolderHelperEnv, ignores the break signal (SIGIO), takes a write lease,
// and writes "leased". It keeps the lease until its stdin closes. When the
// host gives no lease, it writes the error.
func TestLeaseHolderHelper(t *testing.T) {
	path := os.Getenv(leaseHolderHelperEnv)
	if path == "" {
		t.Skip("the child process of TestFirstInterruptEndsALeaseWait")
	}
	signal.Ignore(syscall.SIGIO)
	file, err := os.Open(path)
	if err != nil {
		fmt.Println("open:", err)
		os.Exit(1)
	}
	if _, err := unix.FcntlInt(file.Fd(), unix.F_SETLEASE, unix.F_WRLCK); err != nil {
		fmt.Println("lease:", err)
		os.Exit(1)
	}
	fmt.Println("leased")
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = file.Close()
	os.Exit(0)
}

// noKernelWaitSafetyWake does nothing on Linux: the kernel wait is a blocking
// flock, which has no safety wake.
func noKernelWaitSafetyWake(*testing.T) {}
