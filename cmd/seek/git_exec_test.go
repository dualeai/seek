package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestGitCommandHardening checks the hardening flags, the literal pathspecs,
// and the fixed environment of a Git command.
func TestGitCommandHardening(t *testing.T) {
	// A literal list, so a flag removed from gitHardeningArgs fails this test.
	hardening := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.sshCommand=",
		"-c", "log.showSignature=false",
		"-c", "diff.external=",
		"-c", "protocol.ext.allow=never",
		"--no-pager",
		"--no-replace-objects",
	}
	cmd := newGitCommand(t.Context(), "/repo", "status", "-z")
	if cmd.Dir != "/repo" {
		t.Fatalf("Dir=%q, want /repo", cmd.Dir)
	}
	want := append(append([]string{}, hardening...), "--literal-pathspecs", "status", "-z")
	if got := cmd.Args[1:]; !slices.Equal(got, want) {
		t.Fatalf("args=%q, want %q", got, want)
	}
	check := newGitCheckIgnoreCommand(t.Context(), "/repo", "-z", "--stdin")
	// Git rejects --literal-pathspecs for check-ignore.
	wantCheck := append(append([]string{}, hardening...), "check-ignore", "-z", "--stdin")
	if got := check.Args[1:]; !slices.Equal(got, wantCheck) {
		t.Fatalf("check-ignore args=%q, want %q", got, wantCheck)
	}
	if !slices.Contains(cmd.Env, "GIT_NO_LAZY_FETCH=1") || !slices.Contains(cmd.Env, "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("env lacks the stable values: %q", cmd.Env)
	}
}

// TestGitCommandErrorCarriesStderr checks that a Git error carries Git's
// stderr and wraps *exec.ExitError.
func TestGitCommandErrorCarriesStderr(t *testing.T) {
	requireGit(t)
	_, err := resolveGitPaths(t.Context(), t.TempDir())
	if err == nil {
		t.Fatal("rev-parse outside a repository succeeded")
	}
	if !strings.Contains(err.Error(), "not a git repository") {
		t.Fatalf("error %q lacks Git's reason", err)
	}
	if _, ok := errors.AsType[*exec.ExitError](err); !ok {
		t.Fatalf("error %v does not wrap *exec.ExitError", err)
	}
}

// TestGitCommandMissingGitIsTyped checks that a missing Git executable gives a
// gitUnavailableError.
func TestGitCommandMissingGitIsTyped(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := resolveGitPaths(t.Context(), t.TempDir())
	if _, ok := errors.AsType[*gitUnavailableError](err); !ok {
		t.Fatalf("error %v is not gitUnavailableError", err)
	}
}

// TestRepoGitConfigRunsOnceForConcurrentFirstCalls holds the first git config
// of a repository in a Git shim (shimGate). A second read of the same
// repository starts while the first one runs. Both share the one Git child
// (commandMemo), so the shim sees one config call, and both reads get the same
// config.
func TestRepoGitConfigRunsOnceForConcurrentFirstCalls(t *testing.T) {
	requireGit(t)
	repo := initGitRepoNoRemote(t, "a.go", "package main\n")
	state := t.TempDir()
	installGitShim(t, `if [ "$subcommand" = config ]; then
  echo config >> "$SEEK_TEST_STATE/log"
  if mkdir "$SEEK_TEST_STATE/started" 2>/dev/null; then
    read -r line < "$SEEK_TEST_STATE/go"
  fi
fi
exec "$SEEK_TEST_REAL_GIT" "$@"
`)
	t.Setenv("SEEK_TEST_STATE", state)
	release := shimGate(t, filepath.Join(state, "go"))
	type read struct {
		config repoGitConfig
		err    error
	}
	reads := make(chan read, 2)
	readConfig := func() {
		config, err := readRepoGitConfig(t.Context(), repo)
		reads <- read{config: config, err: err}
	}
	go readConfig()
	waitForFile(t, filepath.Join(state, "started"))
	// The gate opens when the second read starts. The first one still needs
	// its Git child, so in practice the second one joins its run. A later
	// second read gets the stored value, which is also one run of Git.
	started := make(chan struct{})
	go func() {
		close(started)
		readConfig()
	}()
	<-started
	release()
	first, second := <-reads, <-reads
	if first.err != nil || second.err != nil {
		t.Fatalf("reads failed: %v, %v", first.err, second.err)
	}
	if !slices.Equal(first.config.filterDrivers, second.config.filterDrivers) ||
		first.config.partialClone != second.config.partialClone {
		t.Fatalf("configs differ: %+v and %+v", first.config, second.config)
	}
	logged, err := os.ReadFile(filepath.Join(state, "log"))
	if err != nil {
		t.Fatal(err)
	}
	if calls := strings.Count(string(logged), "config\n"); calls != 1 {
		t.Fatalf("git config ran %d times for two concurrent first reads, want 1", calls)
	}
}
