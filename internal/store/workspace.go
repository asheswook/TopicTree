package store

import (
	"context"

	"github.com/asheswook/topictree/internal/tree"
)

// Workspace is one workspace of a knowledge tree store: the handle returned
// by (*sqlite.Store).Workspace and (*postgres.Store).Workspace, which differ
// in locking, time arithmetic, vector encoding and queue SQL. Every method
// reads or writes only that workspace. Package storetest is the contract
// both implementations pass.
//
// Domain failures are this package's sentinels; ids and vectors that
// upstream's request schemas would reject fail with tree.ErrSchema. When ctx
// ends, the error satisfies errors.Is(err, ctx.Err()).
//
//nolint:interfacebloat // the one shared interface of two real backends
type Workspace interface {
	// The tree.
	ReadSnapshot(ctx context.Context) (tree.Snapshot, error)
	TreeVersion(ctx context.Context) (string, error)
	ApplyOps(ctx context.Context, req tree.ApplyRequest) (tree.ApplyResult, error)
	Forget(ctx context.Context, ids []string) (ForgetResult, error)

	// Messages and exchanges. PutMessage, like Enqueue and EnqueueBackfill
	// below, keeps upstream store.ts's surface; this product stores
	// messages with PutExchange and RecordTurn/CompleteTurn and uses those
	// three to seed tests.
	PutMessage(ctx context.Context, m Message) error
	PutExchange(ctx context.Context, x NewExchange) (StoredExchange, error)
	ReadSources(ctx context.Context, ids []string) ([]tree.ExchangeSource, error)

	// Agent turns.
	RecordTurn(ctx context.Context, t AgentTurn) (PendingTurn, error)
	CompleteTurn(ctx context.Context, k TurnKey, reply string) (CompletedTurn, error)

	// The growth queue.
	Enqueue(ctx context.Context, userMessage string) (EnqueueResult, error)
	EnqueueBackfill(ctx context.Context) (int, error)
	ClaimNext(ctx context.Context) (QueueItem, bool, error)
	Finish(ctx context.Context, item QueueItem) error
	Fail(ctx context.Context, item QueueItem, message string) (FailResult, error)
	Release(ctx context.Context, item QueueItem) error
	RequeueParked(ctx context.Context) (int, error)
	QueueStatus(ctx context.Context) (QueueStatus, error)

	// Node embeddings.
	SetEmbeddings(ctx context.Context, items []NodeVector) (stored, stale []string, err error)
	ReadVectors(ctx context.Context, ids []string) ([]StoredVector, error)
	DenseSearch(ctx context.Context, vector []float64, limit int) ([]tree.SearchHit, error)

	// The growth memo.
	ReadMemo(ctx context.Context) (map[string]int, error)
	SaveMemo(ctx context.Context, memo map[string]int) error
}
