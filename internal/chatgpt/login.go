package chatgpt

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/asheswook/topictree/internal/auth"
)

// AgentName is shown on the consent page of a first sign-in.
const AgentName = "topictree"

// Login signs in with ChatGPT and stores the result under Name in s. It
// listens on 127.0.0.1 (a random port) for the callback, calls open with the
// authorization URL (to open a browser or print it), and waits at most five
// minutes or until ctx ends. A first login uses the dynamic client and
// receives the issued oaiapp_ client in the callback; later logins reuse the
// issued client, the subject and the ext_agent_host_id, and must sign in as
// the same account.
func Login(ctx context.Context, c *Client, s *auth.Store, open func(authorizeURL string) error) (auth.OAuth, error) {
	var reg *auth.OAuth
	var idHint string
	textJSON := false
	if cred, err := s.Get(ctx, Name); err == nil && cred.OAuth != nil {
		reg, idHint, textJSON = cred.OAuth, cred.OAuth.IDToken, cred.TextJSON
	} else if err != nil && !errors.Is(err, auth.ErrNotFound) {
		return auth.OAuth{}, err
	}
	if reg == nil {
		if cred, err := s.Get(ctx, RegistrationName); err == nil && cred.OAuth != nil {
			reg = cred.OAuth
		} else if err != nil && !errors.Is(err, auth.ErrNotFound) {
			return auth.OAuth{}, err
		}
	}
	host := newHostID()
	clientID := dynamicClient
	if reg != nil {
		host, clientID = reg.ExtAgentHostID, reg.ClientID
	}

	state, nonce := random(32), random(32)
	verifier, challenge := pkce()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return auth.OAuth{}, fmt.Errorf("chatgpt: callback listener: %w", err)
	}
	redirect := "http://" + ln.Addr().String() + "/auth/callback"
	got := make(chan url.Values, 1)
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if r.URL.Path != "/auth/callback" || q.Get("state") != state {
				http.Error(w, "Invalid callback", http.StatusBadRequest)
				return
			}
			select {
			case got <- q:
			default: // a repeated callback; the first one counts
			}
			_, _ = w.Write([]byte("Sign-in received. You may close this window and return to topictree.\n")) // the browser may be gone
		}),
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.Serve(ln) // returns ErrServerClosed after Close below
	}()
	defer func() {
		// Shutdown, not Close: the handler hands the callback over before it
		// writes its page, so Close could cut the browser's response.
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx) // nothing to report: the callback is done or abandoned
		<-served
	}()

	q := url.Values{
		"client_id": {clientID}, "ext_agent_host_id": {host}, "response_type": {"code"},
		"redirect_uri": {redirect}, "scope": {Scope}, "resource": {Resource},
		"state": {state}, "nonce": {nonce}, "code_challenge_method": {"S256"}, "code_challenge": {challenge},
	}
	if idHint != "" {
		q.Set("id_token_hint", idHint)
	} else {
		q.Set("agent_name_hint", AgentName)
	}
	if err := open(c.issuer() + "/api/accounts/authorize?" + q.Encode()); err != nil {
		return auth.OAuth{}, err
	}

	wait, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	var cb url.Values
	select {
	case cb = <-got:
	case <-wait.Done():
		if ctx.Err() != nil {
			return auth.OAuth{}, &Error{Code: "login_interrupted", Err: ctx.Err()}
		}
		return auth.OAuth{}, &Error{Code: "login_timeout"}
	}
	if cb.Has("error") {
		return auth.OAuth{}, &Error{Code: "login_denied", Err: errors.New(cb.Get("error"))}
	}
	issued := cb.Get("client_id")
	if issued == "" && reg != nil {
		issued = reg.ClientID
	}
	code := cb.Get("code")
	if issued == "" || issued == dynamicClient || code == "" || (reg != nil && issued != reg.ClientID) {
		return auth.OAuth{}, &Error{Code: "invalid_registration"}
	}
	tok, err := c.token(ctx, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {issued}, "code": {code},
		"code_verifier": {verifier}, "redirect_uri": {redirect}, "resource": {Resource},
	})
	if err != nil {
		return auth.OAuth{}, &Error{Code: "token_exchange_failed", Err: err}
	}
	if tok.IDToken == "" {
		return auth.OAuth{}, &Error{Code: "missing_identity"}
	}
	claims, err := c.verifyIDToken(ctx, tok.IDToken, issued)
	if err != nil {
		return auth.OAuth{}, &Error{Code: "identity_invalid", Err: err}
	}
	if claims.Nonce != nonce || (reg != nil && reg.Subject != "" && reg.Subject != claims.Subject) {
		return auth.OAuth{}, &Error{Code: "identity_mismatch"}
	}
	scopes := strings.Fields(tok.Scope)
	if !slices.Contains(scopes, ScopeDirect) {
		return auth.OAuth{}, &Error{Code: "chatgpt_plan_scope_missing"}
	}
	o := auth.OAuth{
		Issuer: c.issuer(), Subject: claims.Subject, ClientID: issued, ExtAgentHostID: host,
		IDToken: tok.IDToken, AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken,
		ExpiresAt: c.now().Add(time.Duration(tok.ExpiresIn * float64(time.Second))), Scopes: scopes,
	}
	// Settings of an earlier sign-in (the probe's TextJSON) are kept.
	if err := s.Put(ctx, Name, auth.Credential{OAuth: &o, TextJSON: textJSON, Connected: c.now()}); err != nil {
		return auth.OAuth{}, err
	}
	if err := s.Delete(ctx, RegistrationName); err != nil && !errors.Is(err, auth.ErrNotFound) {
		return auth.OAuth{}, err
	}
	return o, nil
}

// Email returns the email claim of o's id_token without verifying it (it
// was verified when stored); "" when there is none.
func Email(o auth.OAuth) string {
	parts := strings.Split(o.IDToken, ".")
	if len(parts) != 3 {
		return ""
	}
	var claims idClaims
	if decodeSegment(parts[1], &claims) != nil {
		return ""
	}
	return claims.Email
}
