package embed_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/asheswook/topictree/internal/embed"
	"github.com/asheswook/topictree/internal/workersai"
)

func vector(x float64) []float64 {
	v := make([]float64, 1024)
	v[0] = x
	return v
}

func TestEmbed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/accounts/acct/ai/run/@cf/baai/bge-m3" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("request %s auth %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		if want := `{"text":["가","<b>"],"truncate_inputs":false}`; string(body) != want {
			t.Errorf("body = %s, want %s", body, want)
		}
		out, _ := json.Marshal(map[string]any{"success": true, "result": map[string]any{"shape": []int{2, 1024}, "data": [][]float64{vector(1), vector(2)}}})
		_, _ = w.Write(out)
	}))
	defer srv.Close()
	c := &embed.Client{AI: workersai.Client{Account: "acct", Token: "tok", BaseURL: srv.URL, HTTP: srv.Client()}}
	got, err := c.Embed(t.Context(), []string{"가", "<b>"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(got) != 2 || got[0][0] != 1 || got[1][0] != 2 {
		t.Errorf("Embed returned %d vectors", len(got))
	}
}

func TestDecodeInvalid(t *testing.T) {
	v := func(elems string) string { return "[" + elems + strings.Repeat(",0", 1023) + "]" }
	tests := []struct {
		name, data string
		n          int
	}{
		{"count", `{"data":[` + v("0") + `]}`, 2},
		{"no data", `{"shape":[1,1024]}`, 1},
		{"short", `{"data":[[0,1]]}`, 1},
		{"null element", `{"data":[` + v("null") + `]}`, 1},
		{"string element", `{"data":[` + v(`"1"`) + `]}`, 1},
		{"not an array", `{"data":[{}]}`, 1},
	}
	for _, tt := range tests {
		if _, err := embed.Decode([]byte(tt.data), tt.n); !errors.Is(err, embed.ErrInvalid) {
			t.Errorf("%s: Decode error = %v, want ErrInvalid", tt.name, err)
		}
	}
	if _, err := embed.Decode([]byte(`{"data":[`+v("1e308")+`]}`), 1); err != nil {
		t.Errorf("finite large value rejected: %v", err)
	}
}

func TestEmbedFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := &embed.Client{AI: workersai.Client{BaseURL: srv.URL, HTTP: srv.Client()}}
	if _, err := c.Embed(t.Context(), []string{"x"}); !errors.Is(err, embed.ErrUnavailable) {
		t.Errorf("Embed error = %v, want ErrUnavailable", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Embed(ctx, []string{"x"}); !errors.Is(err, context.Canceled) {
		t.Errorf("Embed error = %v, want context.Canceled", err)
	}
}
