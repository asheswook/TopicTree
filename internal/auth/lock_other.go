//go:build !unix

package auth

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// lockFile creates path exclusively, polling every 20 ms until ctx ends,
// and removes it on unlock. A lock left by a crashed process is taken over
// after a minute.
func lockFile(ctx context.Context, path string) (unlock func(), err error) {
	for {
		f, err := os.OpenFile(path+".excl", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_ = f.Close() // empty marker file
			return func() { _ = os.Remove(path + ".excl") }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("auth: lock: %w", err)
		}
		if st, err := os.Stat(path + ".excl"); err == nil && time.Since(st.ModTime()) > time.Minute {
			_ = os.Remove(path + ".excl") // stale; the next loop retries
		}
		t := time.NewTimer(20 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("auth: lock: %w", ctx.Err())
		case <-t.C:
		}
	}
}
