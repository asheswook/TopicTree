package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

func testForget(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u1 := f.user("alpha one")
	u2 := f.user("beta two")
	u3 := f.user("gamma three")
	queued := f.user("not grown yet")
	for _, u := range []string{u1, u2, u3, queued} {
		if _, err := f.s.Enqueue(f.ctx(), f.ws, u); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
	}
	P, A, B, M := tree.NewUUID(), tree.NewUUID(), tree.NewUUID(), tree.NewUUID()
	a1 := attach(A, u1)
	a1.Entities = []string{"alpha"}
	f.apply(u1, []tree.Op{createNode(P, "P", nil), createNode(A, "A", &P), createNode(M, "M", nil), a1, merge(M, A)}, nil)
	f.apply(u2, []tree.Op{createNode(B, "B", &P), attach(B, u2), patch(B, fact("cites one", u1, u1, "alpha"), fact("cites two", u2, u2, "beta")),
		link(B, A, tree.LinkReference, ev(u1, u1, "one"))}, nil)
	n3 := attach(B, u3)
	n3.Noise = true
	f.apply(u3, []tree.Op{n3}, nil)
	item := f.mustClaim(u1)

	prev, version, logged := f.snapshot(), f.version(), len(f.ops())
	targets := []string{u1, u3}
	want, err := tree.ForgetExchanges(prev, targets)
	if err != nil {
		t.Fatalf("pure ForgetExchanges: %v", err)
	}
	other := tree.NewUUID()
	got, err := f.s.Forget(f.ctx(), f.ws, []string{u1, u3, queued, other})
	if err != nil {
		t.Fatalf("Forget: %v", err)
	}
	// A is emptied and removed with its merged tombstone M; P keeps child B.
	wantResult := store.ForgetResult{Touched: want.Touched, Removed: tree.Unique(want.Removed)}
	if diff := cmp.Diff(wantResult, got, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("Forget mismatch (-want +got):\n%s", diff)
	}
	if !cmp.Equal(got.Removed, []string{M, A}) {
		t.Errorf("Forget removed %v, want [M A]", got.Removed)
	}
	f.checkSnapshot(prev, want.State)
	s := f.snapshot()
	if len(s.Links) != 0 || len(s.Noise) != 0 || s.Entities[u1] != nil {
		t.Errorf("after Forget: links %v, noise %v, entities %v; want none for the forgotten exchanges", s.Links, s.Noise, s.Entities)
	}
	rows := f.ops()[logged:]
	if len(rows) != 1 {
		t.Fatalf("Forget wrote %d op rows, want 1", len(rows))
	}
	before, after := store.ForgetImages(prev, want, targets)
	checkOpRow(t, rows[0], "forget", nil, before, after)
	if v := f.version(); v == version {
		t.Errorf("TreeVersion did not move on Forget")
	}

	// Queue rows of every forgotten user message are done, claimed or not.
	f.status(store.QueueStatus{Pending: 1, Done: 3})
	if err := f.s.Finish(f.ctx(), f.ws, u1, item.ClaimID); !errors.Is(err, store.ErrStaleClaim) {
		t.Errorf("Finish(forgotten claim) error = %v, want ErrStaleClaim", err)
	}
	f.mustClaim(u2)

	// Forgetting nothing the tree refers to changes nothing and logs nothing.
	logged, version = len(f.ops()), f.version()
	for _, ids := range [][]string{nil, {other}, {u1}, {queued}} {
		got, err := f.s.Forget(f.ctx(), f.ws, ids)
		if err != nil || len(got.Touched) != 0 || len(got.Removed) != 0 {
			t.Errorf("Forget(%v) = %+v, %v; want nothing", ids, got, err)
		}
	}
	if len(f.ops()) != logged || f.version() != version {
		t.Errorf("no-op Forget wrote op rows or moved TreeVersion")
	}
}

