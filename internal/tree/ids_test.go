package tree

import (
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
