// Package storetest is the contract suite that every knowledge tree store
// (packages postgres and sqlite) must pass. Each store's tests call Run with
// a function that opens an empty store.
//
// The suite checks store behaviour against the pure tree package: after any
// batch, ReadSnapshot must equal tree.ApplyOps on the previous snapshot,
// reordered as upstream's readSnapshot orders rows (see Canonical).
package storetest

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// Store is the method set the suite exercises.
//
//nolint:interfacebloat // the contract under test is the whole store method set
type Store interface {
	PutMessage(ctx context.Context, workspace string, m store.Message) error
	ReadSnapshot(ctx context.Context, workspace string) (tree.Snapshot, error)
	TreeVersion(ctx context.Context, workspace string) (string, error)
	ReadSources(ctx context.Context, workspace string, ids []string) ([]tree.ExchangeSource, error)
	ApplyOps(ctx context.Context, workspace string, req tree.ApplyRequest) (tree.ApplyResult, error)
	SetEmbeddings(ctx context.Context, workspace string, items []store.NodeVector) (store.EmbedResult, error)
	ReadVectors(ctx context.Context, workspace string, ids []string) ([]store.StoredVector, error)
	DenseSearch(ctx context.Context, workspace string, vector []float64, limit int) ([]tree.SearchHit, error)
	Enqueue(ctx context.Context, workspace, userMessage string) (store.EnqueueResult, error)
	EnqueueBackfill(ctx context.Context, workspace string) (int, error)
	ClaimNext(ctx context.Context, workspace string) (store.QueueItem, bool, error)
	Finish(ctx context.Context, workspace, userMessage, claim string) error
	Fail(ctx context.Context, workspace, userMessage, claim, message string) (store.FailResult, error)
	Release(ctx context.Context, workspace, userMessage, claim string) error
	RequeueParked(ctx context.Context, workspace string) (int, error)
	QueueStatus(ctx context.Context, workspace string) (store.QueueStatus, error)
	Forget(ctx context.Context, workspace string, ids []string) (store.ForgetResult, error)
	PutExchange(ctx context.Context, workspace string, x tree.NewExchange) (store.StoredExchange, error)
	QueuedWorkspaces(ctx context.Context) ([]string, error)
	ReadMemo(ctx context.Context, workspace string) (map[string]int, error)
	SaveMemo(ctx context.Context, workspace string, memo map[string]int) error
	RecordTurn(ctx context.Context, workspace string, t tree.AgentTurn) (store.PendingTurn, error)
	CompleteTurn(ctx context.Context, workspace, agent, session, key, reply string) (store.CompletedTurn, error)
}

// OpRow is one knowledge_ops row.
type OpRow struct {
	Op            string
	UserMessageID *string
	Before, After json.RawMessage
}

// Backend is an open, empty store plus the raw database access the suite
// needs to observe and age rows. The store is closed by the test's cleanup.
type Backend struct {
	Store Store
	// Rewind makes d pass for the workspace's queue rows and agent turns: it
	// moves retry_at, claimed_until and the turns' created_at back by d.
	Rewind func(ctx context.Context, workspace string, d time.Duration) error
	// Ops returns the workspace's knowledge_ops rows in id order.
	Ops func(ctx context.Context, workspace string) ([]OpRow, error)
	// Exec runs one SQL statement written to be valid on both databases.
	Exec func(ctx context.Context, query string) error
	// Lock takes the lock that ApplyOps on workspace waits for and holds it
	// until unlock is called.
	Lock func(ctx context.Context, workspace string) (unlock func(), err error)
}

// Run runs the contract suite. open is called once per subtest.
func Run(t *testing.T, open func(t *testing.T) Backend) {
	tests := []struct {
		name string
		fn   func(t *testing.T, b Backend)
	}{
		{"ReadSources", testReadSources},
		{"ApplySuccess", testApplySuccess},
		{"ApplyRejections", testApplyRejections},
		{"QuoteRetention", testQuoteRetention},
		{"DropNodeCascade", testDropNodeCascade},
		{"MergeLinks", testMergeLinks},
		{"DescendantDepth", testDescendantDepth},
		{"RandomBatches", testRandomBatches},
		{"OpsAppendOnly", testOpsAppendOnly},
		{"Embeddings", testEmbeddings},
		{"DenseSearch", testDenseSearch},
		{"QueueOrder", testQueueOrder},
		{"QueueRetry", testQueueRetry},
		{"QueueAllWorkspaces", testQueueAllWorkspaces},
		{"Forget", testForget},
		{"ConcurrentApply", testConcurrentApply},
		{"ConcurrentExpected", testConcurrentExpected},
		{"Canceled", testCanceled},
		{"PutExchange", testPutExchange},
		{"ConcurrentExchanges", testConcurrentExchanges},
		{"Memo", testMemo},
		{"Turns", testTurns},
		{"TurnTTL", testTurnTTL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.fn(t, open(t))
		})
	}
}

// Canonical reorders s, the in-memory result of a batch or forget on prev
// (a snapshot read from a store), into the order a store reads it back in:
// nodes by created sequence and id; owners, mentions, processed and noise by
// message sequence and id; links that the write left unchanged in prev's
// order, followed by the rewritten and new links (one transaction, so one
// created_at) by from, to and kind. seq maps message ids to sequences.
func Canonical(prev, s tree.Snapshot, seq map[string]int) tree.Snapshot {
	s = tree.Clone(s)
	bySeq := func(a, b string) int { return cmp.Or(cmp.Compare(seq[a], seq[b]), strings.Compare(a, b)) }
	slices.SortStableFunc(s.Nodes, func(a, b tree.Node) int {
		return cmp.Or(cmp.Compare(a.CreatedSequence, b.CreatedSequence), strings.Compare(a.ID, b.ID))
	})
	for i := range s.Nodes {
		slices.SortStableFunc(s.Nodes[i].Owners, bySeq)
		slices.SortStableFunc(s.Nodes[i].Mentions, bySeq)
	}
	slices.SortStableFunc(s.Processed, bySeq)
	slices.SortStableFunc(s.Noise, bySeq)
	prior, position := map[string]string{}, map[string]int{}
	for i, l := range prev.Links {
		prior[tree.LinkKeyOf(l)] = image(l)
		position[tree.LinkKeyOf(l)] = i
	}
	var kept, fresh []tree.Link
	for _, l := range s.Links {
		if p, ok := prior[tree.LinkKeyOf(l)]; ok && p == image(l) {
			kept = append(kept, l)
		} else {
			fresh = append(fresh, l)
		}
	}
	slices.SortStableFunc(kept, func(a, b tree.Link) int {
		return cmp.Compare(position[tree.LinkKeyOf(a)], position[tree.LinkKeyOf(b)])
	})
	slices.SortStableFunc(fresh, func(a, b tree.Link) int {
		return cmp.Or(strings.Compare(a.From, b.From), strings.Compare(a.To, b.To), strings.Compare(string(a.Kind), string(b.Kind)))
	})
	s.Links = append(kept, fresh...)
	return s
}

func image(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // unreachable: tree values always encode
	}
	return string(b)
}
