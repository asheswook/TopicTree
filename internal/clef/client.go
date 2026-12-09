package clef

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/tree"
)

// DefaultBaseURL is the Cloudflare API root.
const DefaultBaseURL = "https://api.cloudflare.com/client/v4"

// Client runs Clef on Workers AI over its REST API
// (POST {BaseURL}/accounts/{Account}/ai/run/@cf/cloudflare/clef).
type Client struct {
	// Account is the Cloudflare account id; Token is an API token allowed to
	// run Workers AI.
	Account, Token string
	// BaseURL defaults to DefaultBaseURL.
	BaseURL string
	// HTTP defaults to http.DefaultClient. Each call has its own
	// tree.ClefTimeoutMS timeout.
	HTTP *http.Client
}

// ErrUnavailable is returned when the Clef call fails, times out or its answer
// is invalid (upstream DomainError clef_unavailable). The answer errors
// ErrInvalidAnswer and ErrInvalidChoice are wrapped too.
var ErrUnavailable = errors.New(Code)

// Judge checks req (CheckRequest), sends Body(req) to Clef with an 8 s
// timeout and validates the answer with ParseAnswer. MS is the duration of the call. When ctx ends, the error
// satisfies errors.Is(err, ctx.Err()).
func (c *Client) Judge(ctx context.Context, req tree.ClefRequest) (tree.ClefRaw, error) {
	if err := CheckRequest(req); err != nil {
		return tree.ClefRaw{}, err
	}
	body, err := Body(req)
	if err != nil {
		return tree.ClefRaw{}, fmt.Errorf("clef: body: %w", err)
	}
	start := time.Now()
	data, err := RunModel(ctx, c.HTTP, c.base(), c.Account, c.Token, "@cf/cloudflare/clef", body, tree.ClefTimeoutMS*time.Millisecond)
	if err != nil {
		if ctx.Err() != nil {
			return tree.ClefRaw{}, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
		}
		return tree.ClefRaw{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	ms := float64(time.Since(start).Nanoseconds()) / 1e6
	raw, err := ParseAnswer(data, req)
	if err != nil {
		return tree.ClefRaw{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	raw.MS = ms
	return raw, nil
}

func (c *Client) base() string {
	if c.BaseURL != "" {
		return c.BaseURL
	}
	return DefaultBaseURL
}

// RunModel posts body to a Workers AI model and returns the "result" member
// of the response envelope ({"result":…,"success":true}). The call is
// bounded by timeout as well as ctx.
func RunModel(ctx context.Context, client *http.Client, base, account, token, model string, body []byte, timeout time.Duration) ([]byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	endpoint := base + "/accounts/" + url.PathEscape(account) + "/ai/run/" + model
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("workers ai %s: HTTP %d: %.200s", model, resp.StatusCode, data)
	}
	return Result(data)
}

// Result extracts "result" from a Workers AI envelope.
func Result(data []byte) ([]byte, error) {
	root, err := object(data)
	if err != nil {
		return nil, fmt.Errorf("workers ai envelope: %w", err)
	}
	var ok bool
	if err := value(root["success"], &ok); err != nil || !ok {
		return nil, fmt.Errorf("workers ai envelope: success is not true")
	}
	result, present := root["result"]
	if !present {
		return nil, errors.New("workers ai envelope: no result")
	}
	return result, nil
}

var optionPattern = regexp.MustCompile(`^context_[0-9]{1,2}$`)

// CheckRequest validates req like the upstream route's ClefRequest.parse
// (failures wrap tree.ErrSchema): incoming 1..12000 UTF-16 units, at most 6
// recent turns (role 1..32, text at most 1200), 1..tree.CandidateLimit
// candidates with distinct context_N options and texts of 1..1400 units.
func CheckRequest(req tree.ClefRequest) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: clef request: %s", tree.ErrSchema, fmt.Sprintf(format, args...))
	}
	if n := jsstr.Len(req.Incoming); n < 1 || n > 12000 {
		return bad("incoming has %d units", n)
	}
	if len(req.RecentTurns) > 6 {
		return bad("%d recent turns", len(req.RecentTurns))
	}
	for i, t := range req.RecentTurns {
		if n := jsstr.Len(t.Role); n < 1 || n > 32 || jsstr.Len(t.Text) > 1200 {
			return bad("recent turn %d", i)
		}
	}
	if len(req.Candidates) < 1 || len(req.Candidates) > tree.CandidateLimit {
		return bad("%d candidates", len(req.Candidates))
	}
	seen := map[string]bool{}
	for i, c := range req.Candidates {
		if n := jsstr.Len(c.Text); !optionPattern.MatchString(c.Option) || n < 1 || n > 1400 {
			return bad("candidate %d", i)
		}
		if seen[c.Option] {
			return bad("duplicate_option")
		}
		seen[c.Option] = true
	}
	return nil
}
