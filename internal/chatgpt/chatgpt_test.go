package chatgpt

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asheswook/topictree/internal/auth"
)

// issuer is a fake auth.openai.com: authorize (driven by the test through
// open), token, JWKS, discovery and revocation.
type issuer struct {
	t    *testing.T
	srv  *httptest.Server
	key  *rsa.PrivateKey
	now  time.Time
	mu   sync.Mutex
	subj string
	// scope is returned by the token endpoint.
	scope string
	// codes maps an issued code to the authorize request it answers.
	codes   map[string]url.Values
	refresh atomic.Int32
	revoked atomic.Int32
	// tokenForm is the last token request.
	tokenForm url.Values
}

func newIssuer(t *testing.T) *issuer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	is := &issuer{t: t, key: key, now: time.Now(), subj: "user-1", scope: Scope, codes: map[string]url.Values{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"revocation_endpoint": is.srv.URL + "/oauth/revoke"})
	})
	mux.HandleFunc("POST /oauth/revoke", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("token") == "" || r.FormValue("client_id") != "oaiapp_1" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		is.revoked.Add(1)
	})
	mux.HandleFunc("POST /api/accounts/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		is.mu.Lock()
		defer is.mu.Unlock()
		is.tokenForm = r.PostForm
		if r.PostForm.Get("resource") != Resource {
			http.Error(w, "resource", http.StatusBadRequest)
			return
		}
		nonce := ""
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			auth, ok := is.codes[r.PostForm.Get("code")]
			sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
			if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != auth.Get("code_challenge") || r.PostForm.Get("redirect_uri") != auth.Get("redirect_uri") || r.PostForm.Get("client_id") != "oaiapp_1" {
				http.Error(w, "invalid_grant", http.StatusBadRequest)
				return
			}
			nonce = auth.Get("nonce")
		case "refresh_token":
			is.refresh.Add(1)
			if r.PostForm.Get("refresh_token") == "" {
				http.Error(w, "invalid_grant", http.StatusBadRequest)
				return
			}
		}
		n := is.refresh.Load()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "access-" + string(rune('0'+n)), "refresh_token": "refresh-" + string(rune('0'+n)),
			"id_token": is.idToken(is.subj, "oaiapp_1", nonce), "expires_in": 3600, "scope": is.scope, "token_type": "Bearer",
		})
	})
	is.srv = httptest.NewServer(mux)
	t.Cleanup(is.srv.Close)
	return is
}

