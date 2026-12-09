package storetest

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

func (f *fixture) exchange(x tree.NewExchange) store.StoredExchange {
	f.t.Helper()
	if x.ConversationID == "" {
		x.ConversationID = f.conv
	}
	got, err := f.s.PutExchange(f.ctx(), f.ws, x)
	if err != nil {
		f.t.Fatalf("PutExchange: %v", err)
	}
	return got
}

func testPutExchange(t *testing.T, b Backend) {
	f := newFixture(t, b)
	if ws, err := f.s.QueuedWorkspaces(f.ctx()); err != nil || slices.Contains(ws, f.ws) {
		t.Fatalf("QueuedWorkspaces before = %v, %v; want no %s", ws, err, f.ws)
	}
	// The first exchange creates the workspace and starts at sequence 1;
	// missing ids are assigned.
	first := f.exchange(tree.NewExchange{
		User:             tree.ExchangeText{Text: "Kafka 설정은?"},
		Assistant:        []tree.ExchangeText{{Text: "브로커부터"}, {Text: "그다음 토픽"}},
		RetentionAllowed: true,
	})
	if !first.Created || !first.Queued || first.Sequence != 1 || len(first.AssistantMessageIDs) != 2 || tree.CheckIDs(append([]string{first.UserMessageID}, first.AssistantMessageIDs...)...) != nil {
		t.Errorf("first PutExchange = %+v", first)
	}
	userID, answerID := strings.ToUpper(tree.NewUUID()), tree.NewUUID()
	second := f.exchange(tree.NewExchange{User: tree.ExchangeText{ID: userID, Text: "두 번째"}, Assistant: []tree.ExchangeText{{ID: answerID, Text: "답"}}})
	want := store.StoredExchange{UserMessageID: strings.ToLower(userID), AssistantMessageIDs: []string{answerID}, Sequence: 4, Created: true, Queued: true}
	if diff := cmp.Diff(want, second); diff != "" {
		t.Errorf("second PutExchange mismatch (-want +got):\n%s", diff)
	}
	// A retry writes nothing and reports the stored exchange.
	again := f.exchange(tree.NewExchange{User: tree.ExchangeText{ID: userID, Text: "두 번째 (다시)"}, Assistant: []tree.ExchangeText{{ID: answerID, Text: "답"}}})
	want.Created = false
	if diff := cmp.Diff(want, again); diff != "" {
		t.Errorf("retried PutExchange mismatch (-want +got):\n%s", diff)
	}

	// Sources: the first exchange is retained with both answers, the second
	// is not retained.
	src, err := f.s.ReadSources(f.ctx(), f.ws, []string{first.UserMessageID, want.UserMessageID})
	if err != nil {
		t.Fatalf("ReadSources: %v", err)
	}
	if len(src) != 2 || !src[0].Allowed || len(src[0].Messages) != 3 || src[0].Messages[2].Text != "그다음 토픽" || src[0].Messages[2].Sequence != 3 {
		t.Errorf("ReadSources(first) = %+v", src[0])
	}
	if src[1].Allowed || *src[1].Sequence != 4 {
		t.Errorf("ReadSources(second) = %+v, want not allowed at sequence 4", src[1])
	}

	// Both user messages are queued in order.
	f.status(store.QueueStatus{Pending: 2})
	if ws, err := f.s.QueuedWorkspaces(f.ctx()); err != nil || !slices.Contains(ws, f.ws) {
		t.Errorf("QueuedWorkspaces = %v, %v; want %s", ws, err, f.ws)
	}
	item := f.mustClaim(first.UserMessageID)
	if item.Sequence != 1 || item.ConversationID != f.conv {
		t.Errorf("claim = %+v", item)
	}

	// Rejections write nothing.
	for _, c := range []struct {
		name   string
		x      tree.NewExchange
		target error
	}{
		{"assistant id reused", tree.NewExchange{User: tree.ExchangeText{Text: "x"}, Assistant: []tree.ExchangeText{{ID: answerID, Text: "y"}}}, store.ErrInvalidSource},
		{"user id is an answer", tree.NewExchange{User: tree.ExchangeText{ID: answerID, Text: "x"}}, store.ErrInvalidSource},
		{"other conversation", tree.NewExchange{ConversationID: tree.NewUUID(), User: tree.ExchangeText{ID: userID, Text: "x"}}, store.ErrInvalidSource},
		{"bad id", tree.NewExchange{User: tree.ExchangeText{ID: "nope", Text: "x"}}, tree.ErrSchema},
		{"duplicate ids", tree.NewExchange{User: tree.ExchangeText{ID: answerID, Text: "x"}, Assistant: []tree.ExchangeText{{ID: answerID, Text: "y"}}}, tree.ErrSchema},
		{"nul text", tree.NewExchange{User: tree.ExchangeText{Text: "a\x00b"}}, tree.ErrSchema},
	} {
		x := c.x
		if x.ConversationID == "" {
			x.ConversationID = f.conv
		}
		if _, err := f.s.PutExchange(f.ctx(), f.ws, x); !errors.Is(err, c.target) {
			t.Errorf("PutExchange(%s) error = %v, want %v", c.name, err, c.target)
		}
	}
	if _, err := f.s.PutExchange(f.ctx(), "nope", tree.NewExchange{ConversationID: f.conv, User: tree.ExchangeText{Text: "x"}}); !errors.Is(err, tree.ErrSchema) {
		t.Errorf("PutExchange(bad workspace) error = %v, want ErrSchema", err)
	}
	f.status(store.QueueStatus{Pending: 1, Claimed: 1})
	if next := f.exchange(tree.NewExchange{User: tree.ExchangeText{Text: "세 번째"}}); next.Sequence != 6 {
		t.Errorf("PutExchange after rejections: sequence %d, want 6", next.Sequence)
	}
}

