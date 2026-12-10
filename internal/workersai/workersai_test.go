package workersai_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asheswook/topictree/internal/workersai"
)

func TestRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.EscapedPath() != "/accounts/a%2Fb/ai/run/@cf/x/y" || r.Header.Get("Authorization") != "Bearer tok" || string(body) != `{"q":1}` {
			http.Error(w, r.URL.EscapedPath(), http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"result":{"ok":true},"success":true}`)
	}))
	defer srv.Close()
	got, err := workersai.Client{Account: "a/b", Token: "tok", BaseURL: srv.URL, HTTP: srv.Client()}.Run(context.Background(), "@cf/x/y", []byte(`{"q":1}`), time.Second)
	if err != nil || string(got) != `{"ok":true}` {
		t.Errorf("Run = %s, %v", got, err)
	}
}

func TestResult(t *testing.T) {
	for _, bad := range []string{`{}`, `{"success":false,"result":1}`, `{"success":null,"result":1}`, `{"success":true}`, `[]`, `null`} {
		if _, err := workersai.Result([]byte(bad)); err == nil {
			t.Errorf("Result(%s): no error", bad)
		}
	}
	if got, err := workersai.Result([]byte(`{"success":true,"result":null}`)); err != nil || string(got) != "null" {
		t.Errorf("Result(null result) = %s, %v", got, err)
	}
}

func TestErrorCodes(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		code := map[string]string{"/accounts/a/ai/run/limit": "3036", "/accounts/a/ai/run/busy": "3040", "/accounts/a/ai/run/paid": "5035"}[r.URL.Path]
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"errors":[{"code":`+code+`,"message":"m"}],"success":false,"result":null}`)
	}))
	defer srv.Close()
	c := workersai.Client{Account: "a", Token: "t", BaseURL: srv.URL, HTTP: srv.Client()}
	for model, want := range map[string]error{"limit": workersai.ErrDailyLimit, "busy": workersai.ErrCapacity, "paid": workersai.ErrPaidPlan} {
		calls.Store(0)
		_, err := c.Run(t.Context(), model, []byte(`{}`), 10*time.Second)
		if !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", model, err, want)
		}
		if e, ok := errors.AsType[*workersai.Error](err); !ok || e.Status != 429 {
			t.Errorf("%s: %v is not a *workersai.Error", model, err)
		}
		wantCalls := int32(1)
		if model == "busy" {
			wantCalls = 3 // retried twice
		}
		if calls.Load() != wantCalls {
			t.Errorf("%s: %d calls, want %d", model, calls.Load(), wantCalls)
		}
	}
	if got := workersai.DailyReset(time.Date(2026, 12, 8, 23, 59, 0, 0, time.FixedZone("x", 9*3600))); !got.Equal(time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("DailyReset = %v", got)
	}
}
