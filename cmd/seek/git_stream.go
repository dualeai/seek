package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os/exec"
)

// gitStream is one Git child whose output Seek reads as a stream. It owns the
// child, its pipes, and its bounded stderr. op names the stream in every error
// message ("git ls-tree").
type gitStream struct {
	ctx    context.Context
	op     string
	cmd    *exec.Cmd
	stdin  io.WriteCloser // nil when the child reads no input
	out    *bufio.Reader
	stderr boundedGitStderr
	done   bool
}

// startGitStream starts git with args in repoDir (newGitCommand). input
// opens stdin. A failed start closes what it opened. Errors: "open <op>
// stdin|stdout: …", and gitCommandError(ctx, "start <op>", …).
func startGitStream(ctx context.Context, repoDir, op string, input bool, args ...string) (*gitStream, error) {
	s := &gitStream{ctx: ctx, op: op, cmd: newGitCommand(ctx, repoDir, args...)}
	if input {
		stdin, err := s.cmd.StdinPipe()
		if err != nil {
			return nil, fmt.Errorf("open %s stdin: %w", op, err)
		}
		s.stdin = stdin
	}
	stdout, err := s.cmd.StdoutPipe()
	if err != nil {
		_ = s.closeInput()
		return nil, fmt.Errorf("open %s stdout: %w", op, err)
	}
	s.out = bufio.NewReaderSize(stdout, 64*1024)
	s.cmd.Stderr = &s.stderr
	if err := s.cmd.Start(); err != nil {
		_ = s.closeInput()
		return nil, gitCommandError(ctx, "start "+op, err, &s.stderr)
	}
	return s, nil
}

// closeInput closes stdin when the child has one.
func (s *gitStream) closeInput() error {
	if s.stdin == nil {
		return nil
	}
	return s.stdin.Close()
}

// abort stops a stream that failed: it closes stdin, kills the child, and
// waits. These readers hold no Git lock, so a kill is safe; a cancel still
// sends SIGTERM through cmd.Cancel (gitCommand). A second call, or a call
// after finish, does nothing.
func (s *gitStream) abort() {
	if s.done {
		return
	}
	s.done = true
	_ = s.closeInput()
	_ = s.cmd.Process.Kill()
	_ = s.cmd.Wait()
}

// finish ends a stream that Seek read to its end: it closes stdin, checks
// that no output is left (readExactEOF), and waits. A Git exit error comes
// first ("<op>"), then "close <op> input: …", then
// nativeGitReadError(ctx, "finish <op> output", …). A second call does nothing.
func (s *gitStream) finish() error {
	if s.done {
		return nil
	}
	s.done = true
	closeErr := s.closeInput()
	eofErr := readExactEOF(s.out)
	if err := gitCommandError(s.ctx, s.op, s.cmd.Wait(), &s.stderr); err != nil {
		return err
	}
	if closeErr != nil {
		return fmt.Errorf("close %s input: %w", s.op, closeErr)
	}
	if eofErr != nil {
		return nativeGitReadError(s.ctx, "finish "+s.op+" output", eofErr)
	}
	return nil
}
