package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/asheswook/topictree/internal/tree"
)

func TestAgentTurnCheck(t *testing.T) {
	ok := AgentTurn{TurnKey{Agent: "claude", Session: "abc", Key: "550e8400-e29b-41d4-a716-446655440000"}, "hi"}
	if err := ok.Check(); err != nil {
		t.Errorf("Check(%+v) = %v", ok, err)
	}
	long := strings.Repeat("x", maxTurnID+1)
	for name, bad := range map[string]AgentTurn{
		"upper agent":  {TurnKey{Agent: "Claude", Session: "s", Key: "k"}, "p"},
		"long session": {TurnKey{Agent: "claude", Session: long, Key: "k"}, "p"},
		"bad utf8 key": {TurnKey{Agent: "claude", Session: "s", Key: "\xff"}, "p"},
		"blank prompt": {TurnKey{Agent: "claude", Session: "s", Key: "k"}, "\n"},
	} {
		if err := bad.Check(); !errors.Is(err, tree.ErrSchema) {
			t.Errorf("Check(%s) = %v, want ErrSchema", name, err)
		}
	}
	if err := CheckReply(ok.TurnKey, " "); !errors.Is(err, tree.ErrSchema) {
		t.Errorf("CheckReply(blank) = %v, want ErrSchema", err)
	}
}