func (is *issuer) idToken(sub, aud, nonce string) string {
	seg := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	head := seg(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	body := seg(map[string]any{"iss": is.srv.URL, "sub": sub, "aud": aud, "exp": is.now.Add(time.Hour).Unix(), "nonce": nonce, "email": "u@example.com"})
	sum := sha256.Sum256([]byte(head + "." + body))
	sig, err := rsa.SignPKCS1v15(rand.Reader, is.key, crypto.SHA256, sum[:])
	if err != nil {
		is.t.Fatal(err)
	}
	return head + "." + body + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// browser plays the user: it checks the authorize URL, then calls the
// loopback redirect as the issuer would. extra is added to the callback.
func (is *issuer) browser(t *testing.T, check func(url.Values), extra url.Values) func(string) error {
	return func(authorize string) error {
		u, err := url.Parse(authorize)
		if err != nil {
			return err
		}
		q := u.Query()
		if u.Path != "/api/accounts/authorize" {
			t.Errorf("authorize path = %s", u.Path)
		}
		if check != nil {
			check(q)
		}
		code := "code-" + q.Get("state")[:8]
		is.mu.Lock()
		is.codes[code] = q
		is.mu.Unlock()
		cb := url.Values{"state": {q.Get("state")}, "code": {code}, "client_id": {"oaiapp_1"}}
		for k, v := range extra {
			cb[k] = v
		}
		go func() {
			resp, err := http.Get(q.Get("redirect_uri") + "?" + cb.Encode())
			if err != nil {
				t.Errorf("callback: %v", err)
				return
			}
			resp.Body.Close()
		}()
		return nil
	}
}

func TestLoginRefreshLogout(t *testing.T) {
	is := newIssuer(t)
	ctx := t.Context()
	store := auth.OpenFile(t.TempDir())
	now := is.now
	c := &Client{Issuer: is.srv.URL, HTTP: is.srv.Client(), Now: func() time.Time { return now }}

	o, err := Login(ctx, c, store, is.browser(t, func(q url.Values) {
		for k, want := range map[string]string{
			"client_id": "dynamic_agent_client", "response_type": "code", "scope": Scope, "resource": Resource,
			"code_challenge_method": "S256", "agent_name_hint": AgentName,
		} {
			if got := q.Get(k); got != want {
				t.Errorf("authorize %s = %q, want %q", k, got, want)
			}
		}
		if !strings.HasPrefix(q.Get("ext_agent_host_id"), "urn:uuid:") || q.Get("nonce") == "" || len(q.Get("state")) < 40 {
			t.Errorf("authorize query = %v", q)
		}
		if r := q.Get("redirect_uri"); !strings.HasPrefix(r, "http://127.0.0.1:") || !strings.HasSuffix(r, "/auth/callback") {
			t.Errorf("redirect_uri = %s", r)
		}
	}, nil))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if o.ClientID != "oaiapp_1" || o.Subject != "user-1" || o.AccessToken != "access-0" || Email(o) != "u@example.com" {
		t.Errorf("Login = %+v", o)
	}
	stored, err := store.Get(ctx, Name)
	if err != nil || stored.OAuth.RefreshToken != "refresh-0" {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	host := stored.OAuth.ExtAgentHostID

	// Tokens hands out the stored token until a minute before expiry, then
	// refreshes once, even with concurrent callers.
	tokens := &Tokens{Client: c, Store: store}
	if tok, err := tokens.Access(ctx); err != nil || tok != "access-0" || is.refresh.Load() != 0 {
		t.Fatalf("Access = %q, %v (refreshes %d)", tok, err, is.refresh.Load())
	}
	now = now.Add(59*time.Minute + 30*time.Second)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if tok, err := tokens.Access(ctx); err != nil || tok != "access-1" {
				t.Errorf("Access after expiry = %q, %v", tok, err)
			}
		})
	}
	wg.Wait()
	if n := is.refresh.Load(); n != 1 {
		t.Errorf("%d refreshes, want 1", n)
	}
	if f := is.tokenForm; f.Get("grant_type") != "refresh_token" || f.Get("refresh_token") != "refresh-0" || f.Get("client_id") != "oaiapp_1" {
		t.Errorf("refresh form = %v", f)
	}
	// Another process (a fresh Tokens) sees the refreshed credential without refreshing.
	if tok, err := (&Tokens{Client: c, Store: store}).Access(ctx); err != nil || tok != "access-1" || is.refresh.Load() != 1 {
		t.Errorf("second Tokens = %q, %v", tok, err)
	}

	// A second login reuses the issued client and host id and sends the id_token hint.
	if _, err := Login(ctx, c, store, is.browser(t, func(q url.Values) {
		if q.Get("client_id") != "oaiapp_1" || q.Get("ext_agent_host_id") != host || q.Get("id_token_hint") == "" || q.Has("agent_name_hint") {
			t.Errorf("re-login authorize = %v", q)
		}
	}, nil)); err != nil {
		t.Fatalf("re-login: %v", err)
	}

	// Logout revokes, keeps the registration and removes the sign-in.
	revoked, err := Logout(ctx, c, store)
	if err != nil || !revoked || is.revoked.Load() != 1 {
		t.Fatalf("Logout = %v, %v (revocations %d)", revoked, err, is.revoked.Load())
	}
	if _, err := store.Get(ctx, Name); !errors.Is(err, auth.ErrNotFound) {
		t.Errorf("after Logout: %v", err)
	}
	if reg, err := store.Get(ctx, RegistrationName); err != nil || reg.OAuth.ClientID != "oaiapp_1" || reg.OAuth.AccessToken != "" || reg.OAuth.RefreshToken != "" {
		t.Errorf("registration = %+v, %v", reg, err)
	}
	if _, err := (&Tokens{Client: c, Store: store}).Access(ctx); err == nil {
		t.Error("Access after Logout: no error")
	}
	// The next login, from the registration, uses the issued client.
	if _, err := Login(ctx, c, store, is.browser(t, func(q url.Values) {
		if q.Get("client_id") != "oaiapp_1" || q.Get("ext_agent_host_id") != host {
			t.Errorf("login after logout authorize = %v", q)
		}
	}, nil)); err != nil {
		t.Fatalf("login after logout: %v", err)
	}
	if _, err := store.Get(ctx, RegistrationName); !errors.Is(err, auth.ErrNotFound) {
		t.Errorf("registration after login = %v, want removed", err)
	}
}

