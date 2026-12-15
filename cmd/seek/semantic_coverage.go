package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"
	"github.com/sourcegraph/zoekt/query"
)

// semanticDemand is the vector work that one search needs on one folder node. A
// folder search embedded every file of the folder before it answered. A search
// of content:X file:Y in a folder of 247 files (79.7 MiB) embedded all 247
// files. No file matched file:Y, and the search ran 8 minutes 48 seconds on a
// loaded host. Now a folder embeds only the files that the read can select
// (nodeRowSelection), and a later search adds the files that it needs. A folder
// node has no scope (planGitCorpus sets one for a Git node only), so the
// query's filters alone bound the rows. A demand lives for one preparation
// (folderNode.prepare) or one cache estimate (partialGenerationMisses).
type semanticDemand struct {
	plan     node
	query    queryPlan
	operands displayOperands
	// covered is coveredFiles of the generation of coveredSource whose
	// manifest records the rows.bin stamp coveredRows. So the checks of one
	// preparation decode rows.bin once for each version of the file.
	coveredSource string
	coveredRows   fileStamp
	covered       map[string]struct{}
	// warm is the read that a check found covered (ready).
	warm *warmNodeRead
}

// warmNodeRead is the read of a folder node that its preparation opened to
// check the vectors (semanticDemand.ready) and found covered. The node read
// takes it over. So one read lock, one shard load, one selection, and one open
// of the generation serve the check and the read. The preparation returns at
// once after the check, with no build, slot, or publish wait. It leaves a warm
// read only with corpusSearchable and no error. While the read lock is held, no
// publish, bind, or vector removal can change the family, the state, the
// descriptor, or the generation. Each one takes the node's corpus lock
// exclusive. The goroutine of openNode opens and closes it.
type warmNodeRead struct {
	read       *nodeRead
	qp         queryPlan           // after nodeHeaderQuery
	selected   map[string]struct{} // nodeRowSelection of qp
	generation *semanticGeneration // nil when no generation is bound
}

// close releases what the node read did not take over: the generation, the
// shards, and the read lock. It is safe on nil and a second time.
func (w *warmNodeRead) close() {
	if w == nil {
		return
	}
	_ = w.generation.Close()
	w.read.close()
}

// bounded reports whether the query's filters bound the rows that the read
// scans.
func (d *semanticDemand) bounded() bool {
	return d.query.model != nil && len(d.query.model.filters) > 0
}

// ready reports whether the vectors bound to state hold every row that the
// read scans. A full generation holds every selection, and the check reads no
// shard. Else the check runs the read's selection and opens the generation
// under the shared read lock. So two searches whose files are covered never
// wait for each other, for a build slot, or for the build lock. On a hit it
// keeps that read for the node read (warm); the read checks the binding again
// under the same hold. Only a proven miss is a miss. On an error ready
// reports true, and the read meets the same error and takes its repair,
// retry, or "Vectors unavailable" path. A miss would wait for the build lock
// and embed files before the read could repair a damaged shard.
func (d *semanticDemand) ready(ctx context.Context, state string) bool {
	source := d.plan.folderSemanticSource(state)
	manifest, bound := d.plan.joinedGenerations(state, source, "")
	switch {
	case bound && !manifest.Partial:
		return true
	case !d.bounded():
		return false // a partial or missing generation does not hold every file
	}
	read, readCtx, err := openNodeRead(ctx, d.plan, nil)
	if err != nil {
		return true
	}
	qp, selected, err := d.selection(readCtx, read, state)
	if err != nil {
		read.close()
		return true
	}
	var generation *semanticGeneration
	covered := map[string]struct{}{} // no bound generation holds no file
	if bound {
		cached := d.coveredSource == source && d.coveredRows == manifest.RowsCheck
		if cached {
			covered = d.covered
		}
		// A hit needs the open generation for the read. A miss on the set of
		// an earlier check of the same rows.bin needs no open.
		if !cached || covers(covered, selected) {
			if generation, err = openSemanticGeneration(semanticGenerationDir(d.plan.indexDir, source), source); err != nil {
				read.close()
				return true
			}
			covered = generation.coveredFiles()
			d.coveredSource, d.coveredRows, d.covered = source, manifest.RowsCheck, covered
		}
	}
	if !covers(covered, selected) {
		_ = generation.Close()
		read.close()
		return false
	}
	d.warm = &warmNodeRead{read: read, qp: qp, selected: selected, generation: generation}
	return true
}

// selection gives the read's file: rewrite (nodeHeaderQuery) and selection
// (nodeRowSelection) on the family that read loads, which must hold state.
func (d *semanticDemand) selection(ctx context.Context, read *nodeRead, state string) (queryPlan, map[string]struct{}, error) {
	if published := readStateFile(d.plan.cacheDir); published != state {
		return queryPlan{}, nil, fmt.Errorf("the published family holds state %q, not %q", published, state)
	}
	qp, err := nodeHeaderQuery(ctx, read, d.query, d.operands)
	if err != nil {
		return queryPlan{}, nil, err
	}
	selected, err := nodeRowSelection(ctx, read, qp)
	return qp, selected, err
}