// Concurrent exchanges of one workspace get distinct sequences, and each
// conversation's exchanges keep their order; other workspaces start at 1.
func testConcurrentExchanges(t *testing.T, b Backend) {
	f, g := newFixture(t, b), newFixture(t, b)
	const writers, each = 8, 5
	var wg sync.WaitGroup
	got := make([][]store.StoredExchange, writers)
	errs := make([]error, writers)
	for w := range writers {
		conv := tree.NewUUID()
		wg.Go(func() {
			for range each {
				x, err := f.s.PutExchange(f.ctx(), f.ws, tree.NewExchange{ConversationID: conv, User: tree.ExchangeText{Text: "q"}, Assistant: []tree.ExchangeText{{Text: "a"}}, RetentionAllowed: true})
				if err != nil {
					errs[w] = err
					return
				}
				got[w] = append(got[w], x)
			}
		})
	}
	other := g.exchange(tree.NewExchange{User: tree.ExchangeText{Text: "elsewhere"}})
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatalf("concurrent PutExchange: %v", err)
	}
	if other.Sequence != 1 {
		t.Errorf("other workspace sequence = %d, want 1", other.Sequence)
	}
	var seqs []int
	for _, list := range got {
		for i, x := range list {
			if i > 0 && x.Sequence <= list[i-1].Sequence {
				t.Errorf("one writer's sequences went %d -> %d", list[i-1].Sequence, x.Sequence)
			}
			seqs = append(seqs, x.Sequence, x.Sequence+1)
		}
	}
	slices.Sort(seqs)
	for i, s := range seqs {
		if s != i+1 {
			t.Fatalf("sequences = %v, want 1..%d without gaps or repeats", seqs, 2*writers*each)
		}
	}
	f.status(store.QueueStatus{Pending: writers * each})
}

func testMemo(t *testing.T, b Backend) {
	f := newFixture(t, b)
	memo, err := f.s.ReadMemo(f.ctx(), f.ws)
	if err != nil || memo == nil || len(memo) != 0 {
		t.Fatalf("ReadMemo(new) = %v, %v; want an empty map", memo, err)
	}
	for _, m := range []map[string]int{{"merge:a|b": 3, "split:x": 6}, {"parent:y": 1}} {
		if err := f.s.SaveMemo(f.ctx(), f.ws, m); err != nil {
			t.Fatalf("SaveMemo: %v", err)
		}
		got, err := f.s.ReadMemo(f.ctx(), f.ws)
		if err != nil {
			t.Fatalf("ReadMemo: %v", err)
		}
		if diff := cmp.Diff(m, got); diff != "" {
			t.Errorf("ReadMemo mismatch (-want +got):\n%s", diff)
		}
	}
	if _, err := f.s.ReadMemo(f.ctx(), "nope"); !errors.Is(err, tree.ErrSchema) {
		t.Errorf("ReadMemo(bad workspace) error = %v, want ErrSchema", err)
	}
}
