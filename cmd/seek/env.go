package main

import "fmt"

// Environment variables that Seek reads. A path is not trimmed; any other
// value is trimmed. A value that does not parse stops the command with
// envError. SEEK_GC_INTERVAL is the exception: the GC runs after the search and
// must never fail it, so a bad value takes the default.
//
// SEEK_CACHE_DIR is read on each call (seekUserCacheRoot), so a test can set
// it, and a relative value becomes absolute. CTAGS_COMMAND stays a process
// setting: Zoekt's builder reads it too (index.Builder), so checkCtags sets it
// to the "ctags" fallback that it finds. SEEK_PROVIDER pins the semantic
// provider, so a bug report can name one provider; an empty value, or "auto",
// keeps the automatic choice. A name that this build cannot use stops a
// search. It does not stop seek gc or a --lexical-only search: they do not
// load the model and do not read it.
const (
	envCacheDir     = "SEEK_CACHE_DIR"
	envCacheBudget  = "SEEK_CACHE_BUDGET"
	envGCInterval   = "SEEK_GC_INTERVAL"
	envProvider     = "SEEK_PROVIDER"
	envCtagsCommand = "CTAGS_COMMAND"
)

// envError is the error of a variable whose value does not parse.
func envError(name, value string, err error) error {
	return fmt.Errorf("%s=%q: %w", name, value, err)
}
