package clef

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/tree"
	"github.com/asheswook/topictree/internal/workersai"
)

// Client runs Clef on Workers AI over its REST API
// (POST {BaseURL}/accounts/{Account}/ai/run/@cf/cloudflare/clef).
type Client struct {
	// Account is the Cloudflare account id; Token is an API token allowed to
	// run Workers AI.
	Account, Token string
	// BaseURL defaults to workersai.DefaultBaseURL.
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
	data, err := workersai.Run(ctx, c.HTTP, c.BaseURL, c.Account, c.Token, "@cf/cloudflare/clef", body, tree.ClefTimeoutMS*time.Millisecond)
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
