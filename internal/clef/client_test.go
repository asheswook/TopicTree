package clef_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/asheswook/topictree/internal/clef"
	"github.com/asheswook/topictree/internal/tree"
	"github.com/asheswook/topictree/internal/workersai"
)

var request = tree.ClefRequest{
	Incoming:   "질문",
	Candidates: []tree.ClefCandidate{{Option: "context_0", Text: "a"}, {Option: "context_1", Text: "b"}},
}

func TestClientJudge(t *testing.T) {
	want, err := clef.Body(request)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/client/v4/accounts/acct/ai/run/@cf/cloudflare/clef" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != string(want) {
			t.Errorf("body = %s, want %s", body, want)
		}
		_, _ = io.WriteString(w, `{"result":{"answers":{"context":{"type":"choice","choice":"context_1","confidence":0.7,"probabilities":{"context_1":0.7,"uncertain":0.3}}}},"success":true,"errors":[]}`)
	}))
	defer srv.Close()
	c := &clef.Client{AI: workersai.Client{Account: "acct", Token: "tok", BaseURL: srv.URL + "/client/v4", HTTP: srv.Client()}}
	got, err := c.Judge(t.Context(), request)
	if err != nil {
		t.Fatalf("Judge: %v", err)
	}
	if got.Choice != "context_1" || got.Confidence != 0.7 || got.Probabilities["uncertain"] != 0.3 || got.MS <= 0 {
		t.Errorf("Judge = %+v", got)
	}
}

func TestClientErrors(t *testing.T) {
	tests := []struct {
		name, body string
		status     int
		want       error
	}{
		{"http error", `{"success":false}`, 500, clef.ErrUnavailable},
		{"not successful", `{"success":false,"result":{}}`, 200, clef.ErrUnavailable},
		{"invalid answer", `{"success":true,"result":{"answers":{}}}`, 200, clef.ErrInvalidAnswer},
		{"invalid choice", `{"success":true,"result":{"answers":{"context":{"type":"choice","choice":"context_9","confidence":1,"probabilities":{}}}}}`, 200, clef.ErrInvalidChoice},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			c := &clef.Client{AI: workersai.Client{Account: "a", Token: "t", BaseURL: srv.URL, HTTP: srv.Client()}}
			_, err := c.Judge(t.Context(), request)
			if !errors.Is(err, tt.want) || !errors.Is(err, clef.ErrUnavailable) {
				t.Errorf("Judge error = %v, want %v", err, tt.want)
			}
		})
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A Clef call that does not answer is cut at tree.ClefTimeout.
func TestClientTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hang := roundTrip(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		c := &clef.Client{AI: workersai.Client{Account: "a", Token: "t", HTTP: &http.Client{Transport: hang}}}
		start := time.Now()
		_, err := c.Judge(context.Background(), request)
		if !errors.Is(err, clef.ErrUnavailable) {
			t.Errorf("Judge error = %v, want ErrUnavailable", err)
		}
		if got := time.Since(start); got != tree.ClefTimeout {
			t.Errorf("Judge returned after %v, want %v", got, tree.ClefTimeout)
		}
	})
}

func TestClientCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := &clef.Client{AI: workersai.Client{Account: "a", Token: "t", HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		return nil, r.Context().Err()
	})}}}
	if _, err := c.Judge(ctx, request); !errors.Is(err, context.Canceled) {
		t.Errorf("Judge error = %v, want context.Canceled", err)
	}
}

func TestCheckRequest(t *testing.T) {
	ok := request
	if err := clef.CheckRequest(ok); err != nil {
		t.Fatalf("CheckRequest(valid) = %v", err)
	}
	bad := []tree.ClefRequest{
		{Incoming: "", Candidates: ok.Candidates},
		{Incoming: "q"},
		{Incoming: "q", Candidates: []tree.ClefCandidate{{Option: "context_100", Text: "a"}}},
		{Incoming: "q", Candidates: []tree.ClefCandidate{{Option: "context_1", Text: ""}}},
		{Incoming: "q", Candidates: []tree.ClefCandidate{{Option: "context_1", Text: "a"}, {Option: "context_1", Text: "b"}}},
		{Incoming: "q", Candidates: ok.Candidates, RecentTurns: make([]tree.Turn, 7)},
	}
	for i, r := range bad {
		if err := clef.CheckRequest(r); !errors.Is(err, tree.ErrSchema) {
			t.Errorf("case %d: CheckRequest = %v, want ErrSchema", i, err)
		}
	}
	// The client does not send an invalid request.
	c := &clef.Client{AI: workersai.Client{HTTP: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		t.Error("invalid request was sent")
		return nil, errors.New("unreachable")
	})}}}
	if _, err := c.Judge(t.Context(), bad[0]); !errors.Is(err, tree.ErrSchema) {
		t.Errorf("Judge(invalid) = %v, want ErrSchema", err)
	}
}
