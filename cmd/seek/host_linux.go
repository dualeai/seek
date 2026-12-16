package main

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// hostPhysicalMemory returns the host's physical memory in bytes, or zero when
// the system does not report it. It is one sysinfo call, so process start stays
// fast.
func hostPhysicalMemory() int64 {
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return 0
	}
	return int64(uint64(info.Totalram) * uint64(info.Unit))
}

// pidsCgroupFiles are the limit and use files of the pids controller. cgroup
// v1 and v2 give them the same names.
var pidsCgroupFiles = [2]string{"pids.max", "pids.current"}

// hostThreadLimit is the lower of the soft RLIMIT_NPROC and the smallest pids
// room (linuxCgroupRoom), or math.MaxUint64 when neither gives a value. Past
// either one, a thread start fails, and the Go runtime stops the process. The
// soft RLIMIT_NPROC limits the processes and threads of the user. The kernel
// does not apply it to the root user of the initial user namespace, or to a
// process with CAP_SYS_RESOURCE or CAP_SYS_ADMIN. This function takes it for
// them too. Root in another user namespace, as in a rootless container, gets
// no such exemption. A pids limit applies to the tasks of a cgroup and of its
// children. This function does not read kernel.threads-max, the limit on the
// tasks of the whole system.
//
// NOTE: so an exempt process with a low soft RLIMIT_NPROC gets a lower
// callWork bound than it needs, which can cost time. An exact check needs
// /proc/self/uid_map and the capability sets of the process. A user ID check
// alone would skip the limit in a rootless container, where it applies. The
// owner decides.
func hostThreadLimit() uint64 {
	limit := uint64(math.MaxUint64)
	var procs unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NPROC, &procs) == nil && procs.Cur > 0 {
		limit = procs.Cur
	}
	if room, ok := linuxCgroupRoom("pids", pidsCgroupFiles, pidsCgroupFiles); ok {
		limit = min(limit, uint64(room))
	}
	return limit
}

// linuxCgroupRoom returns the smallest room (limit less use, at least 0) of the
// cgroups of controller that hold this process. These are its own cgroup and
// each parent that the cgroup mount shows. A parent can set a lower limit than
// its child. The use counts the whole cgroup, so the room also subtracts the
// use of other processes. v2 and v1 name the limit and use files in cgroup v2
// and v1. It reports false when no cgroup sets a limit.
func linuxCgroupRoom(controller string, v2, v1 [2]string) (int64, bool) {
	cgroups, _ := os.ReadFile("/proc/self/cgroup")
	mounts, _ := os.ReadFile("/proc/self/mountinfo")
	return smallestCgroupRoom(linuxCgroupFiles(cgroups, mounts, controller, v2, v1))
}

// linuxCgroupFiles returns the limit and use file pairs of controller for the
// /proc/self/cgroup and /proc/self/mountinfo content. It gives the pair of the
// cgroup of the process first, then the pair of each parent up to the mount
// (linuxCgroupMount). Each cgroup line is "hierarchy-ID:controllers:path" (man
// 7 cgroups). A v1 line that lists controller gives the v1 hierarchy. Else the
// "0::" line gives the v2 hierarchy. A controller is in one hierarchy only. In
// the hybrid layout, the v2 hierarchy holds no controller. With neither line,
// it gives the v2 root and the v1 root below /sys/fs/cgroup. With a line but
// no mount that reaches its cgroup, it gives no pair.
func linuxCgroupFiles(cgroups, mounts []byte, controller string, v2, v1 [2]string) [][2]string {
	path, fsType, names, found := "", "cgroup2", v2, false
	for _, line := range strings.Split(string(cgroups), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			path, found = parts[2], true
		} else if slices.Contains(strings.Split(parts[1], ","), controller) {
			path, fsType, names, found = parts[2], "cgroup", v1, true
			break
		}
	}
	if !found {
		const root = "/sys/fs/cgroup"
		return append(linuxCgroupHierarchy(root, "", v2), linuxCgroupHierarchy(filepath.Join(root, controller), "", v1)...)
	}
	mount, relative, ok := linuxCgroupMount(mounts, fsType, controller, path)
	if !ok {
		return nil
	}
	return linuxCgroupHierarchy(mount, relative, names)
}