// testConcurrentApply runs batches for the same workspace from several
// goroutines. Each reads nothing and attaches its own exchange to a shared
// node, so a lost update would drop an owner.
func testConcurrentApply(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u0 := f.user("root")
	A := tree.NewUUID()
	f.apply(u0, []tree.Op{createNode(A, "shared", nil), attach(A, u0)}, nil)
	const n = 8
	users := make([]string, n)
	for i := range users {
		users[i] = f.user(fmt.Sprint("concurrent ", i))
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, u := range users {
		wg.Go(func() {
			_, errs[i] = f.s.ApplyOps(f.ctx(), f.ws, tree.ApplyRequest{UserMessageID: u, Ops: []tree.Op{
				attach(A, u), patch(A, fact(fmt.Sprint("fact ", i), u, u, "concurrent")),
			}})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("ApplyOps(%d): %v", i, err)
		}
	}
	s := f.snapshot()
	node := tree.ByID(s, A)
	if node == nil || len(node.Owners) != n+1 || len(node.Summary) != n || node.Revision != 1+2*n {
		t.Fatalf("shared node = %+v, want %d owners, %d facts and revision %d", node, n+1, n, 2*n+1)
	}
	if len(f.ops()) != 2+2*n {
		t.Errorf("op rows = %d, want %d", len(f.ops()), 2+2*n)
	}
}

// testConcurrentExpected sends two batches that both expect the same
// revision: exactly one may win.
func testConcurrentExpected(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u0 := f.user("root")
	A := tree.NewUUID()
	res, _ := f.apply(u0, []tree.Op{createNode(A, "A", nil), attach(A, u0)}, nil)
	u1, u2 := f.user("one"), f.user("two")
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, u := range []string{u1, u2} {
		wg.Go(func() {
			_, errs[i] = f.s.ApplyOps(f.ctx(), f.ws, tree.ApplyRequest{UserMessageID: u, Ops: []tree.Op{
				{Op: "set_title", NodeID: A, Title: fmt.Sprint("title ", i)},
			}, Expected: map[string]int{A: res.Revisions[A]}})
		})
	}
	wg.Wait()
	ok, stale := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, store.ErrStaleRevision):
			stale++
		default:
			t.Errorf("ApplyOps: %v", err)
		}
	}
	if ok != 1 || stale != 1 {
		t.Errorf("concurrent batches: %d applied, %d stale; want 1 and 1", ok, stale)
	}
}

// testCanceled checks that a call cut short by its context reports the
// context's error: before the call, and while it waits for the workspace lock.
func testCanceled(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u := f.user("cancel me")
	A := tree.NewUUID()
	req := tree.ApplyRequest{UserMessageID: u, Ops: []tree.Op{createNode(A, "A", nil), attach(A, u)}}

	ctx, cancel := context.WithCancel(f.ctx())
	cancel()
	if _, err := f.s.ApplyOps(ctx, f.ws, req); !errors.Is(err, context.Canceled) {
		t.Errorf("ApplyOps(canceled) error = %v, want context.Canceled", err)
	}
	if _, err := f.s.ReadSnapshot(ctx, f.ws); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadSnapshot(canceled) error = %v, want context.Canceled", err)
	}
	if _, _, err := f.s.ClaimNext(ctx, f.ws); !errors.Is(err, context.Canceled) {
		t.Errorf("ClaimNext(canceled) error = %v, want context.Canceled", err)
	}

	unlock, err := b.Lock(f.ctx(), f.ws)
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	ctx, cancel = context.WithCancel(f.ctx())
	done := make(chan error, 1)
	go func() {
		_, err := f.s.ApplyOps(ctx, f.ws, req)
		done <- err
	}()
	select {
	case err := <-done:
		unlock()
		cancel()
		t.Fatalf("ApplyOps returned %v while the workspace was locked", err)
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	err = <-done
	unlock()
	if !errors.Is(err, context.Canceled) {
		t.Errorf("ApplyOps(canceled while waiting) error = %v, want context.Canceled", err)
	}
	if s := f.snapshot(); len(s.Nodes) != 0 {
		t.Errorf("canceled ApplyOps wrote nodes: %v", s.Nodes)
	}
	// The store still works.
	f.apply(u, req.Ops, nil)
}
