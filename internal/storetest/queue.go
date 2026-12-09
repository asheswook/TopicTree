package storetest

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

func (f *fixture) claim() (store.QueueItem, bool) {
	f.t.Helper()
	item, ok, err := f.s.ClaimNext(f.ctx(), f.ws)
	if err != nil {
		f.t.Fatalf("ClaimNext: %v", err)
	}
	return item, ok
}

func (f *fixture) mustClaim(user string) store.QueueItem {
	f.t.Helper()
	item, ok := f.claim()
	if !ok || item.UserMessageID != user {
		f.t.Fatalf("ClaimNext = %+v, %v; want a claim of %s", item, ok, user)
	}
	return item
}

func (f *fixture) noClaim(why string) {
	f.t.Helper()
	if item, ok := f.claim(); ok {
		f.t.Fatalf("ClaimNext = %+v, want nothing (%s)", item, why)
	}
}

func (f *fixture) status(want store.QueueStatus) {
	f.t.Helper()
	got, err := f.s.QueueStatus(f.ctx(), f.ws)
	if err != nil {
		f.t.Fatalf("QueueStatus: %v", err)
	}
	if got != want {
		f.t.Errorf("QueueStatus = %+v, want %+v", got, want)
	}
}

func (f *fixture) rewind(d time.Duration) {
	f.t.Helper()
	if err := f.b.Rewind(f.ctx(), f.ws, d); err != nil {
		f.t.Fatalf("Rewind: %v", err)
	}
}

func testQueueOrder(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u2 := f.put(store.Message{Role: tree.RoleUser, Sequence: 20, Content: "second", RetentionAllowed: true})
	u1 := f.put(store.Message{Role: tree.RoleUser, Sequence: 10, Content: "first"})
	a := f.answer(u1, "answer", true)
	synthetic := f.put(store.Message{Role: tree.RoleUser, Content: "synthetic", Synthetic: true})
	u3 := f.user("third")

	for _, c := range []struct {
		id   string
		want store.EnqueueResult
	}{{u2, store.EnqueueResult{Created: true, State: store.QueuePending}}, {u2, store.EnqueueResult{State: store.QueuePending}}} {
		got, err := f.s.Enqueue(f.ctx(), f.ws, c.id)
		if err != nil || got != c.want {
			t.Errorf("Enqueue(%s) = %+v, %v; want %+v", c.id, got, err, c.want)
		}
	}
	for _, id := range []string{a, synthetic, tree.NewUUID()} {
		if _, err := f.s.Enqueue(f.ctx(), f.ws, id); !errors.Is(err, store.ErrInvalidSource) {
			t.Errorf("Enqueue(%s) error = %v, want ErrInvalidSource", id, err)
		}
	}
	if _, err := f.s.Enqueue(f.ctx(), tree.NewUUID(), u1); !errors.Is(err, store.ErrInvalidSource) {
		t.Errorf("Enqueue(other workspace) error = %v, want ErrInvalidSource", err)
	}
	n, err := f.s.EnqueueBackfill(f.ctx(), f.ws)
	if err != nil || n != 2 {
		t.Errorf("EnqueueBackfill = %d, %v; want 2 (u1, u3)", n, err)
	}
	if n, err := f.s.EnqueueBackfill(f.ctx(), f.ws); err != nil || n != 0 {
		t.Errorf("EnqueueBackfill again = %d, %v; want 0", n, err)
	}
	f.status(store.QueueStatus{Pending: 3})

	// Strict order by sequence, one open item at a time.
	start := time.Now()
	item := f.mustClaim(u1)
	want := store.QueueItem{UserMessageID: u1, ConversationID: f.conv, Sequence: 10, Attempts: 1, ClaimID: item.ClaimID, ClaimedUntil: item.ClaimedUntil}
	if diff := cmp.Diff(want, item); diff != "" {
		t.Errorf("ClaimNext mismatch (-want +got):\n%s", diff)
	}
	until, err := time.Parse(time.RFC3339Nano, item.ClaimedUntil)
	if err != nil || !strings.HasSuffix(item.ClaimedUntil, "Z") || len(item.ClaimedUntil) != len("2006-01-02T15:04:05.000Z") {
		t.Errorf("ClaimedUntil = %q (%v), want an ISO time with milliseconds", item.ClaimedUntil, err)
	}
	lease := time.Duration(tree.QueueLeaseMS) * time.Millisecond
	if until.Before(start.Add(lease-time.Minute)) || until.After(time.Now().Add(lease+time.Minute)) {
		t.Errorf("ClaimedUntil = %v, want about now + %v", until, lease)
	}
	f.noClaim("u1 is leased")
	f.status(store.QueueStatus{Pending: 2, Claimed: 1})

	if err := f.s.Finish(f.ctx(), f.ws, u1, tree.NewUUID()); !errors.Is(err, store.ErrStaleClaim) {
		t.Errorf("Finish(wrong claim) error = %v, want ErrStaleClaim", err)
	}
	if err := f.s.Finish(f.ctx(), f.ws, u1, item.ClaimID); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if err := f.s.Finish(f.ctx(), f.ws, u1, item.ClaimID); !errors.Is(err, store.ErrStaleClaim) {
		t.Errorf("Finish twice error = %v, want ErrStaleClaim", err)
	}
	if got, err := f.s.Enqueue(f.ctx(), f.ws, u1); err != nil || got != (store.EnqueueResult{State: store.QueueDone}) {
		t.Errorf("Enqueue(done) = %+v, %v; want state done", got, err)
	}

	// An expired lease is claimed again and counts as an attempt.
	item = f.mustClaim(u2)
	f.rewind(lease + time.Second)
	again := f.mustClaim(u2)
	if again.Attempts != 2 || again.ClaimID == item.ClaimID {
		t.Errorf("re-claim = %+v, want attempt 2 with a new claim id", again)
	}
	for _, fn := range []func() error{
		func() error { return f.s.Finish(f.ctx(), f.ws, u2, item.ClaimID) },
		func() error { return f.s.Release(f.ctx(), f.ws, u2, item.ClaimID) },
		func() error { _, err := f.s.Fail(f.ctx(), f.ws, u2, item.ClaimID, "x"); return err },
	} {
		if err := fn(); !errors.Is(err, store.ErrStaleClaim) {
			t.Errorf("old claim error = %v, want ErrStaleClaim", err)
		}
	}

	// Release gives the claim back without counting it; the item waits 60s.
	if err := f.s.Release(f.ctx(), f.ws, u2, again.ClaimID); err != nil {
		t.Fatalf("Release: %v", err)
	}
	f.noClaim("released item waits 60 seconds")
	f.rewind(61 * time.Second)
	if item := f.mustClaim(u2); item.Attempts != 2 {
		t.Errorf("claim after release = %+v, want attempts 2 (the released claim is not counted)", item)
	} else if err := f.s.Finish(f.ctx(), f.ws, u2, item.ClaimID); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	f.mustClaim(u3)
	f.status(store.QueueStatus{Claimed: 1, Done: 2})
}