// publishedSelection is the read's selection under a read lock of its own. A
// build calls it under the build lock: build, then read, is the lock order.
func (d *semanticDemand) publishedSelection(ctx context.Context, state string) (map[string]struct{}, error) {
	read, readCtx, err := openNodeRead(ctx, d.plan, nil)
	if err != nil {
		return nil, err
	}
	defer read.close()
	_, selected, err := d.selection(readCtx, read, state)
	return selected, err
}

// stateCoverage reports whether a valid generation of state exists, and the
// files that it holds (coveredFiles: nil for every file, empty for none). A
// build holds the build lock, so no other writer changes the generations. The
// cache estimate reads it with no lock, and a failed read is no coverage.
func (d *semanticDemand) stateCoverage(state string) (present bool, covered map[string]struct{}) {
	source := d.plan.folderSemanticSource(state)
	dir := semanticGenerationDir(d.plan.indexDir, source)
	manifest, err := readSemanticManifest(dir, source)
	switch {
	case err != nil:
		return false, map[string]struct{}{}
	case manifest.Partial && d.coveredSource == source && d.coveredRows == manifest.RowsCheck:
		return true, d.covered
	}
	generation, err := openSemanticGeneration(dir, source)
	if err != nil {
		return false, map[string]struct{}{}
	}
	defer func() { _ = generation.Close() }()
	return true, generation.coveredFiles()
}

// vectorFiles gives the walk candidates whose vectors a folder build of state
// embeds, in walk order, and whether they make a partial generation. keep holds
// the files of the generation of state (coveredFiles; empty with none). The
// caller runs no vector build when a generation of every file exists, so keep
// is never nil here. current reports that the published text family holds
// state. Then the read's own selection gives the files; else a name superset of
// it does (supersetSelection), here, beside the text build. Walk order keeps
// the rows of the selected files in the order of a full generation, so a score
// tie picks the same row (compareSemanticHits). nil means that no file is due:
// keep holds the selection already, or the selection on a current family
// failed. Then the read meets that error and repairs the family with no embed.
// A failed superset embeds every file: a full build is always correct. The name
// shard reads no index file, so its error is never damage.
func (d *semanticDemand) vectorFiles(ctx context.Context, state string, current bool, keep map[string]struct{}, candidates []folderCandidate) (files []folderCandidate, partial bool) {
	if !d.bounded() {
		return candidates, false
	}
	var need map[string]struct{}
	all := false
	var err error
	if current {
		need, err = d.publishedSelection(ctx, state)
	} else {
		need, all, err = d.supersetSelection(ctx, candidates)
	}
	switch {
	case err != nil && current:
		slog.Debug("Built no vectors: the row selection failed", "root", d.plan.displayRoot, "error", err)
		return nil, false
	case err != nil:
		slog.Debug("Building the vectors of every file: the name check failed", "root", d.plan.displayRoot, "error", err)
		return candidates, false
	case all:
		return candidates, false
	}
	grows := false
	for _, candidate := range candidates {
		_, needed := need[candidate.name]
		_, kept := keep[candidate.name]
		if needed || kept {
			files = append(files, candidate)
		}
		grows = grows || needed && !kept
	}
	switch {
	case !grows:
		return nil, false
	case len(files) == len(candidates):
		return candidates, false
	}
	return files, true
}

// coveredFiles gives the files whose rows generation holds. That is nil when it
// holds every file of its source (not partial). Else it is the paths of its
// rows and its NoRowFiles. A nil generation holds no file.
func (generation *semanticGeneration) coveredFiles() map[string]struct{} {
	if generation == nil {
		return map[string]struct{}{}
	}
	if !generation.manifest.Partial {
		return nil
	}
	files := make(map[string]struct{}, len(generation.manifest.NoRowFiles))
	for _, name := range generation.manifest.NoRowFiles {
		files[name] = struct{}{}
	}
	for at := range generation.rows {
		if at == 0 || generation.rows[at].path != generation.rows[at-1].path {
			files[generation.rows[at].path] = struct{}{}
		}
	}
	return files
}

// covers reports whether covered (coveredFiles; nil: every file) holds each
// file of selected (nil: every file). So an empty selection is covered also
// with no generation, and a partial generation never covers every file.
func covers(covered, selected map[string]struct{}) bool {
	if covered == nil {
		return true
	}
	if selected == nil {
		return false
	}
	for name := range selected {
		if _, ok := covered[name]; !ok {
			return false
		}
	}
	return true
}

// semanticNamesWithoutRows gives the names, in order, that no row holds. The
// rows of a folder build come in the order of its names (the in-order folder
// stream), so one pass finds them. In any other order a name with rows can
// land in the result too, which only adds a covered file. nil names give nil.
func semanticNamesWithoutRows(names []string, rows []semanticUnit) []string {
	var none []string
	at := 0
	for _, name := range names {
		if at < len(rows) && rows[at].path == name {
			for at < len(rows) && rows[at].path == name {
				at++
			}
			continue
		}
		none = append(none, name)
	}
	return none
}

