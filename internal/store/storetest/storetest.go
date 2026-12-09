// Package storetest is the contract suite that every store.Workspace
// implementation (packages postgres and sqlite) must pass. Each store's tests
// call Run with a function that opens an empty store.
//
// The suite checks store behaviour against the pure tree package: after any
// batch, ReadSnapshot must equal tree.ApplyOps on the previous snapshot,
// reordered as upstream's readSnapshot orders rows (see Canonical).
package storetest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// OpRow is one knowledge_ops row.
type OpRow struct {
	Op            string
	UserMessageID *string
	Before, After json.RawMessage
}

// Backend is an open, empty store plus the raw database access the suite
// needs to observe and age rows. The store is closed by the test's cleanup.
type Backend struct {
	// Open returns the store's handle of workspace id (Store.Workspace); it
	// must return a nil interface, not a nil handle, on failure.
	Open func(id string) (store.Workspace, error)
	// Queued is the store's QueuedWorkspaces.
	Queued func(ctx context.Context) ([]string, error)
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
		{"Workspace", testWorkspace},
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

// testWorkspace checks the handle constructor: a bad id fails up front with
// tree.CheckIDs's error, and two handles of one id see the same rows.
func testWorkspace(t *testing.T, b Backend) {
	for _, id := range []string{"nope", "", "00000000-0000-4000-8000-00000000000g"} {
		w, err := b.Open(id)
		if want := tree.CheckIDs(id); !errors.Is(err, tree.ErrSchema) || err.Error() != want.Error() || w != nil {
			t.Errorf("Workspace(%q) = %v, %v; want nil, %v", id, w, err, want)
		}
	}
	f := newFixture(t, b)
	u := f.user("seen through a second handle")
	again, err := b.Open(f.ws)
	if err != nil {
		t.Fatalf("Workspace(%s) again: %v", f.ws, err)
	}
	if src, err := again.ReadSources(f.ctx(), []string{u}); err != nil || len(src) != 1 || !src[0].Allowed {
		t.Errorf("ReadSources through a second handle = %+v, %v", src, err)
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
