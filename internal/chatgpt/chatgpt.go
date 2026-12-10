// Package chatgpt implements OpenAI's Sign in with ChatGPT for local apps
// (SIWC): a browser sign-in with PKCE and a loopback callback that issues
// an OAuth client of its own (oaiapp_…) and tokens that call
// api.openai.com/v1 under the user's ChatGPT plan. It follows Cracker's
// packages/provider login.ts, credentials.ts and account.ts.
//
// Login signs in, Tokens hands out access tokens and refreshes them a minute
// before they expire, and Revoke signs out. Credentials live in an
// auth.Store: the sign-in under "chatgpt", and after a logout the issued
// client alone under "chatgpt.registration", so the next login reuses it.
package chatgpt

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/asheswook/topictree/internal/auth"
)

// Store names.
const (
	Name             = "chatgpt"
	RegistrationName = "chatgpt.registration"
)

// Protocol constants (OpenAI's SIWC documentation; Cracker login.ts).
const (
	DefaultIssuer = "https://auth.openai.com"
	// Resource is the API the tokens are for.
	Resource = "https://api.openai.com/v1"
	// Scope is requested at login. ScopeDirect is the scope that lets the
	// token call the API under the ChatGPT plan; without it there is no
	// point in keeping the sign-in.
	Scope       = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
	ScopeDirect = "chatgpt.tokens.use.direct"
	// dynamicClient is the client id of the first authorization request;
	// the callback carries the client issued for this app.
	dynamicClient = "dynamic_agent_client"
	// refreshSkew is how long before expiry a token is refreshed.
	refreshSkew = time.Minute
	// loginTimeout bounds the browser part of Login.
	loginTimeout = 5 * time.Minute
)

// Error is a sign-in failure the user can act on; Code is Cracker's
// CredentialError code (login_denied, identity_mismatch, …).
type Error struct {
	Code string
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return "chatgpt: " + e.Code + ": " + e.Err.Error()
	}
	return "chatgpt: " + e.Code
}

func (e *Error) Unwrap() error { return e.Err }

// Client talks to the issuer. The zero value uses auth.openai.com and
// http.DefaultClient.
type Client struct {
	// Issuer is the OpenID issuer URL; "" means DefaultIssuer.
	Issuer string
	HTTP   *http.Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (c *Client) issuer() string {
	if c.Issuer == "" {
		return DefaultIssuer
	}
	return strings.TrimSuffix(c.Issuer, "/")
}

func (c *Client) http() *http.Client {
	if c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}

func (c *Client) now() time.Time {
	if c.Now == nil {
		return time.Now()
	}
	return c.Now()
}

// tokenResponse is the token endpoint's answer.
type tokenResponse struct {
	AccessToken  string  `json:"access_token"`
	RefreshToken string  `json:"refresh_token"`
	IDToken      string  `json:"id_token"`
	ExpiresIn    float64 `json:"expires_in"`
	Scope        string  `json:"scope"`
	TokenType    string  `json:"token_type"`
}

func (t tokenResponse) check() error {
	if t.AccessToken == "" || t.RefreshToken == "" || t.ExpiresIn <= 0 || !strings.EqualFold(t.TokenType, "Bearer") {
		return errors.New("token response is missing fields")
	}
	return nil
}

// token posts form to the token endpoint.
func (c *Client) token(ctx context.Context, form url.Values) (tokenResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.issuer()+"/api/accounts/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Accept", "application/json")
	resp, err := c.http().Do(r)
	if err != nil {
		return tokenResponse{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return tokenResponse{}, err
	}
	if resp.StatusCode/100 != 2 {
		return tokenResponse{}, fmt.Errorf("token endpoint: HTTP %d: %.300s", resp.StatusCode, data)
	}
	var t tokenResponse
	if err := json.Unmarshal(data, &t); err != nil {
		return tokenResponse{}, fmt.Errorf("token endpoint: %w", err)
	}
	return t, t.check()
}

// getJSON GETs url into out.
func (c *Client) getJSON(ctx context.Context, u string, out any) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.http().Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("GET %s: HTTP %d", u, resp.StatusCode)
	}
	return json.Unmarshal(data, out)
}

// random returns n bytes from crypto/rand, base64url encoded.
func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails (Go ≥ 1.24)
	return base64.RawURLEncoding.EncodeToString(b)
}

func newHostID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // see random
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Tokens hands out access tokens for the sign-in stored under Name in
// Store, refreshing them under the store's lock a minute before they
// expire. It is safe for concurrent use; one refresh runs at a time.
type Tokens struct {
	Client *Client
	Store  *auth.Store

	mu     sync.Mutex
	cached *auth.OAuth
}

