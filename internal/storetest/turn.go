package storetest

import (
	"errors"
	"testing"
	"time"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

func (f *fixture) record(t tree.AgentTurn) store.PendingTurn {
	f.t.Helper()
	got, err := f.s.RecordTurn(f.ctx(), f.ws, t)
	if err != nil {
		f.t.Fatalf("RecordTurn(%+v): %v", t, err)
	}
	return got
}

func (f *fixture) complete(t tree.AgentTurn, reply string) store.CompletedTurn {
	f.t.Helper()
	got, err := f.s.CompleteTurn(f.ctx(), f.ws, t.Agent, t.SessionID, t.Key, reply)
	if err != nil {
		f.t.Fatalf("CompleteTurn(%s, %q): %v", t.Key, reply, err)
	}
	return got
}

// replyText returns the stored text of the exchange's first assistant message.
func (f *fixture) replyText(user string) string {
	f.t.Helper()
	src, err := f.s.ReadSources(f.ctx(), f.ws, []string{user})
	if err != nil || len(src) != 1 || len(src[0].Messages) != 2 {
		f.t.Fatalf("ReadSources(%s) = %+v, %v; want the user message and one answer", user, src, err)
	}
	return src[0].Messages[1].Text
}

// Turn pairing: record a prompt, complete it with a reply, and the rule for
// repeated replies (last before claim wins, else ignored).
func testTurns(t *testing.T, b Backend) {
	f := newFixture(t, b)
	turn := tree.AgentTurn{Agent: "claude", SessionID: "session-1", Key: "prompt-1", Prompt: "Kafka 브로커는 몇 대?"}

	pending := f.record(turn)
	if pending.ConversationID != tree.ConversationID("claude", "session-1") || pending.Completed || tree.CheckIDs(pending.UserMessageID, pending.AssistantMessageID) != nil {
		t.Fatalf("RecordTurn = %+v", pending)
	}
	// Recording again keeps the ids and replaces the prompt.
	turn.Prompt = "Kafka 브로커는 몇 대가 좋아?"
	if again := f.record(turn); again != pending {
		t.Errorf("RecordTurn again = %+v, want %+v", again, pending)
	}
	// Other sessions and agents are other turns in other conversations.
	other := f.record(tree.AgentTurn{Agent: "codex", SessionID: "session-1", Key: "prompt-1", Prompt: "x"})
	if other.ConversationID == pending.ConversationID || other.UserMessageID == pending.UserMessageID {
		t.Errorf("codex turn shares ids with the claude turn: %+v", other)
	}
	f.status(store.QueueStatus{})

	// The first reply stores the exchange and queues it.
	done := f.complete(turn, "세 대")
	if done.Outcome != store.ReplyCreated || !done.Exchange.Created || !done.Exchange.Queued || done.Exchange.UserMessageID != pending.UserMessageID ||
		len(done.Exchange.AssistantMessageIDs) != 1 || done.Exchange.AssistantMessageIDs[0] != pending.AssistantMessageID {
		t.Fatalf("first CompleteTurn = %+v", done)
	}
	src, err := f.s.ReadSources(f.ctx(), f.ws, []string{pending.UserMessageID})
	if err != nil || !src[0].Allowed || *src[0].ConversationID != pending.ConversationID || src[0].Messages[0].Text != turn.Prompt {
		t.Fatalf("ReadSources = %+v, %v", src, err)
	}
	f.status(store.QueueStatus{Pending: 1})
	// A completed turn keeps its prompt and reports Completed.
	if again := f.record(tree.AgentTurn{Agent: "claude", SessionID: "session-1", Key: "prompt-1", Prompt: "changed"}); !again.Completed || again.UserMessageID != pending.UserMessageID {
		t.Errorf("RecordTurn after completion = %+v", again)
	}

	// While the item is pending, a later reply (a Stop continuation) wins.
	if got := f.complete(turn, "세 대, min.insync.replicas=2"); got.Outcome != store.ReplyUpdated || got.Exchange.Created || !got.Exchange.Queued || got.Exchange.Sequence != done.Exchange.Sequence {
		t.Errorf("second CompleteTurn = %+v", got)
	}
	if got := f.replyText(pending.UserMessageID); got != "세 대, min.insync.replicas=2" {
		t.Errorf("answer after update = %q", got)
	}
	f.status(store.QueueStatus{Pending: 1})

	// Once claimed, replies are ignored.
	item := f.mustClaim(pending.UserMessageID)
	if got := f.complete(turn, "late"); got.Outcome != store.ReplyIgnored || got.Exchange.Created {
		t.Errorf("CompleteTurn while claimed = %+v", got)
	}
	// Grown and back to pending (a failed step after an applied batch):
	// still ignored, because a growth op refers to the exchange.
	// The fixture recomputes the batch with the pure tree package, which
	// needs the exchange's sequences and texts.
	f.seq[pending.UserMessageID], f.text[pending.UserMessageID] = done.Exchange.Sequence, turn.Prompt
	f.seq[pending.AssistantMessageID], f.text[pending.AssistantMessageID] = done.Exchange.Sequence+1, "세 대, min.insync.replicas=2"
	node := tree.NewUUID()
	f.apply(pending.UserMessageID, []tree.Op{createNode(node, "Kafka", nil), attach(node, pending.UserMessageID)}, nil)
	if _, err := f.s.Fail(f.ctx(), f.ws, item.UserMessageID, item.ClaimID, "boom"); err != nil {
		t.Fatal(err)
	}
	if got := f.complete(turn, "later still"); got.Outcome != store.ReplyIgnored {
		t.Errorf("CompleteTurn after growth = %+v", got)
	}
	if got := f.replyText(pending.UserMessageID); got != "세 대, min.insync.replicas=2" {
		t.Errorf("answer after ignored replies = %q", got)
	}

	// Unknown turns, bad fields.
	if _, err := f.s.CompleteTurn(f.ctx(), f.ws, "claude", "session-1", "never", "x"); !errors.Is(err, store.ErrUnknownTurn) {
		t.Errorf("CompleteTurn(unknown) error = %v, want ErrUnknownTurn", err)
	}
	for _, c := range []struct {
		name string
		turn tree.AgentTurn
	}{
		{"empty prompt", tree.AgentTurn{Agent: "claude", SessionID: "s", Key: "k", Prompt: "  "}},
		{"no key", tree.AgentTurn{Agent: "claude", SessionID: "s", Prompt: "x"}},
		{"bad agent", tree.AgentTurn{Agent: "Claude Code", SessionID: "s", Key: "k", Prompt: "x"}},
		{"nul prompt", tree.AgentTurn{Agent: "claude", SessionID: "s", Key: "k", Prompt: "a\x00b"}},
	} {
		if _, err := f.s.RecordTurn(f.ctx(), f.ws, c.turn); !errors.Is(err, tree.ErrSchema) {
			t.Errorf("RecordTurn(%s) error = %v, want ErrSchema", c.name, err)
		}
	}
	if _, err := f.s.RecordTurn(f.ctx(), "nope", turn); !errors.Is(err, tree.ErrSchema) {
		t.Errorf("RecordTurn(bad workspace) error = %v, want ErrSchema", err)
	}
	if _, err := f.s.CompleteTurn(f.ctx(), f.ws, "codex", "session-1", "prompt-1", " "); !errors.Is(err, tree.ErrSchema) {
		t.Errorf("CompleteTurn(empty reply) error = %v, want ErrSchema", err)
	}
	// An unknown workspace has no turns.
	if _, err := f.s.CompleteTurn(f.ctx(), tree.NewUUID(), "claude", "session-1", "prompt-1", "x"); !errors.Is(err, store.ErrUnknownTurn) {
		t.Errorf("CompleteTurn(other workspace) error = %v, want ErrUnknownTurn", err)
	}
}

// Turns older than store.TurnTTL are dropped: a reply finds nothing, and
// recording the key again starts a new turn.
func testTurnTTL(t *testing.T, b Backend) {
	f := newFixture(t, b)
	turn := tree.AgentTurn{Agent: "codex", SessionID: "s", Key: "turn-1", Prompt: "old question"}
	first := f.record(turn)
	f.rewind(store.TurnTTL + time.Minute)
	if _, err := f.s.CompleteTurn(f.ctx(), f.ws, turn.Agent, turn.SessionID, turn.Key, "late"); !errors.Is(err, store.ErrUnknownTurn) {
		t.Errorf("CompleteTurn after the TTL error = %v, want ErrUnknownTurn", err)
	}
	again := f.record(turn)
	if again.UserMessageID == first.UserMessageID || again.ConversationID != first.ConversationID {
		t.Errorf("RecordTurn after the TTL = %+v, want a new turn in the same conversation as %+v", again, first)
	}
	if got := f.complete(turn, "answer"); got.Outcome != store.ReplyCreated {
		t.Errorf("CompleteTurn = %+v", got)
	}
	f.status(store.QueueStatus{Pending: 1})
}
