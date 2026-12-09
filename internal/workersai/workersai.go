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
	"net/http"
	"net/url"
	"time"
)

// DefaultBaseURL is the Cloudflare API root.
const DefaultBaseURL = "https://api.cloudflare.com/client/v4"

// Client runs models on one Cloudflare account.
type Client struct {
	// Account is the Cloudflare account id; Token is an API token allowed to
	// run Workers AI.
	Account, Token string
	// BaseURL defaults to DefaultBaseURL.
	BaseURL string
	// HTTP defaults to http.DefaultClient.
	HTTP *http.Client
}

// Run posts body to model and returns the "result" member of the response
// envelope ({"result":…,"success":true}). The call is bounded by timeout as
// well as ctx.
func (c Client) Run(ctx context.Context, model string, body []byte, timeout time.Duration) ([]byte, error) {
	client, base := c.HTTP, c.BaseURL
	if client == nil {
		client = http.DefaultClient
	}
	if base == "" {
		base = DefaultBaseURL
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	endpoint := base + "/accounts/" + url.PathEscape(c.Account) + "/ai/run/" + model
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+c.Token)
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