// Access returns a valid access token.
func (t *Tokens) Access(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.Client
	if c == nil {
		c = &Client{}
	}
	if t.cached != nil && t.cached.ExpiresAt.After(c.now().Add(refreshSkew)) {
		return t.cached.AccessToken, nil
	}
	cred, err := t.Store.Update(ctx, Name, func(cred auth.Credential) (auth.Credential, error) {
		o := cred.OAuth
		if o == nil || o.RefreshToken == "" {
			return cred, &Error{Code: "not_signed_in"}
		}
		if !slices.Contains(o.Scopes, ScopeDirect) {
			return cred, &Error{Code: "chatgpt_plan_scope_missing"}
		}
		if o.ExpiresAt.After(c.now().Add(refreshSkew)) {
			return cred, nil // another process refreshed it
		}
		next, err := c.refresh(ctx, *o)
		if err != nil {
			return cred, err
		}
		cred.OAuth = &next
		return cred, nil
	})
	if errors.Is(err, auth.ErrNotFound) {
		return "", &Error{Code: "not_signed_in", Err: err}
	}
	if err != nil {
		return "", err
	}
	t.cached = cred.OAuth
	return cred.OAuth.AccessToken, nil
}

// refresh exchanges o's refresh token. A new id_token must name the same
// subject.
func (c *Client) refresh(ctx context.Context, o auth.OAuth) (auth.OAuth, error) {
	tok, err := c.token(ctx, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {o.ClientID},
		"refresh_token": {o.RefreshToken}, "resource": {Resource},
	})
	if err != nil {
		return o, &Error{Code: "refresh_failed", Err: err}
	}
	if tok.IDToken != "" {
		claims, err := c.verifyIDToken(ctx, tok.IDToken, o.ClientID)
		if err != nil {
			return o, &Error{Code: "refresh_identity_invalid", Err: err}
		}
		if claims.Subject != o.Subject {
			return o, &Error{Code: "refresh_identity_mismatch"}
		}
		o.IDToken = tok.IDToken
	}
	o.AccessToken, o.RefreshToken = tok.AccessToken, tok.RefreshToken
	o.ExpiresAt = c.now().Add(time.Duration(tok.ExpiresIn * float64(time.Second)))
	o.Scopes = strings.Fields(tok.Scope)
	if !slices.Contains(o.Scopes, ScopeDirect) {
		return o, &Error{Code: "chatgpt_plan_scope_missing"}
	}
	return o, nil
}

// Revoke revokes o's refresh token at the issuer's revocation endpoint (from
// its discovery document), trying three times on server errors. It reports
// whether the issuer confirmed.
func (c *Client) Revoke(ctx context.Context, o auth.OAuth) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var meta struct {
		RevocationEndpoint string `json:"revocation_endpoint"`
	}
	if err := c.getJSON(ctx, c.issuer()+"/.well-known/openid-configuration", &meta); err != nil {
		return false, fmt.Errorf("chatgpt: revoke: %w", err)
	}
	endpoint, err := url.Parse(meta.RevocationEndpoint)
	issuer, _ := url.Parse(c.issuer()) // issuer() is a URL we were configured with
	if err != nil || endpoint.Scheme != issuer.Scheme || endpoint.Host != issuer.Host {
		return false, fmt.Errorf("chatgpt: revoke: endpoint %q is not on the issuer", meta.RevocationEndpoint)
	}
	form := url.Values{"token": {o.RefreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {o.ClientID}}
	var last error
	for attempt := range 3 {
		if attempt > 0 {
			t := time.NewTimer(time.Duration(attempt) * 250 * time.Millisecond)
			select {
			case <-ctx.Done():
				t.Stop()
				return false, fmt.Errorf("chatgpt: revoke: %w", ctx.Err())
			case <-t.C:
			}
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), strings.NewReader(form.Encode()))
		if err != nil {
			return false, err
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := c.http().Do(r)
		if err != nil {
			last = err
			continue
		}
		resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			return true, nil
		}
		last = fmt.Errorf("HTTP %d", resp.StatusCode)
		if resp.StatusCode < 500 {
			break
		}
	}
	return false, fmt.Errorf("chatgpt: revoke: %w", last)
}

// Logout revokes the stored sign-in (best effort: a failed revocation is
// reported in revoked, not as an error), keeps its registration so the next
// login reuses the issued client, and deletes it.
func Logout(ctx context.Context, c *Client, s *auth.Store) (revoked bool, err error) {
	cred, err := s.Get(ctx, Name)
	if err != nil {
		return false, err
	}
	if o := cred.OAuth; o != nil {
		reg := auth.OAuth{Issuer: o.Issuer, Subject: o.Subject, ClientID: o.ClientID, ExtAgentHostID: o.ExtAgentHostID}
		if err := s.Put(ctx, RegistrationName, auth.Credential{OAuth: &reg, Connected: cred.Connected}); err != nil {
			return false, err
		}
		if o.RefreshToken != "" {
			revoked, _ = c.Revoke(ctx, *o) // reported through revoked
		}
	}
	return revoked, s.Delete(ctx, Name)
}

// pkce returns a verifier and its S256 challenge.
func pkce() (verifier, challenge string) {
	verifier = random(48)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}
