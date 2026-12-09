// Package server is the HTTP API of topictree serve (docs/SERVICE.md): recall,
// exchanges, forget, queue status and requeue, and a read-only node view, per
// workspace under /v1, behind one bearer token. Handlers call the store and
// the workspace workers directly.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/asheswook/topictree/internal/clef"
	"github.com/asheswook/topictree/internal/embed"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/tree"
	"github.com/asheswook/topictree/internal/worker"
)

// DefaultMaxBody is the request body limit when Server.MaxBody is 0.
const DefaultMaxBody = 1 << 20

// Store is the part of the knowledge tree store the handlers use.
// *sqlite.Store and *postgres.Store satisfy it.
//
//nolint:interfacebloat // the handlers' whole store method set; both stores implement all of it
type Store interface {
	PutExchange(ctx context.Context, workspace string, x tree.NewExchange) (tree.StoredExchange, error)
	RecordTurn(ctx context.Context, workspace string, t tree.AgentTurn) (tree.PendingTurn, error)
	CompleteTurn(ctx context.Context, workspace, agent, session, key, reply string) (tree.CompletedTurn, error)
	ReadSources(ctx context.Context, workspace string, ids []string) ([]tree.ExchangeSource, error)
	Forget(ctx context.Context, workspace string, ids []string) (tree.ForgetResult, error)
	QueueStatus(ctx context.Context, workspace string) (tree.QueueStatus, error)
	RequeueParked(ctx context.Context, workspace string) (int, error)
	ReadSnapshot(ctx context.Context, workspace string) (tree.Snapshot, error)
}

// Server serves the API. Set the fields, then use Handler. It is safe for
// concurrent use.
type Server struct {
	Store Store
	// Workers serves recall (each workspace's Worker) and is woken after an
	// exchange is stored.
	Workers *worker.Supervisor
	// Token is the bearer token every /v1 request must carry. It must not be
	// empty.
	Token string
	// MaxBody limits request bodies; 0 means DefaultMaxBody.
	MaxBody int64
	// Growth reports that a growth model is configured. Without one,
	// exchanges are stored and queued but nothing grows them.
	Growth bool
	// Log receives one record per failed request; nil discards.
	Log *slog.Logger

	// recalls counts recall requests in flight (see Busy).
	recalls atomic.Int64
}

// Busy reports whether a recall is in flight. Workers use it as their Busy
// gate, so growth never claims while a question is being answered (upstream
// busy()).
func (s *Server) Busy() bool { return s.recalls.Load() > 0 }

func (s *Server) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

// Handler returns the API's routes.
func (s *Server) Handler() http.Handler {
	if s.Token == "" {
		panic("server: empty Token") // API misuse: main refuses to start without one
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		s.write(w, http.StatusOK, map[string]bool{"ok": true})
	})
	for pattern, h := range map[string]handler{
		"POST /v1/workspaces/{ws}/recall":                              s.recall,
		"POST /v1/workspaces/{ws}/exchanges":                           s.exchanges,
		"POST /v1/workspaces/{ws}/turns":                               s.turns,
		"PUT /v1/workspaces/{ws}/turns/{agent}/{session}/{turn}/reply": s.reply,
		"POST /v1/workspaces/{ws}/forget":                              s.forget,
		"GET /v1/workspaces/{ws}/status":                               s.status,
		"POST /v1/workspaces/{ws}/requeue":                             s.requeue,
		"GET /v1/workspaces/{ws}/nodes":                                s.nodes,
		"GET /v1/workspaces/{ws}/nodes/{id}":                           s.node,
	} {
		mux.Handle(pattern, s.wrap(h))
	}
	return mux
}

// handler serves one route for a validated workspace id. It writes the
// response itself on success and returns an error otherwise.
type handler func(w http.ResponseWriter, r *http.Request, workspace string) error

