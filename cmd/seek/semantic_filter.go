package main

import (
	"context"
	"strings"
	"unicode/utf8"

	grafanaregexp "github.com/grafana/regexp"
	"github.com/sourcegraph/zoekt/query"
)

// semanticPathFilter matches one file: atom as Zoekt does. A case-insensitive
// substring of 3 runes or more holds the pattern in lowercase.
type semanticPathFilter struct {
	substring     string
	regexp        *grafanaregexp.Regexp
	caseSensitive bool
}

// newSemanticSubstringFilter builds the filter of a file: substring. Zoekt
// makes the pattern from the literal of a parsed regular expression, so it is
// valid UTF-8, and its quoted form always compiles.
func newSemanticSubstringFilter(node *query.Substring) semanticPathFilter {
	filter := semanticPathFilter{
		substring:     node.Pattern,
		caseSensitive: node.CaseSensitive,
	}
	if !node.CaseSensitive {
		if utf8.RuneCountInString(node.Pattern) < 3 {
			filter.regexp = grafanaregexp.MustCompile("(?i)" + grafanaregexp.QuoteMeta(node.Pattern))
		} else {
			filter.substring = strings.ToLower(node.Pattern)
		}
	}
	return filter
}

// newSemanticRegexpFilter builds the filter of a file: regular expression. It
// compiles the pattern that compileRegexpAtoms compiled when it parsed the
// query, so the compile cannot fail.
func newSemanticRegexpFilter(node *query.Regexp) semanticPathFilter {
	prefix := ""
	if !node.CaseSensitive {
		prefix = "(?i)"
	}
	return semanticPathFilter{regexp: grafanaregexp.MustCompile(prefix + node.RegexpString())}
}

// newSemanticPathFilter builds the filter of one file: atom. The caller gives
// only an atom that fileNameAtom accepts: a substring or a regular expression
// with FileName set and Content not set. The atom is an explicit file: atom of
// the parsed query. The strict query holds each of them, because
// query.ExpandFileContent leaves a file: atom as it is. The relaxed and filter
// queries hold no other file: atom (planRerankQuery).
func newSemanticPathFilter(atom query.Q) semanticPathFilter {
	if substring, ok := atom.(*query.Substring); ok {
		return newSemanticSubstringFilter(substring)
	}
	return newSemanticRegexpFilter(atom.(*query.Regexp))
}

// matches reports whether path matches the filter. A long case-insensitive
// substring uses Zoekt's fold: strings.ToLower maps each rune with
// unicode.ToLower and each invalid byte to U+FFFD, as Zoekt's toLower does.
// Both lowered strings are valid UTF-8, so a byte match starts on a rune.
func (filter semanticPathFilter) matches(path string) bool {
	switch {
	case filter.regexp != nil:
		return filter.regexp.MatchString(path)
	case filter.caseSensitive:
		return strings.Contains(path, filter.substring)
	default:
		return strings.Contains(strings.ToLower(path), filter.substring)
	}
}

// semanticSelectedRows gives the sorted rows of generation whose file keep
// selects. It calls keep once for each run of rows of one file, and checks ctx
// at each run and every 4,096 rows. all is true when keep is nil, or when keep
// selects every row of a generation that has rows. Then rows is nil, and the
// scorer reads every row with no list. The list starts only at the first file
// that keep drops, so a filter that keeps every row allocates nothing. The open
// of a generation checks that each row holds its index and a path
// (readSemanticRowsFrom), so this pass does not check them again.
func semanticSelectedRows(ctx context.Context, generation *semanticGeneration, keep func(path string) bool) (rows []uint64, all bool, err error) {
	if keep == nil {
		return nil, true, nil
	}
	dropped := false
	for at := 0; at < len(generation.rows); {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		end := at + 1
		for end < len(generation.rows) && generation.rows[end].path == generation.rows[at].path {
			if end&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
			}
			end++
		}
		switch {
		case keep(generation.rows[at].path):
			if dropped {
				for row := at; row < end; row++ {
					rows = append(rows, uint64(row))
				}
			}
		case !dropped:
			dropped = true
			rows = make([]uint64, at)
			for row := range rows {
				rows[row] = uint64(row)
			}
		}
		at = end
	}
	if !dropped {
		// A filter on a generation with no rows runs nothing.
		return nil, len(generation.rows) > 0, nil
	}
	return rows, false, nil
}

// searchSemanticRows scores the rows of generation that keep selects (nil keep:
// every row) with exact NumKong binary16 dot products. It gives the rows whose
// summed fine MaxSim reaches floor, best first. It scores every selected row,
// so it loses no row within the radius. Seek had an approximate graph (USearch)
// in front of this scan. On a Kubernetes checkout (1,347,164 rows),
// descriptions of 1 to 51 words walked 373 of the 379 graph shards to all of
// their rows. The 6 other shards gave all of their rows too, so the graph
// pruned no row. Its build took 37.4 to 39.9 % of the busy build CPU samples.
// The graph and its coarse vectors took 35 % of the vector disk. backend names
// the route for the debug record: "exact" scans every row, "filtered-exact" the
// selected rows in row order. rows counts the scanned rows. A selection with no
// row runs nothing and gives no backend.
func searchSemanticRows(ctx context.Context, generation *semanticGeneration, query *semanticQueryEmbedding, keep func(path string) bool, floor float32) (hits []semanticHit, backend string, rows int, err error) {
	selected, all, err := semanticSelectedRows(ctx, generation, keep)
	switch {
	case err != nil:
		return nil, "", 0, err
	case all:
		hits, err = exactSemanticSearch(ctx, generation.vectors, query, nil, floor)
		return hits, "exact", len(generation.vectors), err
	case len(selected) == 0:
		return nil, "", 0, nil
	}
	hits, err = exactSemanticSearch(ctx, generation.vectors, query, selected, floor)
	return hits, "filtered-exact", len(selected), err
}
