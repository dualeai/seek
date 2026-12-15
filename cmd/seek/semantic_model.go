package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
)

const (
	// These values are the static ONNX input and output shapes. They are model
	// format values, not worker or host resource targets.
	semanticModelBatchRows      = 128
	semanticEmbeddingDimensions = 48
)

// semanticQueryEmbedding holds the token vectors of one query model call: one
// or more 128-token query windows, row after row. So a long query keeps every
// token, in up to semanticModelBatchRows - 1 windows, because the last row of
// the call holds the empty document. The token vectors drive both the fine
// scan and the LateOn MaxSim.
type semanticQueryEmbedding struct {
	tokens    []float32
	scoreMask []bool
	// emptyScore is the raw MaxSim score of the query against a document with
	// no text: the document prefix and the separator only. Every document row
	// starts with this prefix and ends with this separator. So the value is
	// about the part of a score that the query gets from any document,
	// whatever its text.
	emptyScore float32
}

// validSemanticQuery reports a query with whole windows and a vector per mask
// slot.
func validSemanticQuery(query *semanticQueryEmbedding) bool {
	return query != nil && len(query.scoreMask) > 0 && len(query.scoreMask)%lateOnSequenceLength == 0 &&
		len(query.tokens) == len(query.scoreMask)*semanticEmbeddingDimensions
}

// semanticModel is the command-wide LateOn model used by indexing, retrieval,
// and final scoring. Implementations must permit concurrent method calls while
// the command is active. The production implementation shares one inference
// session, plus a CPU session for the index build when the first one is sized
// for one call. Zoekt and NumKong stay outside this boundary.
type semanticModel interface {
	EmbedSemanticUnits(context.Context, []semanticUnit) ([]semanticUnitEmbedding, error)
	PrepareSemanticQuery(context.Context, string) (*semanticQueryEmbedding, error)
	ScoresWithSemanticQuery(context.Context, *semanticQueryEmbedding, []rerankDocument) ([]float32, error)
	// SemanticCallCPUs returns the estimated CPU reservation for one
	// inference call. Zero bypasses the shared CPU gate; it does not mean zero
	// physical CPU use. The call can initialize the provider. A later model
	// call reports any initialization error.
	SemanticCallCPUs(context.Context) int
	Close() error
}

type semanticModelFactory func(context.Context) (semanticModel, error)

// semanticModelCallLimit gives the number of model calls that can run at the
// same time: cpuLimit divided by the CPUs of one call, rounded up. An
// accelerated call (callCPUs 0) reserves no CPU in the shared gate, so the
// limit keeps such calls within the effective CPU count. The live memory and
// throughput controller can select a lower limit.
func semanticModelCallLimit(cpuLimit, callCPUs int) int {
	cpuLimit = max(1, cpuLimit)
	callCPUs = max(1, callCPUs)
	return max(1, (cpuLimit+callCPUs-1)/callCPUs)
}

// semanticModelFuture owns the model of one command. Index build, semantic
// query, and final reranking borrow the same model. searchGraph makes the
// future only when the model stages run, always with a factory, and the model
// stages are its only users. So no method accepts a nil future or factory.
// The model and the query build with the command's context (lazy), so a
// canceled node cannot become the model error of the command.
type semanticModelFuture struct {
	factory semanticModelFactory
	// instance is the model; a field cannot share the name of the model
	// method.
	instance  *lazy[semanticModel]
	query     *lazy[semanticQueryResult]
	queryText atomic.Pointer[string]

	faultOnce sync.Once
}

// errSemanticModelClosed is the error of every model or query request of a
// future after its Close.
var errSemanticModelClosed = errors.New("the semantic model of the command is closed")

// recordFault records the first provider fault of the command's model and
// ignores later ones. One bad query fails the vector build, the scans, and the
// ranking on the same output. Each record counts toward a demotion of the
// provider, so one command records one fault. An error that is not a provider
// fault records nothing, so a later provider fault is still recorded. A search
// on a built index is the common path. Without this record there, a wrong
// provider would drop every search to text ranking and never record itself.
func (future *semanticModelFuture) recordFault(err error) {
	if !errors.Is(err, errDegenerateSemanticVector) {
		return
	}
	future.faultOnce.Do(func() { rejectLateOnAcceleratedProvider(err.Error()) })
}

// newSemanticModelFuture makes the future of the command whose context is
// owner.
func newSemanticModelFuture(owner context.Context, factory semanticModelFactory) *semanticModelFuture {
	return &semanticModelFuture{
		factory:  factory,
		instance: newLazy[semanticModel](owner, errSemanticModelClosed),
		query:    newLazy[semanticQueryResult](owner, errSemanticModelClosed),
	}
}

