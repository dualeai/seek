package main

import (
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

// TestReplacedGitlinkIsNoEdge replaces a checked-out submodule and does not
// stage the change. A regular file is content of the parent. So the parent
// status must still report the path (--ignore-submodules=dirty keeps the
// typechange record), and a search finds the new file. A symlink is no edge. It
// can lead to its own repository (a cycle) or to a repository outside the
// search. In both cases the search ends, and the outside files stay absent. A
// search that follows the cycle stops the test at the go test timeout.
func TestReplacedGitlinkIsNoEdge(t *testing.T) {
	requireTools(t)
	const marker = "zqreplacedgitlinkmarker"
	f := newGraphFixture(t)
	sub := f.GitRepo("sub", "s.txt", "submodule content\n")
	parent := f.graphRepo("parent", "p.txt", marker)
	addTestSubmodule(t, parent, sub, "mysub")
	outside := f.graphRepo("outside", "o.txt", marker)
	gitlink := filepath.Join(parent, "mysub")
	for _, tc := range []struct {
		name    string
		replace func() error
		want    map[string]string
	}{
		{
			name:    "file",
			replace: func() error { return os.WriteFile(gitlink, []byte(marker+" parent/mysub\n"), 0o644) },
			want:    map[string]string{"parent/p.txt": "", "parent/mysub": "[uncommitted]"},
		},
		{
			name:    "symlink to the own repository",
			replace: func() error { return os.Symlink(".", gitlink) },
			want:    map[string]string{"parent/p.txt": ""},
		},
		{
			name:    "symlink to an outside repository",
			replace: func() error { return os.Symlink(outside, gitlink) },
			want:    map[string]string{"parent/p.txt": ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.RemoveAll(gitlink); err != nil {
				t.Fatal(err)
			}
			if err := tc.replace(); err != nil {
				t.Fatal(err)
			}
			setTestUserCache(t)
			logs := captureTestLogs(t, slog.LevelWarn)
			if got := graphSearch(t, marker, parent); !maps.Equal(got, tc.want) {
				t.Fatalf("found %v, want %v", got, tc.want)
			}
			// The path is content of the parent, not a failed child node.
			if records := logs.Records(); len(records) != 0 {
				t.Fatalf("unexpected warnings: %v", records)
			}
		})
	}
}
