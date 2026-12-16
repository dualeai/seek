//go:build linux

package main

import (
	"bufio"
	"bytes"
	"os"
	"strconv"
	"strings"
)

// semanticHostAvailableMemory returns the bytes of memory that the host can
// give now, for the concurrency of the semantic build. It takes the smaller of
// MemAvailable and the room in the memory cgroups of this process. It returns
// 0 when it finds neither value.
func semanticHostAvailableMemory() int64 {
	content, err := os.ReadFile("/proc/meminfo")
	var hostAvailable int64
	if err == nil {
		hostAvailable = parseLinuxMemAvailable(content)
	}
	cgroupAvailable := linuxCgroupAvailableMemory()
	switch {
	case hostAvailable > 0 && cgroupAvailable > 0:
		return min(hostAvailable, cgroupAvailable)
	case cgroupAvailable > 0:
		return cgroupAvailable
	default:
		return hostAvailable
	}
}

// parseLinuxMemAvailable returns the MemAvailable bytes of /proc/meminfo
// content, or 0.
func parseLinuxMemAvailable(content []byte) int64 {
	scanner := bufio.NewScanner(bytes.NewReader(content))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 || fields[0] != "MemAvailable:" {
			continue
		}
		kilobytes, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || kilobytes <= 0 || kilobytes > (1<<63-1)/1024 {
			return 0
		}
		return kilobytes * 1024
	}
	return 0
}

// linuxCgroupAvailableMemory returns the smallest room of the memory cgroups
// of this process and their parents (linuxCgroupRoom). It returns 0 when no
// group has a limit. A group at its limit gives 1, because 0 means no limit.
func linuxCgroupAvailableMemory() int64 {
	room, ok := linuxCgroupRoom("memory",
		[2]string{"memory.max", "memory.current"},
		[2]string{"memory.limit_in_bytes", "memory.usage_in_bytes"})
	if !ok {
		return 0
	}
	return max(1, room)
}
