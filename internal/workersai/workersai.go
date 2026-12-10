// Package workersai runs Cloudflare Workers AI models over the REST API
// (POST {base}/accounts/{account}/ai/run/{model}). Packages clef and embed
// use it.
package workersai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"time"
)

// DefaultBaseURL is the Cloudflare API root.
const DefaultBaseURL = "https://api.cloudflare.com/client/v4"

// Workers AI error codes topictree acts on.
var (
	// ErrDailyLimit is error 3036: the account's daily free allocation is
	// used up. It resets at 00:00 UTC.
	ErrDailyLimit = errors.New("workers ai: daily free allocation used up (3036)")
	// ErrCapacity is error 3040: the model is out of capacity. Run retries
	// it with jitter before returning it.
	ErrCapacity = errors.New("workers ai: out of capacity (3040)")
	// ErrPaidPlan is error 5035: the model needs the Workers Paid plan.
	ErrPaidPlan = errors.New("workers ai: needs the Workers Paid plan (5035)")
)

// Error is a failed Workers AI call. It matches ErrDailyLimit, ErrCapacity
// or ErrPaidPlan with errors.Is when one of its codes is theirs.
type Error struct {
	Model  string
	Status int
	// Codes are the envelope's error codes; Message the first message.
	Codes   []int
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("workers ai %s: HTTP %d: %v %.200s", e.Model, e.Status, e.Codes, e.Message)
}

// Is reports whether target is the sentinel of one of e's codes.
func (e *Error) Is(target error) bool {
	for _, c := range e.Codes {
		switch {
		case c == 3036 && target == ErrDailyLimit,
			c == 3040 && target == ErrCapacity,
			c == 5035 && target == ErrPaidPlan:
			return true
		}
	}
	return false
}

// DailyReset is when a daily allocation used up at now resets: the next
// 00:00 UTC.
func DailyReset(now time.Time) time.Time {
	return now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
}

// capacityRetries is how often Run retries error 3040.
const capacityRetries = 2

// Client runs models on one Cloudflare account.
type Client struct {
	// Account is the Cloudflare account id; Token is an API token allowed to
	// run Workers AI.
	Account, Token string
	// TokenFunc, if set, returns the token for each call instead of Token
	// (a wrangler OAuth token, which wrangler refreshes).
	TokenFunc func(ctx context.Context) (string, error)
	// BaseURL defaults to DefaultBaseURL.
	BaseURL string
	// HTTP defaults to http.DefaultClient.
	HTTP *http.Client
}

// Run posts body to model and returns the "result" member of the response
// envelope ({"result":…,"success":true}). The call is bounded by timeout as
// well as ctx. A failure the API explains is an *Error; out-of-capacity
// answers (3040) are retried twice with jittered waits within the timeout.
func (c Client) Run(ctx context.Context, model string, body []byte, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for attempt := 0; ; attempt++ {
		out, err := c.run(ctx, model, body)
		if attempt == capacityRetries || !errors.Is(err, ErrCapacity) {
			return out, err
		}
		wait := time.Duration(200+rand.IntN(300)) * time.Millisecond << attempt
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, err
		case <-t.C:
		}
	}
}

func (c Client) run(ctx context.Context, model string, body []byte) ([]byte, error) {
	client, base := c.HTTP, c.BaseURL
	if client == nil {
		client = http.DefaultClient
	}
	if base == "" {
		base = DefaultBaseURL
	}
	endpoint := base + "/accounts/" + url.PathEscape(c.Account) + "/ai/run/" + model
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	token := c.Token
	if c.TokenFunc != nil {
		if token, err = c.TokenFunc(ctx); err != nil {
			return nil, fmt.Errorf("workers ai token: %w", err)
		}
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
		return nil, apiError(model, resp.StatusCode, data)
	}
	return Result(data)
}

// Result extracts "result" from a Workers AI envelope; "success" must be
// true.
func Result(data []byte) ([]byte, error) {
	var root map[string]json.RawMessage
	if err := present(data, &root); err != nil {
		return nil, fmt.Errorf("workers ai envelope: %w", err)
	}
	var ok bool
	if err := present(root["success"], &ok); err != nil || !ok {
		return nil, errors.New("workers ai envelope: success is not true")
	}
	result, found := root["result"]
	if !found {
		return nil, errors.New("workers ai envelope: no result")
	}
	return result, nil
}

// present decodes a present, non-null JSON value of v's type.
func present(data json.RawMessage, v any) error {
	if data == nil {
		return errors.New("required")
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("unexpected null")
	}
	return json.Unmarshal(data, v)
}

// apiError reads the error codes of a failed call's envelope
// ({"errors":[{"code":3036,"message":"…"}],"success":false}).
func apiError(model string, status int, data []byte) error {
	e := &Error{Model: model, Status: status}
	var env struct {
		Errors []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(data, &env) == nil && len(env.Errors) > 0 {
		for _, x := range env.Errors {
			e.Codes = append(e.Codes, x.Code)
		}
		e.Message = env.Errors[0].Message
	} else {
		e.Message = string(data)
	}
	return e
}