type semanticQueryResult struct {
	model semanticModel
	query *semanticQueryEmbedding
}

// start begins the model build.
func (future *semanticModelFuture) start() { future.instance.start(future.factory) }

func (future *semanticModelFuture) model(ctx context.Context) (semanticModel, error) {
	return future.instance.get(ctx, future.factory)
}

// queryBuild gives the build of the prepared query: it waits for the model and
// prepares query with it.
func (future *semanticModelFuture) queryBuild(query string) func(context.Context) (semanticQueryResult, error) {
	return func(owner context.Context) (semanticQueryResult, error) {
		model, err := future.instance.get(owner, future.factory)
		if err != nil {
			return semanticQueryResult{}, err
		}
		prepared, err := model.PrepareSemanticQuery(owner, query)
		return semanticQueryResult{model: model, query: prepared}, err
	}
}

// startQuery begins the build of the prepared query. The future prepares one
// query text: the first text wins, and a call with another text starts
// nothing. Close waits for a started query even when index preparation
// returns before the query build starts.
func (future *semanticModelFuture) startQuery(query string) {
	if query == "" {
		return
	}
	future.queryText.CompareAndSwap(nil, &query)
	if *future.queryText.Load() != query {
		return
	}
	future.query.start(future.queryBuild(query))
}

// prepareQuery waits for the model and the prepared query of the command. The
// future prepares one query text only: a call with another text, or with no
// text, gets errRerankUnavailable.
func (future *semanticModelFuture) prepareQuery(
	ctx context.Context,
	query string,
) (semanticModel, *semanticQueryEmbedding, error) {
	if query == "" {
		return nil, nil, errRerankUnavailable
	}
	future.startQuery(query)
	if text := future.queryText.Load(); text == nil || *text != query {
		return nil, nil, errRerankUnavailable
	}
	result, err := future.query.get(ctx, future.queryBuild(query))
	return result.model, result.query, err
}

// Close waits for a started query, then closes the model. A request after
// Close gets errSemanticModelClosed.
func (future *semanticModelFuture) Close() error {
	_ = future.query.close(nil)
	return future.instance.close(func(model semanticModel) error { return model.Close() })
}

type searchExecution struct {
	// policy is the search policy of the command. The Git build reads it: a
	// semanticSearch command drops the joined descriptor before a family
	// changes (decideGitBuild).
	policy searchPolicy
	// model is the command's model. It is set only when the model stages run:
	// for a query that the semanticSearch policy plans with model text. Then
	// every node builds and binds the vectors that its read scans before its
	// read. For a folder, these are the vectors of the files that the query's
	// filters can select (semanticDemand). A Git node with no commit has no
	// base to build; the overlay adds its files.
	model     *semanticModelFuture
	resources searchResources
	// opened records the nodes that the command opened (openNode), for the
	// not-indexed check. Nil records nothing.
	opened *openedNodes
	// operands give the display paths that headers and file: filters read.
	// With no operand, file: filters read node-relative paths and headers
	// show absolute paths.
	operands displayOperands
	// query is the command's query plan, the plan that every read gets. A
	// folder build reads its filters, so it embeds only the files that the
	// read can select (semanticDemand). A plan with no filters needs every
	// file.
	query queryPlan
}

// buildsVectors reports whether a node with the commit head builds and binds a
// vector generation. It does when the model stages run and head is not
// gitNoHead. A folder node passes an empty head.
func (e searchExecution) buildsVectors(head string) bool {
	return e.model != nil && head != gitNoHead
}

// buildsOverlay reports whether a Git node with dirty files builds and binds
// the overlay of their work-tree bytes. Then every file of the node is in
// vector retrieval, committed or not, with or without a commit.
func (e searchExecution) buildsOverlay(dirty bool) bool {
	return e.model != nil && dirty
}

// semanticDegraded handles the error of a vector step that keeps the node's
// text results. It returns false when ctx has ended, and the caller then
// returns an error. Else it writes one debug line (message, root, provider,
// error) and passes err to recordFault, which records the first provider fault
// of the command. A step of no one node (the model stages) passes an empty
// root, and the line has no root.
func (e searchExecution) semanticDegraded(ctx context.Context, root, message string, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	attrs := []any{"provider", semanticProviderName(), "error", err}
	if root != "" {
		attrs = append([]any{"root", root}, attrs...)
	}
	slog.Debug(message, attrs...)
	e.model.recordFault(err)
	return true
}