func TestLoginFailures(t *testing.T) {
	tests := []struct {
		name  string
		setup func(is *issuer)
		extra url.Values
		code  string
	}{
		{"denied", nil, url.Values{"error": {"access_denied"}}, "login_denied"},
		{"no issued client", nil, url.Values{"client_id": {"dynamic_agent_client"}}, "invalid_registration"},
		{"no plan scope", func(is *issuer) { is.scope = "openid profile" }, nil, "chatgpt_plan_scope_missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := newIssuer(t)
			if tt.setup != nil {
				tt.setup(is)
			}
			store := auth.OpenFile(t.TempDir())
			c := &Client{Issuer: is.srv.URL, HTTP: is.srv.Client()}
			_, err := Login(t.Context(), c, store, is.browser(t, nil, tt.extra))
			if e, ok := errors.AsType[*Error](err); !ok || e.Code != tt.code {
				t.Errorf("Login = %v, want code %s", err, tt.code)
			}
			if _, err := store.Get(t.Context(), Name); !errors.Is(err, auth.ErrNotFound) {
				t.Errorf("a failed login stored a credential: %v", err)
			}
		})
	}
	// ctx ends while waiting for the browser: cancellation stays visible.
	is := newIssuer(t)
	ctx, cancel := context.WithCancel(t.Context())
	_, err := Login(ctx, &Client{Issuer: is.srv.URL, HTTP: is.srv.Client()}, auth.OpenFile(t.TempDir()), func(string) error {
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled Login = %v", err)
	}
}

func TestIDToken(t *testing.T) {
	is := newIssuer(t)
	c := &Client{Issuer: is.srv.URL, HTTP: is.srv.Client(), Now: func() time.Time { return is.now }}
	ctx := t.Context()
	good := is.idToken("u", "oaiapp_1", "n")
	if claims, err := c.verifyIDToken(ctx, good, "oaiapp_1"); err != nil || claims.Subject != "u" || claims.Nonce != "n" {
		t.Fatalf("verify good = %+v, %v", claims, err)
	}
	parts := strings.Split(good, ".")
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	forged := &issuer{t: t, srv: is.srv, key: other, now: is.now}
	for name, tok := range map[string]string{
		"wrong audience": is.idToken("u", "someone-else", "n"),
		"tampered":       parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"`+is.srv.URL+`","sub":"evil","aud":"oaiapp_1","exp":9999999999}`)) + "." + parts[2],
		"other key":      forged.idToken("u", "oaiapp_1", "n"),
		"not a jws":      "abc",
	} {
		if _, err := c.verifyIDToken(ctx, tok, "oaiapp_1"); err == nil {
			t.Errorf("%s: verified", name)
		}
	}
	late := &Client{Issuer: is.srv.URL, HTTP: is.srv.Client(), Now: func() time.Time { return is.now.Add(2 * time.Hour) }}
	if _, err := late.verifyIDToken(ctx, good, "oaiapp_1"); err == nil {
		t.Error("expired: verified")
	}
}
