package tree

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
)

// Message roles.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// NewUUID returns a random lowercase version 4 UUID, like crypto.randomUUID.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error (Go 1.24+).
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// CheckIDs reports, wrapping ErrSchema, the first id that is not a UUID as
// upstream's z.uuid() accepts it. Stores check ids before any query, so a bad
// id fails the same way on SQLite as on Postgres, whose uuid columns would
// reject it.
func CheckIDs(ids ...string) error {
	for _, id := range ids {
		if !uuidPattern.MatchString(id) {
			return fmt.Errorf("%w: %q is not a uuid", ErrSchema, id)
		}
	}
	return nil
}

// ConversationID maps an agent session to a conversation id: the
// name-based UUID of the agent and session id, so every adapter call for one
// session lands in one conversation without any lookup.
func ConversationID(agent, session string) string {
	return NameUUID("conversation\x00" + agent + "\x00" + session)
}

// NameUUID returns the version 5 (SHA-1, name-based) UUID of name in this
// product's namespace, 6f1b8a52-3c0e-4f0b-9a57-6b7420000001. The OpenCode
// plugin computes the same function (adapters/opencode).
func NameUUID(name string) string {
	h := sha1.New()
	h.Write(nameNamespace[:])
	h.Write([]byte(name))
	var b [16]byte
	copy(b[:], h.Sum(nil))
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	s := hex.EncodeToString(b[:])
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
}

var nameNamespace = [16]byte{0x6f, 0x1b, 0x8a, 0x52, 0x3c, 0x0e, 0x4f, 0x0b, 0x9a, 0x57, 0x6b, 0x74, 0x20, 0, 0, 0x01}
