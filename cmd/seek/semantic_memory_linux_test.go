//go:build linux

package main

import "testing"

func TestParseLinuxMemAvailable(t *testing.T) {
	content := []byte("MemTotal: 1000 kB\nMemAvailable: 750 kB\n")
	if got := parseLinuxMemAvailable(content); got != 750*1024 {
		t.Fatalf("available memory = %d, want %d", got, 750*1024)
	}
}
