package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func sample(n int) Credential {
	return Credential{
		Key: "sk-test", Model: "m", Connected: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		OAuth: &OAuth{Issuer: "https://auth.example", Subject: "u", ClientID: "oaiapp_x", IDToken: strings.Repeat("i", n), AccessToken: "a", RefreshToken: "r",
			ExpiresAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), Scopes: []string{"openid"}},
	}
}

// contract runs the same checks against any backend.
func contract(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.Get(ctx, "anthropic"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get on empty store = %v, want ErrNotFound", err)
	}
	if names, err := s.Names(); err != nil || len(names) != 0 {
		t.Fatalf("Names on empty store = %v, %v", names, err)
	}
	if err := s.Delete(ctx, "anthropic"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete of missing = %v, want ErrNotFound", err)
	}
	long, short := sample(5000), sample(10)
	for _, c := range []Credential{long, short, long} { // grow, shrink, grow
		if err := s.Put(ctx, "chatgpt", c); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(ctx, "chatgpt")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(c, got); diff != "" {
			t.Fatalf("Get after Put (-want +got):\n%s", diff)
		}
	}
	if err := s.Put(ctx, "anthropic", Credential{Key: "k"}); err != nil {
		t.Fatal(err)
	}
	if names, err := s.Names(); err != nil || !cmp.Equal(names, []string{"anthropic", "chatgpt"}) {
		t.Errorf("Names = %v, %v", names, err)
	}
	got, err := s.Update(ctx, "anthropic", func(c Credential) (Credential, error) {
		c.Model = "claude"
		return c, nil
	})
	if err != nil || got.Model != "claude" {
		t.Errorf("Update = %+v, %v", got, err)
	}
	boom := errors.New("boom")
	if _, err := s.Update(ctx, "anthropic", func(c Credential) (Credential, error) { return c, boom }); !errors.Is(err, boom) {
		t.Errorf("Update with failing fn = %v", err)
	}
	if c, _ := s.Get(ctx, "anthropic"); c.Model != "claude" {
		t.Errorf("after failed Update: %+v", c)
	}
	for _, name := range []string{"anthropic", "chatgpt"} {
		if err := s.Delete(ctx, name); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Get(ctx, name); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get after Delete = %v", err)
		}
	}
	if names, err := s.Names(); err != nil || len(names) != 0 {
		t.Errorf("Names after Delete = %v, %v", names, err)
	}
}

func TestFileStore(t *testing.T) {
	dir := t.TempDir()
	s := OpenFile(dir)
	contract(t, s)
	if err := s.Put(t.Context(), "x", Credential{Key: "secret"}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, "credentials.json"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("credentials.json mode = %v, %v; want 0600", st.Mode().Perm(), err)
	}
	// A file others can read is refused.
	if err := os.Chmod(filepath.Join(dir, "credentials.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(t.Context(), "x"); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("Get from 0644 file = %v", err)
	}
}

// Concurrent Updates from many writers lose nothing: every one holds the lock.
func TestFileStoreLock(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	if err := OpenFile(dir).Put(ctx, "n", Credential{Model: ""}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			_, err := OpenFile(dir).Update(ctx, "n", func(c Credential) (Credential, error) {
				c.Model += "x"
				return c, nil
			})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if c, _ := OpenFile(dir).Get(ctx, "n"); len(c.Model) != 20 {
		t.Errorf("Model = %q, want 20 x", c.Model)
	}
	// A held lock makes a writer wait until its context ends.
	unlock, err := lockFile(ctx, filepath.Join(dir, "credentials.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := OpenFile(dir).Put(short, "n", Credential{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Put while locked = %v, want deadline exceeded", err)
	}
}

// The keychain backend writes real items, under a throwaway service name,
// so it runs only when asked: TOPICTREE_TEST_KEYCHAIN=1.
func TestKeychainStore(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Getenv("TOPICTREE_TEST_KEYCHAIN") != "1" {
		t.Skip("set TOPICTREE_TEST_KEYCHAIN=1 on macOS to run against the login keychain")
	}
	service := "topictree-test-" + time.Now().Format("150405.000000")
	s, err := Open(t.TempDir(), "keychain", service)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, n := range []string{"anthropic", "chatgpt", "x"} {
			_ = s.delete(context.Background(), n)
		}
	})
	contract(t, s)
}

func TestOpen(t *testing.T) {
	if _, err := Open(t.TempDir(), "bogus", ""); err == nil {
		t.Error("Open(bogus): no error")
	}
	s, err := Open(t.TempDir(), "file", "")
	if err != nil || !strings.HasPrefix(s.Backend(), "file ") {
		t.Errorf("Open(file) = %v, %v", s, err)
	}
}
