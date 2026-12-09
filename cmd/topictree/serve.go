package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/asheswook/topictree/internal/clef"
	"github.com/asheswook/topictree/internal/embed"
	"github.com/asheswook/topictree/internal/fncall"
	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/llm"
	"github.com/asheswook/topictree/internal/postgres"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/server"
	"github.com/asheswook/topictree/internal/sqlite"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
	"github.com/asheswook/topictree/internal/worker"
)

// models are the model clients serve wires into the workers. Each may be
// nil: no Embed means no dense search (and no growth), no Judge means judge
// "none", no Growth means recall only, no Aux means no auxiliary model.
type models struct {
	Embed tree.EmbedFunc
	Judge retrieval.Judge
	// JudgeConfidence is Judge's confidence gate.
	JudgeConfidence float64
	Growth          fncall.Model
	Aux             fncall.Model
	AuxTimeout      time.Duration
	// Notes are printed at startup, one line each.
	Notes []string
}

// grower is the growth of m, nil when growth is off.
func (m models) grower() *growth.Grower {
	if m.Growth == nil {
		return nil
	}
	return growth.New(m.Embed, m.Growth)
}

// retriever is the recall of m.
func (m models) retriever() *retrieval.Retriever {
	return &retrieval.Retriever{Embed: m.Embed, Judge: m.Judge, Gate: m.JudgeConfidence, Aux: m.Aux, AuxTimeout: m.AuxTimeout}
}

// modelTimeout bounds one growth model call; the provider clients have no
// timeout of their own.
const modelTimeout = 5 * time.Minute

// newModels builds the model clients from the configuration.
func newModels(c config) (models, error) {
	var m models
	cf := c.CFAccount != "" && c.CFToken != ""
	if cf {
		m.Embed = (&embed.Client{Account: c.CFAccount, Token: c.CFToken, HTTP: &http.Client{Timeout: embed.Timeout}}).Embed
	} else {
		m.Notes = append(m.Notes, "no Workers AI credentials (--cf-account, --cf-token): dense search and the Clef judge are off")
	}
	judge, gate, err := newJudge(c, cf)
	if err != nil {
		return m, err
	}
	m.Judge, m.JudgeConfidence = judge, gate
	if c.LLM == "" {
		m.Notes = append(m.Notes, "no growth model (--llm): recall only, exchanges are stored and queued but not grown")
		return m, nil
	}
	if !cf {
		m.Notes = append(m.Notes, "growth is off: it needs bge-m3 embeddings (--cf-account, --cf-token)")
		return m, nil
	}
	client := &http.Client{Timeout: modelTimeout}
	aux := llm.Auxiliary(c.LLMModel, llm.AuxOptions{})
	if c.AuxModel != "" {
		aux.Model = c.AuxModel
	}
	auxClient := &http.Client{Timeout: aux.Timeout + 5*time.Second}
	m.AuxTimeout = aux.Timeout
	switch c.LLM {
	case "openai":
		m.Growth = &llm.OpenAI{APIKey: c.LLMKey, Model: c.LLMModel, Effort: c.LLMEffort, BaseURL: c.LLMBaseURL, HTTP: client}
		m.Aux = &llm.OpenAI{APIKey: c.LLMKey, Model: aux.Model, Effort: aux.Effort, BaseURL: c.LLMBaseURL, HTTP: auxClient}
	case "anthropic":
		m.Growth = &llm.Anthropic{APIKey: c.LLMKey, Model: c.LLMModel, BaseURL: c.LLMBaseURL, HTTP: client}
		m.Aux = &llm.Anthropic{APIKey: c.LLMKey, Model: aux.Model, BaseURL: c.LLMBaseURL, HTTP: auxClient}
	}
	m.Notes = append(m.Notes, fmt.Sprintf("growth: %s %s; recall auxiliary: %s", c.LLM, c.LLMModel, aux.Model))
	return m, nil
}

// newJudge returns the recall judge named by --judge and its confidence
// gate: --judge-confidence if set, else the judge's own default. Gates are
// judge-specific (docs/JUDGES.md). Judge "none", and Clef without Workers AI
// credentials, is an untyped nil: recall then decides by the auxiliary
// model, then RRF. A new judge, such as Jev, is a client satisfying
// retrieval.Judge plus one case here.
//
//nolint:ireturn // picks the judge named in the configuration
func newJudge(c config, cf bool) (retrieval.Judge, float64, error) {
	gate := func(def float64) float64 {
		if c.JudgeConfidence != 0 {
			return c.JudgeConfidence
		}
		return def
	}
	switch c.Judge {
	case "clef":
		if !cf {
			return nil, 0, nil // reported with the missing credentials
		}
		return &clef.Client{Account: c.CFAccount, Token: c.CFToken, HTTP: &http.Client{Timeout: 2 * tree.ClefTimeoutMS * time.Millisecond}}, gate(tree.ClefConfidence), nil
	case "none":
		return nil, 0, nil
	}
	return nil, 0, fmt.Errorf("topictree serve: --judge %q: want clef or none", c.Judge)
}