// supersetSelection gives the names of the walk candidates that the read can
// select on the family of this state, before that family exists. Each filter
// becomes a filter of names (semanticNameSuperset), and its file: atoms get the
// read's header rewrite (headerAtomSets). Zoekt then evaluates them on a shard
// that holds one empty document per name. all reports every name; then no
// shard is built.
func (d *semanticDemand) supersetSelection(ctx context.Context, candidates []folderCandidate) (selected map[string]struct{}, all bool, err error) {
	var filters []query.Q
	for _, filter := range d.query.model.filters {
		mapped := query.Simplify(semanticNameSuperset(filter, true))
		if always, ok := mapped.(*query.Const); !ok || !always.Value {
			filters = append(filters, mapped)
		}
	}
	if len(filters) == 0 {
		return nil, true, nil
	}
	names := make([]string, len(candidates))
	for index, candidate := range candidates {
		names[index] = candidate.name
	}
	qp := queryPlan{halves: d.query.halves, strict: &query.Const{Value: true},
		model: &rerankQueryPlan{relaxedQ: &query.Const{Value: true}, filters: filters}}
	if headerRewriteNeeded(d.plan, qp, d.operands) {
		qp = rewriteFileNameAtoms(qp, headerAtomSets(d.plan, d.operands, names))
	}
	searcher, err := nameShard(names)
	if err != nil {
		return nil, false, err
	}
	defer searcher.Close()
	opts := searchOpts
	opts.NumContextLines = 0
	result, err := zoektSearch(ctx, searcher, rowSelectionQuery(qp.model.filters), &opts)
	if err != nil {
		return nil, false, err
	}
	selected = make(map[string]struct{}, len(result.Files))
	for _, file := range result.Files {
		selected[file.FileName] = struct{}{}
	}
	return selected, false, nil
}

// semanticNameSuperset maps q to a query of file names that selects every file
// that q selects. A file-name atom and a file-name set stay. Every other atom
// (content:, sym:, lang:, repo:, branch:) reads more than the name. It becomes
// true where an even count of negations holds it, and false where an odd count
// does. So the map can only add files: -content:x selects every name. lang: is
// in that list because a language comes from the content as well as the name.
func semanticNameSuperset(q query.Q, positive bool) query.Q {
	mapChildren := func(children []query.Q) []query.Q {
		mapped := make([]query.Q, len(children))
		for index, child := range children {
			mapped[index] = semanticNameSuperset(child, positive)
		}
		return mapped
	}
	switch typed := q.(type) {
	case *query.And:
		return query.NewAnd(mapChildren(typed.Children)...)
	case *query.Or:
		return query.NewOr(mapChildren(typed.Children)...)
	case *query.Not:
		return &query.Not{Child: semanticNameSuperset(typed.Child, !positive)}
	case *query.Const, *query.FileNameSet:
		return q
	}
	if fileNameAtom(q) {
		return q
	}
	return &query.Const{Value: positive}
}

// nameShard builds a Zoekt shard in memory with one empty document for each
// name. So Zoekt evaluates file-name atoms on the names with its own rules.
//
// Each document gets the default category. Without a category, Add runs the
// go-enry regular expressions on each name to find one. On a Kubernetes folder
// of 31,245 files, a warm filtered search took 1.523 to 1.549 s with that step.
// Without it, the search took 0.583 to 0.600 s. The category changes only the
// rank, and the selection reads only the names of the matches.
func nameShard(names []string) (zoekt.Searcher, error) {
	builder, err := index.NewShardBuilder(nil)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if err := builder.Add(index.Document{Name: name, Category: index.FileCategoryDefault}); err != nil {
			return nil, err
		}
	}
	var shard bytes.Buffer
	if err := builder.Write(&shard); err != nil {
		return nil, err
	}
	if shard.Len() > math.MaxUint32 {
		return nil, fmt.Errorf("the name shard has %d bytes, more than the shard format holds", shard.Len())
	}
	return zoektOpen(&memoryIndexFile{data: shard.Bytes()})
}

// memoryIndexFile is a Zoekt shard in memory (index.IndexFile). Its read
// error does not say "out of bounds: ", the text of shard damage
// (shardCallError).
type memoryIndexFile struct{ data []byte }

func (f *memoryIndexFile) Read(off, size uint32) ([]byte, error) {
	if end := uint64(off) + uint64(size); end > uint64(len(f.data)) {
		return nil, fmt.Errorf("read to byte %d of a name shard of %d bytes", end, len(f.data))
	}
	return f.data[off : off+size], nil
}

func (f *memoryIndexFile) Size() (uint32, error) { return uint32(len(f.data)), nil }
func (f *memoryIndexFile) Close()                {}
func (f *memoryIndexFile) Name() string          { return "walk names" }
