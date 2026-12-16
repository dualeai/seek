package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLinuxCgroupFiles(t *testing.T) {
	const root = "/sys/fs/cgroup"
	memoryV2 := [2]string{"memory.max", "memory.current"}
	memoryV1 := [2]string{"memory.limit_in_bytes", "memory.usage_in_bytes"}
	pair := func(dir string, names [2]string) [2]string {
		return [2]string{filepath.Join(dir, names[0]), filepath.Join(dir, names[1])}
	}
	names := map[string][2][2]string{"memory": {memoryV2, memoryV1}, "pids": {pidsCgroupFiles, pidsCgroupFiles}}
	const (
		v2Mount  = "30 23 0:26 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime shared:4 - cgroup2 cgroup2 rw,nsdelegate\n"
		v1Mounts = "25 23 0:22 / /sys/fs/cgroup/unified rw,nosuid shared:5 - cgroup2 cgroup2 rw\n" +
			"26 23 0:23 / /sys/fs/cgroup/systemd rw,nosuid shared:6 - cgroup cgroup rw,xattr,name=systemd\n" +
			"31 23 0:28 / /sys/fs/cgroup/memory rw,nosuid shared:11 - cgroup cgroup rw,memory\n" +
			"32 23 0:29 / /sys/fs/cgroup/blkio,pids rw,nosuid shared:12 - cgroup cgroup rw,blkio,pids\n"
	)
	cases := []struct {
		name       string
		content    string
		mounts     string
		controller string
		want       [][2]string
	}{
		{
			name:       "v2 cgroup and its parents",
			content:    "0::/worker.slice/job\n",
			mounts:     v2Mount,
			controller: "memory",
			want: [][2]string{
				pair(root+"/worker.slice/job", memoryV2),
				pair(root+"/worker.slice", memoryV2),
				pair(root, memoryV2),
			},
		},
		{
			name:       "v2 namespace root",
			content:    "0::/\n",
			mounts:     v2Mount,
			controller: "pids",
			want:       [][2]string{pair(root, pidsCgroupFiles)},
		},
		{
			name:       "v2 mount point with a vertical tab, which the kernel does not escape",
			content:    "0::/\n",
			mounts:     "30 23 0:26 / /sys/fs/cg\vroup rw,nosuid shared:4 - cgroup2 cgroup2 rw\n",
			controller: "pids",
			want:       [][2]string{pair("/sys/fs/cg\vroup", pidsCgroupFiles)},
		},
		{
			name:       "v2 mount with an empty source",
			content:    "0::/\n",
			mounts:     "30 23 0:26 / /sys/fs/cgroup rw,nosuid shared:4 - cgroup2  rw,nsdelegate\n",
			controller: "pids",
			want:       [][2]string{pair(root, pidsCgroupFiles)},
		},
		{
			name:       "v2 cgroup above the mount root",
			content:    "0::/../../init\n",
			mounts:     v2Mount,
			controller: "memory",
		},
		{
			name:    "v1 cgroup less the mount root",
			content: "5:pids:/docker/abc/system.slice/x.service\n1:name=systemd:/docker/abc/system.slice/x.service\n",
			mounts: "40 30 0:28 /docker/abc /sys/fs/cgroup/memory ro master:11 - cgroup cgroup rw,memory\n" +
				"41 30 0:29 /docker/ab /mnt/other ro master:12 - cgroup cgroup rw,pids\n" +
				"42 30 0:29 /docker/abc /sys/fs/cgroup/pids ro master:12 - cgroup cgroup rw,pids\n",
			controller: "pids",
			want: [][2]string{
				pair(root+"/pids/system.slice/x.service", pidsCgroupFiles),
				pair(root+"/pids/system.slice", pidsCgroupFiles),
				pair(root+"/pids", pidsCgroupFiles),
			},
		},
		{
			name:       "escaped mount root and mount point",
			content:    "0::/a b/c\n",
			mounts:     `30 23 0:26 /a\040b /sys/fs/cgroup\134x rw - cgroup2 cgroup2 rw` + "\n",
			controller: "pids",
			want:       [][2]string{pair(root+`\x/c`, pidsCgroupFiles), pair(root+`\x`, pidsCgroupFiles)},
		},
		{
			name:       "v1 pids in a controller list",
			content:    "6:blkio,pids:/user.slice/u\n0::/user.slice/u\n",
			mounts:     v1Mounts,
			controller: "pids",
			want: [][2]string{
				pair(root+"/blkio,pids/user.slice/u", pidsCgroupFiles),
				pair(root+"/blkio,pids/user.slice", pidsCgroupFiles),
				pair(root+"/blkio,pids", pidsCgroupFiles),
			},
		},
		{
			name:       "hybrid layout: the v1 memory line comes first",
			content:    "4:memory:/a\n1:name=systemd:/a\n0::/a\n",
			mounts:     v1Mounts,
			controller: "memory",
			want:       [][2]string{pair(root+"/memory/a", memoryV1), pair(root+"/memory", memoryV1)},
		},
		{
			name:       "only a v1 line of another controller",
			content:    "4:memory:/a\n",
			mounts:     v1Mounts,
			controller: "pids",
			want:       [][2]string{pair(root, pidsCgroupFiles), pair(root+"/pids", pidsCgroupFiles)},
		},
		{
			name:       "no content",
			controller: "memory",
			want:       [][2]string{pair(root, memoryV2), pair(root+"/memory", memoryV1)},
		},
	}
	for _, c := range cases {
		files := names[c.controller]
		if got := linuxCgroupFiles([]byte(c.content), []byte(c.mounts), c.controller, files[0], files[1]); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: files = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSmallestCgroupRoom(t *testing.T) {
	dir := t.TempDir()
	file := func(name, value string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	missing := filepath.Join(dir, "missing")
	cases := []struct {
		name  string
		files [][2]string
		room  int64
		ok    bool
	}{
		{
			name: "smallest room of the levels",
			files: [][2]string{
				{file("a.max", "3000"), file("a.current", "100")},
				{file("b.max", "max"), file("b.current", "50")},
				{file("c.max", "2000"), file("c.current", "1990")},
			},
			room: 10, ok: true,
		},
		{
			name:  "use above the limit",
			files: [][2]string{{file("d.max", "100"), file("d.current", "120")}},
			room:  0, ok: true,
		},
		{
			name: "no limit",
			files: [][2]string{
				{file("e.max", "max"), file("e.current", "5")},
				{missing, missing},
				{file("f.max", "9223372036854771712"), file("f.current", "1")},
			},
		},
		{
			name:  "no use file",
			files: [][2]string{{file("g.max", "10"), missing}},
		},
	}
	for _, c := range cases {
		if room, ok := smallestCgroupRoom(c.files); room != c.room || ok != c.ok {
			t.Errorf("%s: room = %d, %v, want %d, %v", c.name, room, ok, c.room, c.ok)
		}
	}
}

// TestHostThreadLimitTakesTheSoftNprocLimit starts a child process of the test
// binary that lowers its own soft RLIMIT_NPROC to n (TestLoweredNprocHelper).
// This process keeps its limit, so a thread start that fails under the lower
// limit stops only the child. n stays below the Go limit and half of the
// cgroup room, so only the nproc read can give it. callWorkBound and the first
// callWorkLimit of the child must then give half of n, or less for a low
// open-file limit.
func TestHostThreadLimitTakesTheSoftNprocLimit(t *testing.T) {
	var procs, files unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NPROC, &procs); err != nil {
		t.Fatal(err)
	}
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &files); err != nil {
		t.Fatal(err)
	}
	n := min(9000, procs.Cur)
	if room, ok := linuxCgroupRoom("pids", pidsCgroupFiles, pidsCgroupFiles); ok {
		n = min(n, uint64(room)/2)
	}
	// The child stops when the user already has n tasks or more. A low n makes
	// that more likely.
	if n < 512 {
		t.Skipf("the soft RLIMIT_NPROC or the cgroup room is too low to lower: n=%d", n)
	}
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLoweredNprocHelper$")
	child.Env = append(os.Environ(), loweredNprocHelperEnv+"="+strconv.FormatUint(n, 10))
	out, err := child.CombinedOutput()
	var got uint64
	var bound, limit int
	if _, scanErr := fmt.Sscanf(string(out), "nproc %d %d %d", &got, &bound, &limit); err != nil || scanErr != nil {
		t.Fatalf("child process: %v, %v\n%s", err, scanErr, out)
	}
	t.Logf("uid %d, soft RLIMIT_NPROC %d (this process %d), hostThreadLimit %d, callWorkBound %d, callWorkLimit %d, open-file limit %d",
		os.Getuid(), n, procs.Cur, got, bound, limit, files.Cur)
	if got != n {
		t.Fatalf("hostThreadLimit = %d, want the soft RLIMIT_NPROC %d", got, n)
	}
	if want := int(max(1, min(goThreadLimit, n, files.Cur)/2)); bound != want || limit != want {
		t.Fatalf("callWorkBound = %d, callWorkLimit = %d, want %d", bound, limit, want)
	}
}

// TestLoweredNprocHelper is the child process of
// TestHostThreadLimitTakesTheSoftNprocLimit. It lowers its soft RLIMIT_NPROC to
// the value of loweredNprocHelperEnv. Then it writes hostThreadLimit,
// callWorkBound and callWorkLimit. No earlier code of this process reads
// callWorkLimit.
func TestLoweredNprocHelper(t *testing.T) {
	value := os.Getenv(loweredNprocHelperEnv)
	if value == "" {
		t.Skip("the child process of TestHostThreadLimitTakesTheSoftNprocLimit")
	}
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	var procs unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NPROC, &procs); err != nil {
		t.Fatal(err)
	}
	procs.Cur = n
	if err := unix.Setrlimit(unix.RLIMIT_NPROC, &procs); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("nproc %d %d %d\n", hostThreadLimit(), callWorkBound(), callWorkLimit())
}

