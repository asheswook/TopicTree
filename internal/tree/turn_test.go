package tree

import (
	"errors"
	"testing"
)

func TestNameUUID(t *testing.T) {
	// The OpenCode plugin's test checks the same vector (adapters/opencode).
	if got, want := NameUUID("workspace\x00ann"), "ddf3b56e-2735-5c76-8664-65320a3a157f"; got != want {
		t.Errorf("NameUUID = %s, want %s", got, want)
	}
	a, b := ConversationID("claude", "s1"), ConversationID("codex", "s1")
	if a == b || a != ConversationID("claude", "s1") || CheckIDs(a, b) != nil {
		t.Errorf("ConversationID = %s, %s; want distinct stable UUIDs", a, b)
	}
}

func TestCheckTurn(t *testing.T) {
	ok := AgentTurn{Agent: "claude", SessionID: "abc", Key: "550e8400-e29b-41d4-a716-446655440000", Prompt: "hi"}
	if err := CheckTurn(ok); err != nil {
		t.Errorf("CheckTurn(%+v) = %v", ok, err)
	}
	long := make([]byte, maxTurnID+1)
	for i := range long {
		long[i] = 'x'
	}
	for name, bad := range map[string]AgentTurn{
		"upper agent":  {Agent: "Claude", SessionID: "s", Key: "k", Prompt: "p"},
		"long session": {Agent: "claude", SessionID: string(long), Key: "k", Prompt: "p"},
		"bad utf8 key": {Agent: "claude", SessionID: "s", Key: "\xff", Prompt: "p"},
		"blank prompt": {Agent: "claude", SessionID: "s", Key: "k", Prompt: "\n"},
	} {
		if err := CheckTurn(bad); !errors.Is(err, ErrSchema) {
			t.Errorf("CheckTurn(%s) = %v, want ErrSchema", name, err)
		}
	}
}
