// Package server is topictree serve (docs/SERVICE.md): the HTTP API (recall,
// exchanges, agent turns, forget, queue status and requeue, and a read-only
// node view, per workspace under /v1, behind one bearer token) and the growth
// loop that drains each workspace's queue (Run).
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
	"sync"
	"sync/atomic"
	"time"

	"github.com/asheswook/topictree/internal/growth"
	"github.com/asheswook/topictree/internal/retrieval"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

// DefaultMaxBody is the request body limit when Server.MaxBody is 0.
const DefaultMaxBody = 1 << 20

// Server serves the API and grows the workspaces' trees. Create it with New,
// set the optional fields, then use Handler and Run. It is safe for
// concurrent use; do not change the fields once Handler or Run was called.
type Server struct {
	// Grower grows queued exchanges; nil turns growth off: exchanges are
	// stored and queued but nothing grows them, and Run returns at once.
	Grower *growth.Grower
	// Retriever serves recall; the zero Retriever ranks by keywords, has no
	// judge and decides by RRF.
	Retriever retrieval.Retriever
	// MaxBody limits request bodies; 0 means DefaultMaxBody.
	MaxBody int64
	// Log receives one record per failed request, grown or failed exchange
	// and growth problem; nil discards.
	Log *slog.Logger

	open   func(id string) (store.Workspace, error)
	queued func(ctx context.Context) ([]string, error)
	token  string

	// recalls counts recalls in flight; growth does not claim while it is
	// positive, so recall never queues behind tree writes (upstream busy()).
	recalls atomic.Int64
	notify  chan struct{} // wake → Run, buffered 1

	// mu guards spaces, woken and the pause.
	mu     sync.Mutex
	spaces map[string]*space
	woken  map[string]bool // wakes Run has not seen yet
	// pausedUntil stops all growth until then (Workers AI error 3036);
	// pauseReason says why.
	pausedUntil time.Time
	pauseReason string
	// clock is the time source of the pause; nil means time.Now.
	clock func() time.Time
}

// New returns a Server on a store. open returns the store's handle of a
// workspace ((*sqlite.Store).Workspace or (*postgres.Store).Workspace) and
// must return a nil interface with its error; queued lists the workspaces with open queue items (the store's
// QueuedWorkspaces). token is the bearer token every /v1 request must carry.
// All three are required.
func New(open func(id string) (store.Workspace, error), queued func(ctx context.Context) ([]string, error), token string) (*Server, error) {
	switch {
	case open == nil || queued == nil:
		return nil, errors.New("server: open and queued are required")
	case token == "":
		return nil, errors.New("server: empty token")
	}
	return &Server{
		open: open, queued: queued, token: token,
		notify: make(chan struct{}, 1),
		spaces: map[string]*space{}, woken: map[string]bool{},
	}, nil
}

func (s *Server) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

