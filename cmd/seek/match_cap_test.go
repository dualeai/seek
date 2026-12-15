package main

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const matchCapMarker = "zqmatchcap"

// matchCapFiles fits in one shard: two files with 10,000 matching lines each
// and one file with a single match. A per-shard cap of 10,000 matches hides at
// least one file in any document order.
var matchCapFiles = map[string]int{"a_big.txt": 10_000, "b_big.txt": 10_000, "z_small.txt": 1}

// TestNoPerShardMatchCap proves that no per-shard match cap hides a file of
// matchCapFiles. With no file limit, every file shows. With a limit of one
// file, the total is the same for one folder operand and for one operand per
// file.
func TestNoPerShardMatchCap(t *testing.T) {
	requireTools(t)
	root := t.TempDir()
	var files []string
	for name, lines := range matchCapFiles {
		file := filepath.Join(root, name)
		if err := os.WriteFile(file, []byte(strings.Repeat(matchCapMarker+"\n", lines)), 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	setTestUserCache(t)

	out := searchMatchCapFixture(t, 0, root)
	for _, file := range files {
		if !strings.Contains(out, "## "+file) {
			t.Errorf("missing %q in output:\n%s", file, lastBytes(out))
		}
	}

	const want = "(showing 1 of 3)"
	whole := searchMatchCapFixture(t, 1, root)
	split := searchMatchCapFixture(t, 1, files...)
	if !strings.Contains(whole, want) || !strings.Contains(split, want) {
		t.Errorf("totals differ by operand split, want %q in both:\nwhole:\n%s\nsplit:\n%s", want, lastBytes(whole), lastBytes(split))
	}
}

// searchMatchCapFixture runs a text search with no model and shows one match
// per file, so the captured output stays small.
func searchMatchCapFixture(t *testing.T, limit int, operands ...string) string {
	t.Helper()
	out, err := seek(t, slices.Concat([]string{"--lexical-only", "-n", strconv.Itoa(limit), "-m", "1", matchCapMarker}, operands)...)
	if err != nil {
		t.Fatalf("run %v: %v", operands, err)
	}
	return out
}

// lastBytes returns the last 400 bytes of s, for a short failure message.
func lastBytes(s string) string {
	if len(s) <= 400 {
		return s
	}
	return s[len(s)-400:]
}

// TestHugeContextKeepsLinesAfterTheMatch proves that a context of math.MaxInt
// lines shows the lines before and after the match.
func TestHugeContextKeepsLinesAfterTheMatch(t *testing.T) {
	requireTools(t)
	root := t.TempDir()
	content := "one\ntwo\nzqhugecontext\nfour\nfive\n"
	if err := os.WriteFile(filepath.Join(root, "lines.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	setTestUserCache(t)
	out, err := seek(t, "--lexical-only", "-C", strconv.Itoa(math.MaxInt), "zqhugecontext", root)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, line := range []string{"1 one", "5 five"} {
		if !strings.Contains(out, line) {
			t.Fatalf("missing context line %q:\n%s", line, out)
		}
	}
}
