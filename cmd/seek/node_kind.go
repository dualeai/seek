package main

import (
	"context"
	"log/slog"
)

// preparingNodeLine is the debug line that each prepare of a node kind writes
// first. A command prepares a node once, and once more after a repair or a
// tree change. So the count of these lines shows a duplicate preparation.
const preparingNodeLine = "Preparing the node"

// nodeKind is the behavior of one node kind: *gitNode or *folderNode. The
// node's kind field (corpusKind) is the data tag for display, the corpus ID
// and dedup.
type nodeKind interface {
	// prepare makes the node's index current and returns what its read
	// needs. After a failed build or during a peer's build, it keeps the
	// last complete index (corpusStale). It writes preparingNodeLine first.
	prepare(ctx context.Context, plan node, execution searchExecution) (openedNode, error)
	// estimate gives the cache bytes of the node's next generation and
	// whether the search rebuilds it (cache_budget.go).
	estimate(ctx context.Context, plan node, q *budgetQuery, probe bool) (bytes int64, rebuild bool, err error)
}

// gitNode is the kind of a Git work tree.
type gitNode struct{ paths gitPaths }

// folderNode is the kind of a plain folder or a single file.
type folderNode struct{}

// prepare refreshes the Git index from one git status capture.
func (g *gitNode) prepare(ctx context.Context, plan node, execution searchExecution) (openedNode, error) {
	slog.Debug(preparingNodeLine, "root", plan.displayRoot)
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
	slog.Debug(preparingNodeLine, "root", plan.displayRoot)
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
