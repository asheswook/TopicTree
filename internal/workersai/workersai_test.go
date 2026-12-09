package workersai_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