// wrap adds authentication, the body limit, workspace validation and the
// error mapping.
func (s *Server) wrap(h handler) http.Handler {
	want := []byte("Bearer " + s.Token)
	limit := s.MaxBody
	if limit == 0 {
		limit = DefaultMaxBody
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="topictree"`)
			s.write(w, http.StatusUnauthorized, errorBody{"unauthorized"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		workspace := strings.ToLower(r.PathValue("ws"))
		err := tree.CheckIDs(workspace)
		if err == nil {
			err = h(w, r, workspace)
		}
		if err != nil {
			s.fail(w, r, err)
		}
	})
}

var (
	errBadRequest = errors.New("bad_request")
	errNotFound   = errors.New("not_found")
)

type errorBody struct {
	Error string `json:"error"`
}

// fail is the one place where errors become statuses. A request whose client
// went away gets nothing.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return
	}
	var status int
	switch {
	case errors.As(err, new(*http.MaxBytesError)):
		status = http.StatusRequestEntityTooLarge
	case errors.Is(err, errBadRequest), errors.Is(err, tree.ErrSchema):
		status = http.StatusBadRequest
	case errors.Is(err, errNotFound), errors.Is(err, tree.ErrUnknownTurn):
		status = http.StatusNotFound
	case errors.Is(err, tree.ErrInvalidSource), errors.Is(err, tree.ErrInvalidEvidence),
		errors.Is(err, tree.ErrInvalidOperation), errors.Is(err, tree.ErrStaleRevision),
		errors.Is(err, tree.ErrStaleClaim):
		status = http.StatusConflict
	case errors.Is(err, clef.ErrUnavailable), errors.Is(err, embed.ErrUnavailable):
		status = http.StatusServiceUnavailable
	default:
		s.log().Error("http.failed", "method", r.Method, "path", r.URL.Path, "error", err.Error())
		s.write(w, http.StatusInternalServerError, errorBody{"internal error"})
		return
	}
	s.write(w, status, errorBody{err.Error()})
}

func (s *Server) write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.log().Debug("http.write_failed", "error", err.Error())
	}
}

// decode reads one JSON value into v. Unknown fields and trailing data are
// errors (errBadRequest), an oversized body a *http.MaxBytesError.
func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil && dec.Decode(new(json.RawMessage)) != io.EOF {
		err = errors.New("trailing data after the JSON value")
	}
	if err == nil {
		return nil
	}
	if mb, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return mb
	}
	return fmt.Errorf("%w: %v", errBadRequest, err)
}

func badRequest(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errBadRequest, fmt.Sprintf(format, args...))
}

// ---------- recall ----------

type recallRequest struct {
	Query          string `json:"query"`
	ConversationID string `json:"conversation_id"`
	// MessageID is the id of the user message being answered; it is echoed
	// in the packet. A new id is used when it is empty.
	MessageID string `json:"message_id"`
	MaxBytes  int    `json:"max_bytes"`
}

type recallResponse struct {
	Text   *string           `json:"text"`
	Timing *retrieval.Timing `json:"timing,omitempty"`
}

func (s *Server) recall(w http.ResponseWriter, r *http.Request, workspace string) error {
	var req recallRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if strings.TrimSpace(req.Query) == "" {
		return badRequest("query is empty")
	}
	if req.MessageID == "" {
		req.MessageID = tree.NewUUID()
	}
	if err := tree.CheckIDs(req.ConversationID, req.MessageID); err != nil {
		return err
	}
	res, err := s.reference(r.Context(), workspace, req.Query, req.MessageID, req.MaxBytes)
	if err != nil {
		return err
	}
	s.write(w, http.StatusOK, res)
	return nil
}

// reference runs recall for query on behalf of the user message messageID.
// The response's text is null when nothing was found or retrieval failed.
func (s *Server) reference(ctx context.Context, workspace, query, messageID string, maxBytes int) (recallResponse, error) {
	if maxBytes < 0 {
		return recallResponse{}, badRequest("max_bytes is negative")
	}
	s.recalls.Add(1)
	defer s.recalls.Add(-1)
	res, err := s.Workers.Worker(workspace).Reference(ctx, query, messageID, maxBytes)
	if err != nil {
		return recallResponse{}, err
	}
	if err := ctx.Err(); err != nil {
		return recallResponse{}, err
	}
	if res == nil {
		return recallResponse{}, nil
	}
	return recallResponse{Text: &res.Text, Timing: &res.Timing}, nil
}

// ---------- exchanges ----------

type messageBody struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type exchangeRequest struct {
	ConversationID string        `json:"conversation_id"`
	User           messageBody   `json:"user"`
	Assistant      []messageBody `json:"assistant"`
	// RetentionAllowed defaults to true.
	RetentionAllowed *bool `json:"retention_allowed"`
}

type exchangeResponse struct {
	UserMessageID       string   `json:"user_message_id"`
	AssistantMessageIDs []string `json:"assistant_message_ids"`
	Sequence            int      `json:"sequence"`
	Queued              bool     `json:"queued"`
	Created             bool     `json:"created"`
}

func (s *Server) exchanges(w http.ResponseWriter, r *http.Request, workspace string) error {
	var req exchangeRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if strings.TrimSpace(req.User.Text) == "" {
		return badRequest("user.text is empty")
	}
	x := tree.NewExchange{ConversationID: req.ConversationID, User: tree.ExchangeText(req.User), RetentionAllowed: req.RetentionAllowed == nil || *req.RetentionAllowed}
	for _, a := range req.Assistant {
		x.Assistant = append(x.Assistant, tree.ExchangeText(a))
	}
	stored, err := s.Store.PutExchange(r.Context(), workspace, x)
	if err != nil {
		return err
	}
	if stored.Created && s.Growth {
		s.Workers.Wake(workspace)
	}
	status := http.StatusOK
	if stored.Created {
		status = http.StatusCreated
	}
	s.write(w, status, newExchangeResponse(stored))
	return nil
}

func newExchangeResponse(x tree.StoredExchange) exchangeResponse {
	ids := x.AssistantMessageIDs
	if ids == nil {
		ids = []string{}
	}
	return exchangeResponse{UserMessageID: x.UserMessageID, AssistantMessageIDs: ids, Sequence: x.Sequence, Queued: x.Queued, Created: x.Created}
}

// ---------- agent turns ----------

type turnRequest struct {
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	TurnKey   string `json:"turn_key"`
	Prompt    string `json:"prompt"`
	MaxBytes  int    `json:"max_bytes"`
}

type turnResponse struct {
	ConversationID string            `json:"conversation_id"`
	UserMessageID  string            `json:"user_message_id"`
	Completed      bool              `json:"completed"`
	Text           *string           `json:"text"`
	Timing         *retrieval.Timing `json:"timing,omitempty"`
}

// turns records an agent's prompt as a pending turn and answers with the
// recall for it (the adapters' inject call).
func (s *Server) turns(w http.ResponseWriter, r *http.Request, workspace string) error {
	var req turnRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.MaxBytes < 0 {
		return badRequest("max_bytes is negative")
	}
	pending, err := s.Store.RecordTurn(r.Context(), workspace, tree.AgentTurn{Agent: req.Agent, SessionID: req.SessionID, Key: req.TurnKey, Prompt: req.Prompt})
	if err != nil {
		return err
	}
	res, err := s.reference(r.Context(), workspace, req.Prompt, pending.UserMessageID, req.MaxBytes)
	if err != nil {
		return err
	}
	s.write(w, http.StatusOK, turnResponse{ConversationID: pending.ConversationID, UserMessageID: pending.UserMessageID, Completed: pending.Completed, Text: res.Text, Timing: res.Timing})
	return nil
}

type replyRequest struct {
	Text string `json:"text"`
}

type replyResponse struct {
	Outcome tree.ReplyOutcome `json:"outcome"`
	exchangeResponse
}

// reply completes a recorded turn with the assistant's reply (the adapters'
// record call). It is idempotent; see tree.ReplyOutcome for what a repeated
// reply does.
func (s *Server) reply(w http.ResponseWriter, r *http.Request, workspace string) error {
	var req replyRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	done, err := s.Store.CompleteTurn(r.Context(), workspace, r.PathValue("agent"), r.PathValue("session"), r.PathValue("turn"), req.Text)
	if err != nil {
		return err
	}
	if done.Outcome == tree.ReplyCreated && s.Growth {
		s.Workers.Wake(workspace)
	}
	status := http.StatusOK
	if done.Exchange.Created {
		status = http.StatusCreated
	}
	s.write(w, status, replyResponse{Outcome: done.Outcome, exchangeResponse: newExchangeResponse(done.Exchange)})
	return nil
}

// ---------- forget ----------

type forgetRequest struct {
	UserMessageIDs []string `json:"user_message_ids"`
}

func (s *Server) forget(w http.ResponseWriter, r *http.Request, workspace string) error {
	var req forgetRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	ids := make([]string, len(req.UserMessageIDs))
	for i, id := range req.UserMessageIDs {
		ids[i] = strings.ToLower(id)
	}
	res, err := s.Store.Forget(r.Context(), workspace, ids)
	if err != nil {
		return err
	}
	// Recall must not serve the forgotten exchanges from the cache.
	s.Workers.Worker(workspace).Cache.Invalidate()
	s.write(w, http.StatusOK, res)
	return nil
}

// ---------- status and requeue ----------

type statusResponse struct {
	Queue tree.QueueStatus `json:"queue"`
	// Nodes and Links count the live tree.
	Nodes  int  `json:"nodes"`
	Links  int  `json:"links"`
	Growth bool `json:"growth"`
}

func (s *Server) status(w http.ResponseWriter, r *http.Request, workspace string) error {
	q, err := s.Store.QueueStatus(r.Context(), workspace)
	if err != nil {
		return err
	}
	snap, err := s.Store.ReadSnapshot(r.Context(), workspace)
	if err != nil {
		return err
	}
	s.write(w, http.StatusOK, statusResponse{Queue: q, Nodes: len(tree.Live(snap)), Links: len(snap.Links), Growth: s.Growth})
	return nil
}

func (s *Server) requeue(w http.ResponseWriter, r *http.Request, workspace string) error {
	n, err := s.Store.RequeueParked(r.Context(), workspace)
	if err != nil {
		return err
	}
	if n > 0 && s.Growth {
		s.Workers.Wake(workspace)
	}
	s.write(w, http.StatusOK, map[string]int{"requeued": n})
	return nil
}

// ---------- nodes ----------

// nodeSummary is one line of the node list.
type nodeSummary struct {
	ID       string          `json:"id"`
	ParentID *string         `json:"parent_id"`
	Kind     tree.NodeKind   `json:"kind"`
	Title    string          `json:"title"`
	Aliases  []string        `json:"aliases"`
	Status   tree.NodeStatus `json:"status"`
	Depth    int             `json:"depth"`
	Revision int             `json:"revision"`
	Facts    int             `json:"facts"`
	Owners   int             `json:"owners"`
}

func (s *Server) nodes(w http.ResponseWriter, r *http.Request, workspace string) error {
	snap, err := s.Store.ReadSnapshot(r.Context(), workspace)
	if err != nil {
		return err
	}
	out := []nodeSummary{}
	for _, n := range tree.Live(snap) {
		out = append(out, nodeSummary{ID: n.ID, ParentID: n.ParentID, Kind: n.Kind, Title: n.Title, Aliases: n.Aliases, Status: n.Status,
			Depth: n.Depth, Revision: n.Revision, Facts: len(n.Summary), Owners: len(n.Owners)})
	}
	s.write(w, http.StatusOK, map[string]any{"nodes": out})
	return nil
}

type nodeResponse struct {
	Node     tree.Node   `json:"node"`
	Children []string    `json:"children"`
	Links    []tree.Link `json:"links"`
	// Sources are the owned exchanges, newest last, when ?sources=true.
	Sources []tree.ExchangeSource `json:"sources,omitempty"`
}

// maxNodeSources bounds the exchanges a node view returns: the most recent.
const maxNodeSources = 20

func (s *Server) node(w http.ResponseWriter, r *http.Request, workspace string) error {
	id := strings.ToLower(r.PathValue("id"))
	if err := tree.CheckIDs(id); err != nil {
		return err
	}
	snap, err := s.Store.ReadSnapshot(r.Context(), workspace)
	if err != nil {
		return err
	}
	n := tree.ByID(snap, id)
	if n == nil {
		return fmt.Errorf("%w: node %s", errNotFound, id)
	}
	out := nodeResponse{Node: *n, Children: []string{}, Links: []tree.Link{}}
	for _, c := range tree.Children(snap, id) {
		out.Children = append(out.Children, c.ID)
	}
	for _, l := range snap.Links {
		if l.From == id || l.To == id {
			out.Links = append(out.Links, l)
		}
	}
	if r.URL.Query().Get("sources") == "true" && len(n.Owners) > 0 {
		owners := n.Owners[max(0, len(n.Owners)-maxNodeSources):]
		src, err := s.Store.ReadSources(r.Context(), workspace, owners)
		if err != nil {
			return err
		}
		out.Sources = src
	}
	s.write(w, http.StatusOK, out)
	return nil
}
