// Package embed computes bge-m3 embeddings on Workers AI over its REST API,
// validating them like upstream encodeContext (recall-types.ts): one vector of
// 1024 finite numbers per text.
package embed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/asheswook/topictree/internal/clef"
	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/tree"
)

// Model is the Workers AI embedding model (upstream CONTEXT_EMBEDDING_MODEL).
const Model = "@cf/baai/bge-m3"

// Timeout bounds one embedding call, as encodeContext does.
const Timeout = 10 * time.Second

// ErrInvalid is returned when the model's answer is not one vector of
// tree.KnowledgeEmbeddingDimensions finite numbers per text (upstream
// ContextRecallError invalid_embeddings).
var ErrInvalid = errors.New("invalid_embeddings")

// ErrUnavailable is returned when the call fails or times out (upstream
// DomainError context_embedding_unavailable).
var ErrUnavailable = errors.New("context_embedding_unavailable")

// Client embeds texts with bge-m3.
type Client struct {
	// Account is the Cloudflare account id; Token is an API token allowed to
	// run Workers AI.
	Account, Token string
	// BaseURL defaults to clef.DefaultBaseURL.
	BaseURL string
	// HTTP defaults to http.DefaultClient.
	HTTP *http.Client
}

type request struct {
	Text           []string `json:"text"`
	TruncateInputs bool     `json:"truncate_inputs"`
}

// Embed returns one vector per text, in order. A call cut short by ctx
// returns an error satisfying errors.Is(err, ctx.Err()).
func (c *Client) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	body, err := jsstr.Marshal(request{Text: texts, TruncateInputs: false})
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	base := c.BaseURL
	if base == "" {
		base = clef.DefaultBaseURL
	}
	data, err := clef.RunModel(ctx, c.HTTP, base, c.Account, c.Token, Model, body, Timeout)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
		}
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return Decode(data, len(texts))
}

// Decode validates a bge-m3 result ({"data":[[…],…]}) for n texts.
func Decode(data []byte, n int) ([][]float64, error) {
	var r struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &r); err != nil || r.Data == nil {
		return nil, fmt.Errorf("%w: no data array", ErrInvalid)
	}
	if len(r.Data) != n {
		return nil, fmt.Errorf("%w: %d vectors for %d texts", ErrInvalid, len(r.Data), n)
	}
	out := make([][]float64, n)
	for i, raw := range r.Data {
		// Elements are decoded one by one so that null is rejected, not read as 0.
		var elems []any
		if err := json.Unmarshal(raw, &elems); err != nil || elems == nil {
			return nil, fmt.Errorf("%w: vector %d is not an array of numbers", ErrInvalid, i)
		}
		if len(elems) != tree.KnowledgeEmbeddingDimensions {
			return nil, fmt.Errorf("%w: vector %d has %d dimensions", ErrInvalid, i, len(elems))
		}
		v := make([]float64, len(elems))
		for j, e := range elems {
			x, ok := e.(float64)
			if !ok || math.IsInf(x, 0) || math.IsNaN(x) {
				return nil, fmt.Errorf("%w: vector %d element %d is not a finite number", ErrInvalid, i, j)
			}
			v[j] = x
		}
		out[i] = v
	}
	return out, nil
}
