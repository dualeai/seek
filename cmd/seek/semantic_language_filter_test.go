package main

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

// languageFilterFixture writes files that only vectors find for a
// description. Each holds the word zqlangmark, which Zoekt finds as text, and
// no word of the description. A test model in accept mode makes every row a
// candidate and accepts it. So the vector results are the rows that the
// filters keep. The tree has two nodes:
//   - a Git node: committed Go, Python and an extensionless Python script, and
//     untracked Go and Python files in its dirty overlay;
//   - a folder node: Go and Python.
//
// It returns the tree root.
func languageFilterFixture(t *testing.T) string {
	t.Helper()
	f := newGraphFixture(t)
	repo := f.GitRepo("tree/repo", "committed.go", "package repo\n// zqlangmark committed go\n")
	writeFixtureFile(t, filepath.Join(repo, "committed.py"), "# zqlangmark committed python\n")
	// Zoekt finds the language of this file from its shebang line.
	writeFixtureFile(t, filepath.Join(repo, "script"),
		"#!/usr/bin/env python3\n# zqlangmark committed script\n")
	gitRunIn(t, repo, "add", ".")
	gitRunIn(t, repo, "commit", "-q", "-m", "languages")
	writeFixtureFile(t, filepath.Join(repo, "dirty.go"), "package repo\n// zqlangmark dirty go\n")
	writeFixtureFile(t, filepath.Join(repo, "dirty.py"), "# zqlangmark dirty python\n")
	writeFixtureFile(t, f.path("tree/loose/loose.go"), "package loose\n// zqlangmark folder go\n")
	writeFixtureFile(t, f.path("tree/loose/loose.py"), "# zqlangmark folder python\n")
	setTestUserCache(t)
	return f.path("tree")
}

// TestLanguageFilterKeepsTheVectorHitsOfThatLanguage runs descriptions whose
// words no file holds, so every result comes from vector search, with
// language filters. The oracle is the lexical-only search "zqlangmark
// <filter>", which runs no model. Every file holds zqlangmark, so its hits are
// the files that the filter keeps. The vector results must be exactly those
// files, in the Git node's committed rows, its dirty overlay, and the folder
// node.
// The filter also keeps the model from scoring a file of another language.
// The cases are lang:go, lang:python, lang:Python, -lang:go, and lang:go with
// file:loose. The first case runs again on the built vectors and must print
// the same output.
func TestLanguageFilterKeepsTheVectorHitsOfThatLanguage(t *testing.T) {
	requireTools(t)
	tree := languageFilterFixture(t)
	t.Chdir(t.TempDir())
	cases := []struct {
		filter string
		// want holds the file names that the filter keeps, from the fixture.
		want []string
	}{
		{"lang:go", []string{"committed.go", "dirty.go", "loose.go"}},
		{"lang:python", []string{"committed.py", "dirty.py", "loose.py", "script"}},
		{"lang:Python", []string{"committed.py", "dirty.py", "loose.py", "script"}},
		{"-lang:go", []string{"committed.py", "dirty.py", "loose.py", "script"}},
		{"lang:go file:loose", []string{"loose.go"}},
	}
	for index, test := range cases {
		t.Run(test.filter, func(t *testing.T) {
			lexical, err := seek(t, "--lexical-only", "zqlangmark "+test.filter, tree)
			if err != nil {
				t.Fatalf("text oracle: %v", err)
			}
			oracle := headerPaths(lexical)
			names := make([]string, len(oracle))
			for at, path := range oracle {
				names[at] = filepath.Base(path)
			}
			slices.Sort(names)
			want := slices.Clone(test.want)
			slices.Sort(want)
			if !slices.Equal(names, want) {
				t.Fatalf("text search with %s kept %v, want %v", test.filter, names, want)
			}

			query := "zqalpha zqbeta " + test.filter
			output, scorer, err := stubSearch(t, payloadAccept, query, tree)
			if err != nil {
				t.Fatalf("description: %v\n%s", err, output)
			}
			if got := headerPaths(output); !slices.Equal(got, oracle) {
				t.Fatalf("vector results %v, want the text oracle %v:\n%s", got, oracle, output)
			}
			for _, document := range scorer.documents() {
				if !slices.Contains(want, filepath.Base(document.Path)) {
					t.Fatalf("the model scored %s, which %s drops", document.Path, test.filter)
				}
			}
			if index == 0 {
				// The first description built the vectors: a warm search
				// prints the same.
				warm, _, err := stubSearch(t, payloadAccept, query, tree)
				if err != nil || warm != output {
					t.Fatalf("warm search differs (err=%v):\ncold:\n%s\nwarm:\n%s", err, output, warm)
				}
			}
		})
	}
}

// TestLanguageFilterWithNoFileOfThatLanguage gives a description a language
// that no file has. The test model accepts every row, so only the filter can
// keep the rows out. Vector search returns nothing, the model scores nothing,
// and the command reports no match.
func TestLanguageFilterWithNoFileOfThatLanguage(t *testing.T) {
	requireTools(t)
	tree := languageFilterFixture(t)
	t.Chdir(t.TempDir())
	output, scorer, err := stubSearch(t, payloadAccept, "zqalpha zqbeta lang:rust", tree)
	if !errors.Is(err, errNoMatch) || output != "" || scorer.scores.Load() != 0 {
		t.Fatalf("err=%v score calls=%d output:\n%s", err, scorer.scores.Load(), output)
	}
}
