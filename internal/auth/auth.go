// Package auth keeps the credentials of the model providers topictree is
// connected to: in the macOS keychain (/usr/bin/security), in the Secret
// Service on Linux (secret-tool), or else in a 0600 JSON file. Every write
// holds an advisory lock on a file next to the store, so a token refresh in
// topictree serve and a login in another process do not overwrite each other.
package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// ErrNotFound is returned when no credential is stored under a name.
var ErrNotFound = errors.New("auth: not connected")

// Credential is what one provider needs. Which fields are set depends on the
// provider; the secret ones are Key, ManagementKey and OAuth.
type Credential struct {
	// Key is an API key, a proxy client key or a Cloudflare API token.
	Key string `json:"key,omitempty"`
	// ManagementKey is a CLIProxyAPI management key.
	ManagementKey string `json:"management_key,omitempty"`
	// URL is a CLIProxyAPI base URL (scheme, host and port).
	URL string `json:"url,omitempty"`
	// Account is a Cloudflare account id; AccountName its name.
	Account     string `json:"account,omitempty"`
	AccountName string `json:"account_name,omitempty"`
	// Model is the growth model chosen at login; API is the request shape
	// it takes, "responses" or "messages" (CLIProxyAPI).
	Model string `json:"model,omitempty"`
	API   string `json:"api,omitempty"`
	// Binary is the absolute path of an agent CLI (claude).
	Binary string `json:"binary,omitempty"`
	// TextJSON records that the route cannot force a function call, so
	// structured answers are asked for as JSON text (login chatgpt --probe).
	TextJSON bool `json:"text_json,omitempty"`
	// OAuth is a signed-in account (Sign in with ChatGPT).
	OAuth *OAuth `json:"oauth,omitempty"`
	// Connected is when the credential was stored.
	Connected time.Time `json:"connected"`
}

// OAuth is an OpenID Connect sign-in. A registration (no tokens) is kept
// after logout so that the next login reuses the issued client.
type OAuth struct {
	Issuer         string    `json:"issuer"`
	Subject        string    `json:"subject"`
	ClientID       string    `json:"client_id"`
	ExtAgentHostID string    `json:"ext_agent_host_id"`
	IDToken        string    `json:"id_token,omitempty"`
	AccessToken    string    `json:"access_token,omitempty"`
	RefreshToken   string    `json:"refresh_token,omitempty"`
	ExpiresAt      time.Time `json:"expires_at"`
	Scopes         []string  `json:"scopes,omitempty"`
}

// backend is where a Store keeps its secrets.
type backend int

const (
	fileBackend backend = iota
	keychainBackend
	secretToolBackend
)

func (b backend) String() string {
	switch b {
	case keychainBackend:
		return "macOS keychain"
	case secretToolBackend:
		return "Secret Service (secret-tool)"
	}
	return "file"
}

// Store is a credential store. Its methods are safe for concurrent use by
// several processes.
type Store struct {
	backend backend
	// dir holds credentials.json (file backend) and credentials.lock.
	dir string
	// service is the keychain or Secret Service service name.
	service string
	// tool is the path of security or secret-tool.
	tool string
}

// DefaultService is the keychain service name credentials are stored under;
// the account is the provider name.
const DefaultService = "topictree"

// OpenFile returns the store kept in dir/credentials.json.
func OpenFile(dir string) *Store {
	return &Store{backend: fileBackend, dir: dir}
}

// Open returns the platform's store: the keychain on macOS, secret-tool on
// Linux when it is installed, else the file in dir. kind forces one:
// "keychain", "secret-tool" or "file"; "" picks. service names the keychain
// or Secret Service entries ("" means DefaultService). The lock file is in
// dir for every backend.
func Open(dir, kind, service string) (*Store, error) {
	if service == "" {
		service = DefaultService
	}
	s := &Store{dir: dir, service: service}
	switch kind {
	case "file":
		return s, nil
	case "keychain":
		if _, err := os.Stat("/usr/bin/security"); err != nil {
			return nil, fmt.Errorf("auth: keychain: %w", err)
		}
		s.backend, s.tool = keychainBackend, "/usr/bin/security"
		return s, nil
	case "secret-tool":
		p, err := exec.LookPath("secret-tool")
		if err != nil {
			return nil, fmt.Errorf("auth: %w", err)
		}
		s.backend, s.tool = secretToolBackend, p
		return s, nil
	case "":
	default:
		return nil, fmt.Errorf("auth: credential store %q: want keychain, secret-tool or file", kind)
	}
	switch runtime.GOOS {
	case "darwin":
		if _, err := os.Stat("/usr/bin/security"); err == nil {
			s.backend, s.tool = keychainBackend, "/usr/bin/security"
		}
	case "linux":
		if p, err := exec.LookPath("secret-tool"); err == nil {
			s.backend, s.tool = secretToolBackend, p
		}
	}
	return s, nil
}

// Backend names where the store keeps secrets.
func (s *Store) Backend() string {
	if s.backend == fileBackend {
		return "file " + filepath.Join(s.dir, "credentials.json")
	}
	return s.backend.String()
}

// Get returns the credential stored under name, or ErrNotFound.
func (s *Store) Get(ctx context.Context, name string) (Credential, error) {
	switch s.backend {
	case keychainBackend:
		return s.keychainGet(ctx, name)
	case secretToolBackend:
		return s.secretToolGet(ctx, name)
	}
	return s.fileGet(name)
}

// Put stores c under name, replacing what was there.
func (s *Store) Put(ctx context.Context, name string, c Credential) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return s.put(ctx, name, c)
}

// Delete removes the credential stored under name. It returns ErrNotFound
// when there is none.
func (s *Store) Delete(ctx context.Context, name string) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := s.Get(ctx, name); err != nil {
		return err
	}
	return s.delete(ctx, name)
}

// Update reads the credential under name, passes it to fn and stores what fn
// returns, all under the store's lock; it returns the stored credential. An
// error from fn is returned as it is and nothing is written. When fn returns
// its argument unchanged (by ==-comparable fields and the same OAuth
// pointer), nothing is written either.
func (s *Store) Update(ctx context.Context, name string, fn func(Credential) (Credential, error)) (Credential, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return Credential{}, err
	}
	defer unlock()
	old, err := s.Get(ctx, name)
	if err != nil {
		return Credential{}, err
	}
	next, err := fn(old)
	if err != nil {
		return Credential{}, err
	}
	if next == old {
		return old, nil
	}
	return next, s.put(ctx, name, next)
}

func (s *Store) put(ctx context.Context, name string, c Credential) error {
	switch s.backend {
	case keychainBackend:
		return s.keychainPut(ctx, name, c)
	case secretToolBackend:
		return s.secretToolPut(ctx, name, c)
	}
	return s.filePut(name, &c)
}

func (s *Store) delete(ctx context.Context, name string) error {
	switch s.backend {
	case keychainBackend:
		return s.keychainDelete(ctx, name)
	case secretToolBackend:
		return s.secretToolDelete(ctx, name)
	}
	return s.filePut(name, nil)
}

// lock takes the store's advisory lock, polling until ctx ends.
func (s *Store) lock(ctx context.Context) (unlock func(), err error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	return lockFile(ctx, filepath.Join(s.dir, "credentials.lock"))
}
