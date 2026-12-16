package main

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// TestHostThreadLimitReadsTheTaskThreadLimit compares hostThreadLimit with a
// read of kern.num_taskthreads by sysctl(8), a separate program. callWorkBound
// must then give half of the lowest of the Go limit, that value and the soft
// open-file limit. callWorkLimit must give the same value: no test changes
// these limits.
func TestHostThreadLimitReadsTheTaskThreadLimit(t *testing.T) {
	out, err := exec.Command("/usr/sbin/sysctl", "-n", "kern.num_taskthreads").Output()
	if err != nil {
		t.Fatal(err)
	}
	want, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	var files syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &files); err != nil {
		t.Fatal(err)
	}
	got, bound := hostThreadLimit(), callWorkBound()
	t.Logf("kern.num_taskthreads %d, hostThreadLimit %d, callWorkBound %d, open-file limit %d", want, got, bound, files.Cur)
	if got != want {
		t.Fatalf("hostThreadLimit = %d, want kern.num_taskthreads %d", got, want)
	}
	if wantBound := int(max(1, min(goThreadLimit, want, files.Cur)/2)); bound != wantBound {
		t.Fatalf("callWorkBound = %d, want %d", bound, wantBound)
	}
	if limit := callWorkLimit(); limit != bound {
		t.Fatalf("callWorkLimit = %d, want callWorkBound %d", limit, bound)
	}
}
