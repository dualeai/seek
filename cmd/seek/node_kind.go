package main

import "context"

// nodeKind is the behavior of one node kind: *gitNode or *folderNode. The
// node's kind field (corpusKind) is the data tag for display, the corpus ID
// and dedup.
type nodeKind interface {
	// prepare makes the node's index current and returns what its read
	// needs. After a failed build or during a peer's build, it keeps the
	// last complete index (corpusStale).
	prepare(ctx context.Context, plan node, execution searchExecution) (openedNode, error)
	// estimate gives the cache bytes of the node's next generation and
	// whether the search can rebuild it (cache_budget.go). A node that does
	// not rebuild gives 0 bytes: the caller counts its ledger size. It calls
	// rebuilding as soon as it knows that the node rebuilds, before it counts
	// the bytes. Without probe it can report a rebuild that the probe pass
	// rules out.
	estimate(ctx context.Context, plan node, q *budgetQuery, probe bool, rebuilding func()) (bytes int64, rebuild bool, err error)
}

// gitNode is the kind of a Git work tree.
type gitNode struct{ paths gitPaths }

// folderNode is the kind of a plain folder or a single file.
type folderNode struct{}

// prepare refreshes the Git index from one git status capture.
func (g *gitNode) prepare(ctx context.Context, plan node, execution searchExecution) (openedNode, error) {
	state, err := gitNodeState(ctx, plan, g.paths)
	if err != nil {
		return openedNode{}, newCorpusError(corpusKindGit, g.paths.RepoDir, plan.indexDir, err)
	}
	// One combined whole-repo index serves both scoped and unscoped
	// searches; the scope applies at search time.
	indexState, err := g.refreshState(ctx, plan, state, execution)
	if err != nil {
		return openedNode{}, err
	}
	return openedNode{
		plan:       plan,
		indexState: indexState,
		// The capture's dirty files, also for a stale index. The committed
		// copy of a file that is dirty now is old text, so it stays hidden.
		dirty: dirtyFileSetFromState(state),
		// The hash runs at read time: it stats the dirty files again, so a
		// read sees an edit of a dirty file.
		version: func() (string, string, bool) {
			hash := gitCorpusStateHash(g.paths, state)
			if state.HeadSHA == gitNoHead {
				// A node with no commit has no base; its overlay holds
				// every file.
				return hash, "", true
			}
			return hash, state.HeadSHA, true
		},
	}, nil
}

// prepare builds the folder's index. A folder whose update fails while shards
// exist serves them with a warning.
func (*folderNode) prepare(ctx context.Context, plan node, execution searchExecution) (openedNode, error) {
	demand := &semanticDemand{plan: plan, query: execution.query, operands: execution.operands}
	indexState, err := ensureFolderCorpusFreshWithExecution(ctx, plan, execution, demand)
	if err != nil {
		if !plan.servesStale(err) {
			return openedNode{}, err
		}
		indexState = corpusStale
	}
	captured := plan.folder
	// After a tree change, the shared capture is stale, and this prepare
	// walked the folder again. The index's state file then holds the state
	// that it built or checked. Without this state, a node read again after a
	// save during its build would get no vector hit.
	built := ""
	if indexState != corpusStale {
		built = readStateFile(plan.cacheDir)
	}
	return openedNode{
		plan:       plan,
		indexState: indexState,
		warm:       demand.warm,
		// The walk state and the model path base give the semantic source
		// (folderSemanticSource). The read checks the state under the lock
		// (readStateFile in readNodeEvidence).
		version: func() (string, string, bool) {
			if walk, ok := captured.current(); ok {
				return walk.stateHash, plan.folderSemanticSource(walk.stateHash), true
			}
			return built, plan.folderSemanticSource(built), built != ""
		},
	}, nil
}
