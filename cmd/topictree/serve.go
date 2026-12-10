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
	"github.com/asheswook/topictree/internal/tree"
	"github.com/asheswook/topictree/internal/workersai"
)

// models are the model clients serve wires into the server. Embed, Judge
// and Growth are required (check); Aux is optional.
type models struct {
	Embed func(ctx context.Context, texts []string) ([][]float64, error)
	Judge retrieval.Judge
	// JudgeConfidence is Judge's confidence gate.
	JudgeConfidence float64
	Growth          fncall.Model
	Aux             fncall.Model
	AuxTimeout      time.Duration
	// Notes are printed at startup, one line each.
	Notes []string
}

// missingModelsError lists the required models serve does not have, each
// with the command that connects it.
type missingModelsError struct {
	Missing []string
}

func (e *missingModelsError) Error() string {
	var b strings.Builder
	b.WriteString("topictree serve needs three models and is missing:")
	for _, m := range e.Missing {
		b.WriteString("\n  - ")
		b.WriteString(m)
	}
	b.WriteString("\nConnect them, then run topictree serve again (docs/LOGIN.md).")
	return b.String()
}

// Missing-model lines, shared by check and newModels.
const (
	missingGrowth = "a growth model: topictree login chatgpt (or: claude, cliproxy, anthropic, openai)"
	missingEmbed  = "the bge-m3 embedder (Workers AI): topictree login cloudflare"
	missingJudge  = "the Clef judge (Workers AI): topictree login cloudflare"
)

// check reports the required models m lacks.
func (m models) check() error {
	var missing []string
	if m.Growth == nil {
		missing = append(missing, missingGrowth)
	}
	if m.Embed == nil {
		missing = append(missing, missingEmbed)
	}
	if m.Judge == nil {
		missing = append(missing, missingJudge)
	}
	if missing != nil {
		return &missingModelsError{Missing: missing}
	}
	return nil
}

// retriever is the recall of m.
func (m models) retriever() retrieval.Retriever {
	return retrieval.Retriever{Embed: m.Embed, Judge: m.Judge, Gate: m.JudgeConfidence, Aux: m.Aux, AuxTimeout: m.AuxTimeout}
}

// modelTimeout bounds one growth model call; the provider clients have no
// timeout of their own.
const modelTimeout = 5 * time.Minute

// newModels builds the model clients from the configuration. It fails with
// *missingModelsError unless growth, embedding and the judge are all
// connected.
func newModels(c config) (models, error) {
	var m models
	cf := c.CFAccount != "" && c.CFToken != ""
	if cf {
		m.Embed = (&embed.Client{AI: workersai.Client{Account: c.CFAccount, Token: c.CFToken, HTTP: &http.Client{Timeout: embed.Timeout}}}).Embed
		m.Judge = &clef.Client{AI: workersai.Client{Account: c.CFAccount, Token: c.CFToken, HTTP: &http.Client{Timeout: 2 * tree.ClefTimeout}}}
		m.JudgeConfidence = tree.ClefConfidence
		if c.JudgeConfidence != 0 {
			m.JudgeConfidence = c.JudgeConfidence
		}
	}
	if c.LLM != "" {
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
	}
	return m, m.check()
}

// openServer opens the database named by dsn and returns a server on it
// and the store's io.Closer. The caller bounds Close.
func openServer(ctx context.Context, dsn, token string) (*server.Server, io.Closer, error) {
	switch {
	case strings.HasPrefix(dsn, "sqlite://"):
		path := strings.TrimPrefix(dsn, "sqlite://")
		if path == "" {
			return nil, nil, errors.New("--db sqlite:// needs a path")
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, nil, err
		}
		st, err := sqlite.Open(ctx, path)
		if err != nil {
			return nil, nil, err
		}
		srv, err := server.New(st.Workspace, st.QueuedWorkspaces, token)
		if err != nil {
			_ = st.Close() // nothing was written
			return nil, nil, err
		}
		return srv, st, nil
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		st, err := postgres.Open(ctx, dsn)
		if err != nil {
			return nil, nil, err
		}
		srv, err := server.New(st.Workspace, st.QueuedWorkspaces, token)
		if err != nil {
			_ = st.Close() // nothing was written
			return nil, nil, err
		}
		return srv, st, nil
	}
	return nil, nil, fmt.Errorf("--db %q: want sqlite:///path or postgres://", dsn)
}

// serve runs the API and the growth loop until ctx ends, then shuts down
// within cfg.ShutdownTimeout (invariant 6): the listener closes and
// growth is cancelled (its claims released), requests in flight get what
// is left of the timeout, then the store is closed. Whatever has not
// finished at the deadline is abandoned: requests are cancelled and their
// connections closed, and serve returns without waiting for the store to
// close (committed transactions are durable on both stores; a growth step cut
// short is retried from the queue).
func serve(ctx context.Context, cfg config, m models, stdout, stderr io.Writer) error {
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	if err := m.check(); err != nil {
		return err
	}
	grower, err := growth.New(m.Embed, m.Growth)
	if err != nil {
		return err
	}
	srv, st, err := openServer(ctx, cfg.DB, cfg.Token)
	if err != nil {
		return err
	}
	// A committed transaction is durable on both stores; Close only
	// releases connections, so its error has nowhere useful to go.
	closeStore := func() { _ = st.Close() }
	srv.Grower, srv.Retriever, srv.MaxBody, srv.Log = grower, m.retriever(), cfg.MaxBody, log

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
	g.Go(func() error { return srv.Run(gctx) })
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
		// The listener failed before any signal; growth has stopped.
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
		log.Warn("topictree.shutdown_timeout", "abandoned", "growth or requests")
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