func testQueueRetry(t *testing.T, b Backend) {
	f := newFixture(t, b)
	u1 := f.user("fails")
	u2 := f.user("waits")
	if n, err := f.s.EnqueueBackfill(f.ctx(), f.ws); err != nil || n != 2 {
		t.Fatalf("EnqueueBackfill = %d, %v", n, err)
	}
	long := strings.Repeat("e", 2500)
	for attempt := 1; attempt <= tree.QueueMaxAttempts; attempt++ {
		item := f.mustClaim(u1)
		if item.Attempts != attempt {
			t.Fatalf("attempt %d: claim = %+v", attempt, item)
		}
		before := time.Now()
		res, err := f.s.Fail(f.ctx(), f.ws, u1, item.ClaimID, long)
		if err != nil {
			t.Fatalf("Fail: %v", err)
		}
		retry, perr := time.Parse(time.RFC3339Nano, res.RetryAt)
		if perr != nil {
			t.Fatalf("RetryAt %q: %v", res.RetryAt, perr)
		}
		if attempt == tree.QueueMaxAttempts {
			if res.State != store.QueueParked || res.Attempts != attempt {
				t.Errorf("last Fail = %+v, want parked", res)
			}
			break
		}
		wait := time.Duration(tree.QueueBackoffMS(attempt)) * time.Millisecond
		if res.State != store.QueuePending || res.Attempts != attempt || retry.Before(before.Add(wait-time.Minute)) || retry.After(time.Now().Add(wait+time.Minute)) {
			t.Errorf("Fail(attempt %d) = %+v, want pending retry in %v", attempt, res, wait)
		}
		// The head item blocks the workspace until it is due.
		f.noClaim("backoff")
		f.rewind(wait + time.Second)
	}
	f.status(store.QueueStatus{Pending: 1, Parked: 1})
	// Parked items are skipped: the queue moves on.
	item := f.mustClaim(u2)
	if err := f.s.Finish(f.ctx(), f.ws, u2, item.ClaimID); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	f.noClaim("only a parked item left")
	if n, err := f.s.RequeueParked(f.ctx(), f.ws); err != nil || n != 1 {
		t.Errorf("RequeueParked = %d, %v; want 1", n, err)
	}
	if item := f.mustClaim(u1); item.Attempts != 1 {
		t.Errorf("claim after requeue = %+v, want attempts reset to 1", item)
	}
	if n, err := f.s.RequeueParked(f.ctx(), f.ws); err != nil || n != 0 {
		t.Errorf("RequeueParked again = %d, %v; want 0", n, err)
	}
}

func testQueueAllWorkspaces(t *testing.T, b Backend) {
	// Workspaces are tried by lowest open sequence; ours use sequences far
	// below any other test's (which start at 1), so they come first.
	f, g := newFixture(t, b), newFixture(t, b)
	fu := f.put(store.Message{Role: tree.RoleUser, Sequence: -200, Content: "f"})
	gu := g.put(store.Message{Role: tree.RoleUser, Sequence: -100, Content: "g"})
	for _, x := range []struct {
		f *fixture
		u string
	}{{f, fu}, {g, gu}} {
		if _, err := x.f.s.Enqueue(x.f.ctx(), x.f.ws, x.u); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
	}
	first, ok, err := f.s.ClaimNext(f.ctx(), "")
	if err != nil || !ok || first.UserMessageID != fu {
		t.Fatalf("ClaimNext(all) = %+v, %v, %v; want %s", first, ok, err, fu)
	}
	// f's workspace holds a lease, so it is skipped.
	second, ok, err := f.s.ClaimNext(f.ctx(), "")
	if err != nil || !ok || second.UserMessageID != gu {
		t.Fatalf("ClaimNext(all) = %+v, %v, %v; want %s", second, ok, err, gu)
	}
}