// mountinfoEscapes undoes the octal escapes of a mountinfo path. The kernel
// escapes a space, tab, newline and backslash there.
var mountinfoEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// linuxCgroupMount finds the first mount in the /proc/self/mountinfo content
// that reaches the cgroup at path. It returns the mount point and path less the
// mount root, or false when no mount reaches the cgroup. It follows the match
// rule of Go's runtime (internal/runtime/cgroup, parseCPUMount). Each line is
// "ID parent major:minor root mount-point options [optional...] - type source
// super-options" (man 5 proc_pid_mountinfo). The kernel puts one space between
// fields and escapes a space in a path. So the parse splits on single spaces,
// and a field can be empty, such as the source. The mount must have type
// fsType, and a v1 mount must list controller in its super options. The mount
// root must hold path. When path less the root starts with "/..", the cgroup is
// not below the mount root, so the mount cannot reach it.
func linuxCgroupMount(mounts []byte, fsType, controller, path string) (string, string, bool) {
	for _, line := range strings.Split(string(mounts), "\n") {
		head, tail, ok := strings.Cut(line, " - ")
		fields, fs := strings.Split(head, " "), strings.Split(tail, " ")
		if !ok || len(fields) < 5 || fs[0] != fsType ||
			fsType == "cgroup" && (len(fs) < 3 || !slices.Contains(strings.Split(fs[2], ","), controller)) {
			continue
		}
		relative := path
		if root := mountinfoEscapes.Replace(fields[3]); root != "/" {
			rest, held := strings.CutPrefix(path, root)
			if !held || rest != "" && rest[0] != '/' {
				continue
			}
			relative = rest
		}
		if relative == "/.." || strings.HasPrefix(relative, "/../") {
			continue
		}
		return mountinfoEscapes.Replace(fields[4]), relative, true
	}
	return "", "", false
}

// linuxCgroupHierarchy returns the pair of files that names gives for the
// cgroup at relative below root, then the pair of each parent up to root. A
// relative path cannot leave root.
func linuxCgroupHierarchy(root, relative string, names [2]string) [][2]string {
	relative = strings.TrimPrefix(filepath.Clean("/"+relative), "/")
	files := make([][2]string, 0, strings.Count(relative, "/")+2)
	for {
		dir := filepath.Join(root, relative)
		files = append(files, [2]string{filepath.Join(dir, names[0]), filepath.Join(dir, names[1])})
		if relative == "" {
			return files
		}
		relative = strings.TrimPrefix(filepath.Dir("/"+relative), "/")
	}
}

// smallestCgroupRoom returns the smallest room (limit less use, at least 0) of
// the limit and use file pairs. It reads a use file only when its limit file
// sets a limit. It reports false when no pair has both values.
func smallestCgroupRoom(files [][2]string) (int64, bool) {
	var room int64
	found := false
	for _, pair := range files {
		limit, ok := readLinuxCgroupValue(pair[0])
		if !ok {
			continue
		}
		used, ok := readLinuxCgroupValue(pair[1])
		if !ok {
			continue
		}
		if left := max(0, limit-used); !found || left < room {
			room, found = left, true
		}
	}
	return room, found
}

// readLinuxCgroupValue reads one cgroup value. It reports false when the file
// is missing or the value means no limit.
func readLinuxCgroupValue(path string) (int64, bool) {
	content, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	value := strings.TrimSpace(string(content))
	if value == "max" {
		return 0, false
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	// cgroup v1 uses values near MaxInt64 for an unlimited group.
	if err != nil || parsed < 0 || parsed >= 1<<60 {
		return 0, false
	}
	return parsed, true
}