// TestHostThreadLimitTakesThePidsRoom reads pids.max of the cgroup v2 of this
// process by itself. This process holds tasks of that cgroup, so
// hostThreadLimit must be below that limit. It skips when that cgroup sets no
// pids limit: run it in a container with --pids-limit. It also skips when the
// soft RLIMIT_NPROC is below that limit, because the nproc read alone then
// gives a lower value.
func TestHostThreadLimitTakesThePidsRoom(t *testing.T) {
	content, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Skip(err)
	}
	leaf, found := "", false
	for _, line := range strings.Split(string(content), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			leaf, found = path, true
		}
	}
	if !found {
		t.Skip("no cgroup v2 line in /proc/self/cgroup")
	}
	raw, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", leaf, "pids.max"))
	if err != nil {
		t.Skip(err)
	}
	limit, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		t.Skipf("the cgroup %s sets no pids limit: %q", leaf, raw)
	}
	var procs unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NPROC, &procs); err != nil {
		t.Fatal(err)
	}
	if procs.Cur < limit {
		t.Skipf("the soft RLIMIT_NPROC %d is below pids.max %d", procs.Cur, limit)
	}
	got := hostThreadLimit()
	t.Logf("cgroup %s, pids.max %d, soft RLIMIT_NPROC %d, hostThreadLimit %d, callWorkBound %d", leaf, limit, procs.Cur, got, callWorkBound())
	if got >= limit {
		t.Fatalf("hostThreadLimit = %d, want below pids.max %d", got, limit)
	}
}