// Handler returns the API's routes.
func (s *Server) Handler() http.Handler {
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

// handler serves one route for a workspace. It writes the response itself
// on success and returns an error otherwise.
type handler func(w http.ResponseWriter, r *http.Request, sp *space) error

// wrap adds authentication, the body limit, opening the workspace (a bad id
// is tree.ErrSchema) and the error mapping.
func (s *Server) wrap(h handler) http.Handler {
	want := []byte("Bearer " + s.token)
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
		sp, err := s.space(strings.ToLower(r.PathValue("ws")))
		if err == nil {
			err = h(w, r, sp)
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
	case errors.Is(err, errNotFound), errors.Is(err, store.ErrUnknownTurn):
		status = http.StatusNotFound
	case errors.Is(err, store.ErrInvalidSource), errors.Is(err, store.ErrInvalidEvidence),
		errors.Is(err, store.ErrInvalidOperation), errors.Is(err, store.ErrStaleRevision),
		errors.Is(err, store.ErrStaleClaim):
		status = http.StatusConflict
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

func (s *Server) recall(w http.ResponseWriter, r *http.Request, sp *space) error {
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
	res, err := s.recallFor(r.Context(), sp, req.Query, req.MessageID, req.MaxBytes)
	if err != nil {
		return err
	}
	s.write(w, http.StatusOK, res)
	return nil
}

// recallFor runs recall for query on behalf of the user message messageID.
// The response's text is null when nothing was found or retrieval failed.
func (s *Server) recallFor(ctx context.Context, sp *space, query, messageID string, maxBytes int) (recallResponse, error) {
	if maxBytes < 0 {
		return recallResponse{}, badRequest("max_bytes is negative")
	}
	s.recalls.Add(1)
	defer s.recalls.Add(-1)
	res, ok, err := s.reference(ctx, sp, retrieval.Query{Text: query, MessageID: messageID, MaxBytes: maxBytes})
	if err != nil {
		return recallResponse{}, err
	}
	if err := ctx.Err(); err != nil {
		return recallResponse{}, err
	}
	if !ok {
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

func (s *Server) exchanges(w http.ResponseWriter, r *http.Request, sp *space) error {
	var req exchangeRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if strings.TrimSpace(req.User.Text) == "" {
		return badRequest("user.text is empty")
	}
	x := store.NewExchange{ConversationID: req.ConversationID, User: store.ExchangeText(req.User), RetentionAllowed: req.RetentionAllowed == nil || *req.RetentionAllowed}
	for _, a := range req.Assistant {
		x.Assistant = append(x.Assistant, store.ExchangeText(a))
	}
	stored, err := sp.ws.PutExchange(r.Context(), x)
	if err != nil {
		return err
	}
	if stored.Created && s.Grower != nil {
		s.wake(sp.id)
	}
	status := http.StatusOK
	if stored.Created {
		status = http.StatusCreated
	}
	s.write(w, status, newExchangeResponse(stored))
	return nil
}

func newExchangeResponse(x store.StoredExchange) exchangeResponse {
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
func (s *Server) turns(w http.ResponseWriter, r *http.Request, sp *space) error {
	var req turnRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.MaxBytes < 0 {
		return badRequest("max_bytes is negative")
	}
	pending, err := sp.ws.RecordTurn(r.Context(), store.AgentTurn{TurnKey: store.TurnKey{Agent: req.Agent, Session: req.SessionID, Key: req.TurnKey}, Prompt: req.Prompt})
	if err != nil {
		return err
	}
	res, err := s.recallFor(r.Context(), sp, req.Prompt, pending.UserMessageID, req.MaxBytes)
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
	Outcome store.ReplyOutcome `json:"outcome"`
	exchangeResponse
}

// reply completes a recorded turn with the assistant's reply (the adapters'
// record call). It is idempotent; see store.ReplyOutcome for what a repeated
// reply does.
func (s *Server) reply(w http.ResponseWriter, r *http.Request, sp *space) error {
	var req replyRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	done, err := sp.ws.CompleteTurn(r.Context(), store.TurnKey{Agent: r.PathValue("agent"), Session: r.PathValue("session"), Key: r.PathValue("turn")}, req.Text)
	if err != nil {
		return err
	}
	if done.Outcome == store.ReplyCreated && s.Grower != nil {
		s.wake(sp.id)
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

func (s *Server) forget(w http.ResponseWriter, r *http.Request, sp *space) error {
	var req forgetRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	ids := make([]string, len(req.UserMessageIDs))
	for i, id := range req.UserMessageIDs {
		ids[i] = strings.ToLower(id)
	}
	res, err := sp.ws.Forget(r.Context(), ids)
	if err != nil {
		return err
	}
	// Recall must not serve the forgotten exchanges from the cache.
	sp.cache.invalidate()
	s.write(w, http.StatusOK, res)
	return nil
}

// ---------- status and requeue ----------

type statusResponse struct {
	Queue store.QueueStatus `json:"queue"`
	// Nodes and Links count the live tree.
	Nodes  int  `json:"nodes"`
	Links  int  `json:"links"`
	Growth bool `json:"growth"`
	// Paused is set while growth waits, for example for the Workers AI
	// daily allocation to reset.
	Paused *pauseStatus `json:"paused,omitempty"`
}

type pauseStatus struct {
	Reason string    `json:"reason"`
	Until  time.Time `json:"until"`
}

func (s *Server) status(w http.ResponseWriter, r *http.Request, sp *space) error {
	q, err := sp.ws.QueueStatus(r.Context())
	if err != nil {
		return err
	}
	snap, err := sp.ws.ReadSnapshot(r.Context())
	if err != nil {
		return err
	}
	res := statusResponse{Queue: q, Nodes: len(snap.Live()), Links: len(snap.Links), Growth: s.Grower != nil}
	if until, reason := s.paused(); !until.IsZero() {
		res.Paused = &pauseStatus{Reason: reason, Until: until}
	}
	s.write(w, http.StatusOK, res)
	return nil
}

func (s *Server) requeue(w http.ResponseWriter, r *http.Request, sp *space) error {
	n, err := sp.ws.RequeueParked(r.Context())
	if err != nil {
		return err
	}
	if n > 0 && s.Grower != nil {
		s.wake(sp.id)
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

func (s *Server) nodes(w http.ResponseWriter, r *http.Request, sp *space) error {
	snap, err := sp.ws.ReadSnapshot(r.Context())
	if err != nil {
		return err
	}
	out := []nodeSummary{}
	for _, n := range snap.Live() {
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

func (s *Server) node(w http.ResponseWriter, r *http.Request, sp *space) error {
	id := strings.ToLower(r.PathValue("id"))
	if err := tree.CheckIDs(id); err != nil {
		return err
	}
	snap, err := sp.ws.ReadSnapshot(r.Context())
	if err != nil {
		return err
	}
	n := snap.Node(id)
	if n == nil {
		return fmt.Errorf("%w: node %s", errNotFound, id)
	}
	out := nodeResponse{Node: *n, Children: []string{}, Links: []tree.Link{}}
	for _, c := range snap.Children(id) {
		out.Children = append(out.Children, c.ID)
	}
	for _, l := range snap.Links {
		if l.From == id || l.To == id {
			out.Links = append(out.Links, l)
		}
	}
	if r.URL.Query().Get("sources") == "true" && len(n.Owners) > 0 {
		owners := n.Owners[max(0, len(n.Owners)-maxNodeSources):]
		src, err := sp.ws.ReadSources(r.Context(), owners)
		if err != nil {
			return err
		}
		out.Sources = src
	}
	s.write(w, http.StatusOK, out)
	return nil
}