// db is an open store as serve uses it: the per-workspace handle, the
// queued-workspace list and the close function. They are funcs because the
// two stores' Workspace methods return their own handle types.
type db struct {
	open   func(id string) (store.Workspace, error)
	queued func(ctx context.Context) ([]string, error)
	close  func()
}

// openStore opens the database named by dsn. The caller bounds close.
func openStore(ctx context.Context, dsn string) (db, error) {
	switch {
	case strings.HasPrefix(dsn, "sqlite://"):
		path := strings.TrimPrefix(dsn, "sqlite://")
		if path == "" {
			return db{}, errors.New("--db sqlite:// needs a path")
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return db{}, err
		}
		st, err := sqlite.Open(ctx, path)
		if err != nil {
			return db{}, err
		}
		open := func(id string) (store.Workspace, error) {
			w, err := st.Workspace(id)
			if err != nil {
				return nil, err // not w: a nil *sqlite.Workspace is a non-nil interface
			}
			return w, nil
		}
		// A committed SQLite transaction is durable; Close only releases the file.
		return db{open: open, queued: st.QueuedWorkspaces, close: func() { _ = st.Close() }}, nil
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		st, err := postgres.Open(ctx, dsn)
		if err != nil {
			return db{}, err
		}
		open := func(id string) (store.Workspace, error) {
			w, err := st.Workspace(id)
			if err != nil {
				return nil, err // not w: a nil *postgres.Workspace is a non-nil interface
			}
			return w, nil
		}
		return db{open: open, queued: st.QueuedWorkspaces, close: st.Close}, nil
	}
	return db{}, fmt.Errorf("--db %q: want sqlite:///path or postgres://", dsn)
}

// serve runs the API and the growth workers until ctx ends, then shuts down
// within cfg.ShutdownTimeout (invariant 6): the listener closes and the
// workers are cancelled (their claims released), requests in flight get what
// is left of the timeout, then the store is closed. Whatever has not
// finished at the deadline is abandoned: requests are cancelled and their
// connections closed, and serve returns without waiting for the store to
// close (committed transactions are durable on both stores; a growth step cut
// short is retried from the queue).
func serve(ctx context.Context, cfg config, m models, stdout, stderr io.Writer) error {
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	st, err := openStore(ctx, cfg.DB)
	if err != nil {
		return err
	}
	closeStore := st.close
	grower, retriever := m.grower(), m.retriever()
	srv := &server.Server{Open: st.open, Token: cfg.Token, MaxBody: cfg.MaxBody, Growth: m.Growth != nil, Log: log}
	workers := &worker.Supervisor{
		Open:   st.open,
		Queued: st.queued,
		Log:    log,
		New: func(workspace string) *worker.Worker {
			return &worker.Worker{Grower: grower, Retriever: retriever, Busy: srv.Busy, Log: log.With("workspace", workspace)}
		},
	}
	srv.Workers = workers

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		closeStore()
		return err
	}
	for _, note := range m.Notes {
		fmt.Fprintln(stdout, "topictree:", note)
	}
	fmt.Fprintf(stdout, "topictree: serving on http://%s (db %s)\n", ln.Addr(), redact(cfg.DB))

	// Requests are not cancelled by the signal itself: Shutdown lets them
	// finish until its deadline.
	baseCtx, cancelRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRequests()
	hs := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Minute,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	g, gctx := errgroup.WithContext(ctx)
	if m.Growth != nil {
		g.Go(func() error { return workers.Run(gctx) })
	}
	g.Go(func() error {
		if err := hs.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- g.Wait() }()

	select {
	case err := <-done:
		// The listener failed before any signal; the workers have stopped.
		closeStore()
		return err
	case <-ctx.Done():
	}
	log.Info("topictree.shutdown", "timeout", cfg.ShutdownTimeout)
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
	defer cancel()
	if err := hs.Shutdown(shutdownCtx); err != nil {
		log.Warn("topictree.shutdown_timeout", "abandoned", "requests", "error", err.Error())
		cancelRequests()
		_ = hs.Close() // past the deadline: close what is left, nothing to report
	}
	select {
	case err = <-done:
	case <-shutdownCtx.Done():
		log.Warn("topictree.shutdown_timeout", "abandoned", "workers or requests")
		return nil
	}
	closed := make(chan struct{})
	go func() {
		closeStore()
		close(closed)
	}()
	select {
	case <-closed:
	case <-shutdownCtx.Done():
		log.Warn("topictree.shutdown_timeout", "abandoned", "store close")
	}
	return err
}

// redact hides a password in a database URL.
func redact(dsn string) string {
	at := strings.LastIndex(dsn, "@")
	scheme := strings.Index(dsn, "://")
	if at < 0 || scheme < 0 {
		return dsn
	}
	user := dsn[scheme+3 : at]
	if name, _, ok := strings.Cut(user, ":"); ok {
		return dsn[:scheme+3] + name + ":***" + dsn[at:]
	}
	return dsn
}
