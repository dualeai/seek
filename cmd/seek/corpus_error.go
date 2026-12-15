package main

import "fmt"

// corpusError gives a node failure the node's kind, root, and index folder.
type corpusError struct {
	kind     corpusKind
	root     string
	indexDir string
	cause    error
}

func (e *corpusError) Error() string {
	return fmt.Sprintf("%s corpus root=%q index=%q: %v", e.kind, e.root, e.indexDir, e.cause)
}

func (e *corpusError) Unwrap() error { return e.cause }

// newCorpusError wraps err with the node's kind, root, and index folder; a nil
// err stays nil.
func newCorpusError(kind corpusKind, root, indexDir string, err error) error {
	if err == nil {
		return nil
	}
	return &corpusError{kind: kind, root: root, indexDir: indexDir, cause: err}
}
