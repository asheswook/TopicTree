package tree

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/asheswook/topictree/internal/jsstr"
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

// TextColumn is a string as upstream writes it to a Postgres text column:
// lone UTF-16 surrogates become U+FFFD (UTF-8 encoding of a JS string), and a
// U+0000, which Postgres text cannot hold, is an error. Both stores use it so
// that they accept and store the same strings.
func TextColumn(s string) (string, error) {
	if strings.IndexByte(s, 0) >= 0 {
		return "", errors.New("text column: invalid byte sequence 0x00")
	}
	return jsstr.ToUTF8(s), nil
}
