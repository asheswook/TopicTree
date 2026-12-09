// Package sqlite stores knowledge trees in a SQLite file with the same
// behaviour as package postgres (upstream store.ts): the same tables
// (schema.sql), row order, queue semantics and errors.
//
// Differences from postgres, by design: writes are serialized for the whole
// database (BEGIN IMMEDIATE) instead of per workspace with advisory locks;
// dense search is an exact cosine top-N computed in Go over every stored
// vector of the workspace instead of an approximate HNSW scan; timestamps are
// taken from the Go clock (time.Now) once per transaction.
//
// Every method takes an explicit workspace id; callers authorize access. A
// workspace row is created by the first PutMessage for it.
//
// Domain failures are the store package's sentinels (store.ErrStaleRevision,
// store.ErrInvalidSource, store.ErrInvalidEvidence, store.ErrInvalidOperation,
// store.ErrStaleClaim) and tree.ErrSchema for ids and vectors that upstream's
// request schemas would reject. When ctx ends, the error satisfies
// errors.Is(err, ctx.Err()).
package sqlite

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"

	"modernc.org/sqlite"

	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

//go:embed schema.sql
var schema string

// Store is a knowledge tree store on a SQLite database file. It is safe for
// concurrent use, also by several processes sharing the file.
type Store struct {
	db *sql.DB
}

// busyTimeout bounds how long a write waits for another writer. Waits also
// end when the caller's context does.
const busyTimeout = 60 * time.Second

// Open opens (creating if needed) the database file at path, switches it to
// WAL mode, turns on foreign keys and creates or updates the schema. Close the
// store when done.
func Open(ctx context.Context, path string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeout.Milliseconds()))
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Set("_txlock", "immediate")
	// The path is a URI path: escape the characters that would end it.
	escaped := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	connector, err := sqlite.NewConnector("file:" + escaped + "?" + q.Encode())
	if err != nil {
		return nil, fmt.Errorf("sqlite: open: %w", err)
	}
	db := sql.OpenDB(connector)
	s := &Store{db: db}
	if err := s.write(ctx, func(tx *sql.Tx, _ int64) error {
		_, err := tx.ExecContext(ctx, schema)
		return err
	}); err != nil {
		db.Close()
		return nil, wrap(ctx, "migrate", err)
	}
	return s, nil
}

// Close closes the database. It waits for queries in flight.
func (s *Store) Close() error { return s.db.Close() }

// write runs fn in a write transaction (BEGIN IMMEDIATE: one writer for the
// whole database at a time). now is the transaction's timestamp in
// microseconds since the Unix epoch, like Postgres now().
func (s *Store) write(ctx context.Context, fn func(tx *sql.Tx, now int64) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx, time.Now().UnixMicro()); err != nil {
		return err
	}
	return tx.Commit()
}

// read runs fn in a read transaction, which sees one consistent snapshot.
func (s *Store) read(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// wrap adds the operation to a driver error and keeps cancellation visible.
func wrap(ctx context.Context, op string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		return fmt.Errorf("sqlite: %s: %w (%v)", op, ctx.Err(), err)
	}
	for _, d := range []error{tree.ErrSchema, store.ErrStaleRevision, store.ErrInvalidSource, store.ErrInvalidEvidence, store.ErrInvalidOperation, store.ErrStaleClaim, store.ErrUnknownTurn} {
		if errors.Is(err, d) {
			return err
		}
	}
	return fmt.Errorf("sqlite: %s: %w", op, err)
}

// jsonIDs encodes ids for `IN (SELECT value FROM json_each(?))`.
func jsonIDs(ids []string) string {
	b, err := json.Marshal(ids)
	if err != nil {
		panic(err) // unreachable: a []string always encodes
	}
	if ids == nil {
		return "[]"
	}
	return string(b)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---------- messages ----------

// PutMessage inserts a message, or replaces every field of the message with
// the same id except its conversation. The workspace row is created if needed.
func (s *Store) PutMessage(ctx context.Context, workspace string, m store.Message) error {
	if err := store.CheckMessage(workspace, m); err != nil {
		return err
	}
	content, err := tree.TextColumn(m.Content)
	if err != nil {
		return fmt.Errorf("%w: %v", tree.ErrSchema, err)
	}
	err = s.write(ctx, func(tx *sql.Tx, now int64) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspaces(id) VALUES(?) ON CONFLICT DO NOTHING`, workspace); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO messages(workspace_id,id,conversation_id,task_id,role,sequence,content,synthetic,retention_allowed,response_to_message_id,applied_user_ids)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(workspace_id,id) DO UPDATE SET task_id=excluded.task_id,role=excluded.role,sequence=excluded.sequence,content=excluded.content,
				synthetic=excluded.synthetic,retention_allowed=excluded.retention_allowed,response_to_message_id=excluded.response_to_message_id,applied_user_ids=excluded.applied_user_ids`,
			workspace, m.ID, m.ConversationID, m.TaskID, m.Role, m.Sequence, content, boolInt(m.Synthetic), boolInt(m.RetentionAllowed), m.ResponseTo, jsonIDs(m.AppliedUserIDs))
		return err
	})
	return wrap(ctx, "put message", err)
}

// PutExchange stores a finished turn and queues it for growth in one
// transaction: the workspace row is created if needed, the user message gets
// the workspace's next sequence (max+1, starting at 1) and the assistant
// messages the ones after it, each answering the user message explicitly.
// Missing message ids are assigned. Storing an exchange whose user message
// already exists in the conversation writes nothing and reports Created
// false (a retried request). A message id used by a different message fails
// with store.ErrInvalidSource; bad ids or texts with tree.ErrSchema.
func (s *Store) PutExchange(ctx context.Context, workspace string, x tree.NewExchange) (store.StoredExchange, error) {
	x, err := tree.CheckExchange(workspace, x)
	if err != nil {
		return store.StoredExchange{}, err
	}
	var out store.StoredExchange
	err = s.write(ctx, func(tx *sql.Tx, now int64) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspaces(id) VALUES(?) ON CONFLICT DO NOTHING`, workspace); err != nil {
			return err
		}
		out, err = putExchange(ctx, tx, now, workspace, x)
		return err
	})
	if err != nil {
		return store.StoredExchange{}, wrap(ctx, "put exchange", err)
	}
	return out, nil
}

// putExchange is PutExchange inside a write transaction, for a checked
// exchange of an existing workspace.
func putExchange(ctx context.Context, tx *sql.Tx, now int64, workspace string, x tree.NewExchange) (store.StoredExchange, error) {
	var out store.StoredExchange
	ids := tree.ExchangeIDs(x)
	type row struct {
		id, conversation, role string
		sequence               int
		responseTo             *string
	}
	existing, err := collect(ctx, tx, func(r *sql.Rows) (m row, err error) {
		err = r.Scan(&m.id, &m.conversation, &m.role, &m.sequence, &m.responseTo)
		return m, err
	}, `SELECT id,conversation_id,role,sequence,response_to_message_id FROM messages WHERE workspace_id=? AND id IN (SELECT value FROM json_each(?))`, workspace, jsonIDs(ids))
	if err != nil {
		return out, err
	}
	// A retry finds its own user message, and maybe its answers; any other
	// use of the ids is a conflict.
	retry := -1
	for i, m := range existing {
		if m.id == x.User.ID && m.role == tree.RoleUser && m.conversation == x.ConversationID {
			retry = i
		}
	}
	for _, m := range existing {
		ok := retry >= 0 // the user message itself, or one of its answers
		if m.id != x.User.ID {
			ok = ok && m.role == tree.RoleAssistant && m.responseTo != nil && *m.responseTo == x.User.ID
		}
		if !ok {
			return out, fmt.Errorf("%w: message id %s is already used", store.ErrInvalidSource, m.id)
		}
	}
	out.UserMessageID, out.AssistantMessageIDs = x.User.ID, ids[1:]
	if retry >= 0 {
		out.Sequence = existing[retry].sequence
		out.Queued, err = queued(ctx, tx, workspace, x.User.ID)
		return out, err
	}
	// BEGIN IMMEDIATE holds the database's write lock, so no other writer
	// can take the same sequence.
	var last int
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(sequence),0) FROM messages WHERE workspace_id=?`, workspace).Scan(&last); err != nil {
		return out, err
	}
	out.Sequence, out.Created, out.Queued = last+1, true, true
	for _, m := range store.ExchangeMessages(x, last+1) {
		content, err := tree.TextColumn(m.Content)
		if err != nil {
			return out, fmt.Errorf("%w: %v", tree.ErrSchema, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO messages(workspace_id,id,conversation_id,role,sequence,content,retention_allowed,response_to_message_id) VALUES(?,?,?,?,?,?,?,?)`,
			workspace, m.ID, m.ConversationID, m.Role, m.Sequence, content, boolInt(m.RetentionAllowed), m.ResponseTo); err != nil {
			return out, err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO knowledge_tree_queue(workspace_id,user_message_id,conversation_id,sequence,retry_at,created_at,updated_at) VALUES(?1,?2,?3,?4,?5,?5,?5)`,
		workspace, x.User.ID, x.ConversationID, last+1, now)
	return out, err
}

// queued reports whether the user message has a pending or claimed queue row.
func queued(ctx context.Context, tx *sql.Tx, workspace, user string) (bool, error) {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM knowledge_tree_queue WHERE workspace_id=? AND user_message_id=?`, workspace, user).Scan(&state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return state == store.QueuePending || state == store.QueueClaimed, nil
}

// ---------- agent turns ----------

// RecordTurn records t as a pending turn of the workspace (creating the
// workspace if needed) and returns its ids: the conversation is
// tree.ConversationID(t.Agent, t.SessionID), the user and assistant message
// ids are assigned on first record. Recording a pending turn again keeps its
// ids and replaces its prompt; a completed turn is left as it is. Turns
// older than store.TurnTTL are dropped first. Bad fields fail with
// tree.ErrSchema.
func (s *Store) RecordTurn(ctx context.Context, workspace string, t tree.AgentTurn) (store.PendingTurn, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return store.PendingTurn{}, err
	}
	if err := tree.CheckTurn(t); err != nil {
		return store.PendingTurn{}, err
	}
	prompt, err := tree.TextColumn(t.Prompt)
	if err != nil {
		return store.PendingTurn{}, fmt.Errorf("%w: %v", tree.ErrSchema, err)
	}
	var out store.PendingTurn
	err = s.write(ctx, func(tx *sql.Tx, now int64) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspaces(id) VALUES(?) ON CONFLICT DO NOTHING`, workspace); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_turns WHERE workspace_id=? AND created_at<?`, workspace, now-store.TurnTTL.Microseconds()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO agent_turns(workspace_id,agent,session_id,turn_key,conversation_id,user_message_id,assistant_message_id,prompt,created_at)
			VALUES(?,?,?,?,?,?,?,?,?)
			ON CONFLICT(workspace_id,agent,session_id,turn_key) DO UPDATE SET prompt=excluded.prompt WHERE agent_turns.completed_at IS NULL`,
			workspace, t.Agent, t.SessionID, t.Key, tree.ConversationID(t.Agent, t.SessionID), tree.NewUUID(), tree.NewUUID(), prompt, now)
		if err != nil {
			return err
		}
		var completed sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT conversation_id,user_message_id,assistant_message_id,completed_at FROM agent_turns WHERE workspace_id=? AND agent=? AND session_id=? AND turn_key=?`,
			workspace, t.Agent, t.SessionID, t.Key).Scan(&out.ConversationID, &out.UserMessageID, &out.AssistantMessageID, &completed)
		out.Completed = completed.Valid
		return err
	})
	if err != nil {
		return store.PendingTurn{}, wrap(ctx, "record turn", err)
	}
	return out, nil
}

// CompleteTurn stores reply as the answer to a recorded turn. The first
// reply stores the exchange (retained) and queues it, as PutExchange does
// (store.ReplyCreated). A later reply replaces the assistant text while the
// exchange's queue item is still pending and no growth op refers to it
// (store.ReplyUpdated); otherwise nothing changes (store.ReplyIgnored). A turn
// that was never recorded or is older than store.TurnTTL fails with
// store.ErrUnknownTurn, bad fields or an empty reply with tree.ErrSchema.
func (s *Store) CompleteTurn(ctx context.Context, workspace, agent, session, key, reply string) (store.CompletedTurn, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return store.CompletedTurn{}, err
	}
	if err := tree.CheckReply(agent, session, key, reply); err != nil {
		return store.CompletedTurn{}, err
	}
	text, err := tree.TextColumn(reply)
	if err != nil {
		return store.CompletedTurn{}, fmt.Errorf("%w: %v", tree.ErrSchema, err)
	}
	var out store.CompletedTurn
	err = s.write(ctx, func(tx *sql.Tx, now int64) error {
		var conv, user, assistant, prompt string
		var completed sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT conversation_id,user_message_id,assistant_message_id,prompt,completed_at FROM agent_turns
			WHERE workspace_id=? AND agent=? AND session_id=? AND turn_key=? AND created_at>=?`,
			workspace, agent, session, key, now-store.TurnTTL.Microseconds()).Scan(&conv, &user, &assistant, &prompt, &completed)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s turn %q of session %q", store.ErrUnknownTurn, agent, key, session)
		}
		if err != nil {
			return err
		}
		if !completed.Valid {
			out.Exchange, err = putExchange(ctx, tx, now, workspace, tree.NewExchange{ConversationID: conv,
				User: tree.ExchangeText{ID: user, Text: prompt}, Assistant: []tree.ExchangeText{{ID: assistant, Text: text}}, RetentionAllowed: true})
			if err != nil {
				return err
			}
			out.Outcome = store.ReplyCreated
			_, err = tx.ExecContext(ctx, `UPDATE agent_turns SET reply=?,completed_at=? WHERE workspace_id=? AND agent=? AND session_id=? AND turn_key=?`, text, now, workspace, agent, session, key)
			return err
		}
		out.Exchange = store.StoredExchange{UserMessageID: user, AssistantMessageIDs: []string{assistant}}
		var state sql.NullString
		var grown bool
		err = tx.QueryRowContext(ctx, `SELECT m.sequence,q.state,EXISTS(SELECT 1 FROM knowledge_ops o WHERE o.workspace_id=m.workspace_id AND o.user_message_id=m.id)
			FROM messages m LEFT JOIN knowledge_tree_queue q ON q.workspace_id=m.workspace_id AND q.user_message_id=m.id WHERE m.workspace_id=? AND m.id=?`,
			workspace, user).Scan(&out.Exchange.Sequence, &state, &grown)
		if err != nil {
			return err
		}
		out.Exchange.Queued = state.String == store.QueuePending || state.String == store.QueueClaimed
		if state.String != store.QueuePending || grown {
			out.Outcome = store.ReplyIgnored
			return nil
		}
		out.Outcome = store.ReplyUpdated
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET content=? WHERE workspace_id=? AND id=? AND role='assistant'`, text, workspace, assistant); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE agent_turns SET reply=? WHERE workspace_id=? AND agent=? AND session_id=? AND turn_key=?`, text, workspace, agent, session, key)
		return err
	})
	if err != nil {
		return store.CompletedTurn{}, wrap(ctx, "complete turn", err)
	}
	return out, nil
}

// QueuedWorkspaces lists the workspaces that have pending or claimed queue
// items, by id.
func (s *Store) QueuedWorkspaces(ctx context.Context) ([]string, error) {
	var out []string
	err := s.read(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = collect(ctx, tx, scanString, `SELECT DISTINCT workspace_id FROM knowledge_tree_queue WHERE state IN ('pending','claimed') ORDER BY workspace_id`)
		return err
	})
	if err != nil {
		return nil, wrap(ctx, "queued workspaces", err)
	}
	return out, nil
}

// ReadMemo returns the workspace's growth memo; an empty map when none was
// saved.
func (s *Store) ReadMemo(ctx context.Context, workspace string) (map[string]int, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return nil, err
	}
	memo := map[string]int{}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT memo FROM knowledge_tree_memo WHERE workspace_id=?`, workspace).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return memo, nil
	}
	if err == nil {
		err = decodeJSON(raw, &memo)
	}
	if err != nil {
		return nil, wrap(ctx, "read memo", err)
	}
	return memo, nil
}

// SaveMemo replaces the workspace's growth memo.
func (s *Store) SaveMemo(ctx context.Context, workspace string, memo map[string]int) error {
	if err := tree.CheckIDs(workspace); err != nil {
		return err
	}
	if memo == nil {
		memo = map[string]int{}
	}
	raw, err := store.JSONColumn(memo)
	if err != nil {
		return fmt.Errorf("%w: %v", tree.ErrSchema, err)
	}
	err = s.write(ctx, func(tx *sql.Tx, now int64) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspaces(id) VALUES(?) ON CONFLICT DO NOTHING`, workspace); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO knowledge_tree_memo(workspace_id,memo,updated_at) VALUES(?,?,?) ON CONFLICT(workspace_id) DO UPDATE SET memo=excluded.memo,updated_at=excluded.updated_at`, workspace, raw, now)
		return err
	})
	return wrap(ctx, "save memo", err)
}

// ---------- snapshot ----------

// ReadSnapshot reads the whole tree of a workspace.
func (s *Store) ReadSnapshot(ctx context.Context, workspace string) (tree.Snapshot, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return tree.Snapshot{}, err
	}
	var snap tree.Snapshot
	err := s.read(ctx, func(tx *sql.Tx) error {
		var err error
		snap, err = readSnapshot(ctx, tx, workspace)
		return err
	})
	return snap, wrap(ctx, "read snapshot", err)
}

// readSnapshot runs upstream's five queries with the same ORDER BY clauses.
func readSnapshot(ctx context.Context, tx *sql.Tx, workspace string) (tree.Snapshot, error) {
	nodes, err := collect(ctx, tx, scanNode, `SELECT id,parent_id,kind,title,aliases,summary,entities,status,merged_into,depth,revision,embedded_sha256,created_sequence,updated_sequence
		FROM knowledge_nodes WHERE workspace_id=? ORDER BY created_sequence,id`, workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	members, err := collect(ctx, tx, func(r *sql.Rows) (m store.SequencedMember, err error) {
		err = r.Scan(&m.NodeID, &m.UserMessageID, &m.Role, &m.Sequence)
		return m, err
	}, `SELECT k.node_id,k.user_message_id,k.role,m.sequence FROM knowledge_node_members k JOIN messages m ON m.workspace_id=k.workspace_id AND m.id=k.user_message_id
		WHERE k.workspace_id=? ORDER BY m.sequence,k.user_message_id`, workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	links, err := collect(ctx, tx, scanLink, `SELECT from_node,to_node,kind,evidence,confidence,revision FROM knowledge_links WHERE workspace_id=? ORDER BY created_at,from_node,to_node,kind`, workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	noise, err := collect(ctx, tx, scanString, `SELECT n.user_message_id FROM knowledge_noise n JOIN messages m ON m.workspace_id=n.workspace_id AND m.id=n.user_message_id
		WHERE n.workspace_id=? ORDER BY m.sequence,n.user_message_id`, workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	type ents struct {
		id   string
		list []string
	}
	rows, err := collect(ctx, tx, func(r *sql.Rows) (e ents, err error) {
		var raw string
		if err = r.Scan(&e.id, &raw); err != nil {
			return e, err
		}
		return e, decodeJSON(raw, &e.list)
	}, `SELECT user_message_id,entities FROM knowledge_entities WHERE workspace_id=?`, workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	entities := make(map[string][]string, len(rows))
	for _, e := range rows {
		entities[e.id] = e.list
	}
	return store.AssembleSnapshot(nodes, members, links, noise, entities), nil
}

func collect[T any](ctx context.Context, tx *sql.Tx, scan func(*sql.Rows) (T, error), query string, args ...any) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanString(r *sql.Rows) (s string, err error) {
	err = r.Scan(&s)
	return s, err
}

// decodeJSON reads a JSON column into its Go type.
func decodeJSON(raw string, v any) error {
	if err := json.Unmarshal([]byte(raw), v); err != nil {
		return fmt.Errorf("decode json column: %w", err)
	}
	return nil
}

func scanNode(r *sql.Rows) (tree.Node, error) {
	var n tree.Node
	var aliases, summary, entities string
	err := r.Scan(&n.ID, &n.ParentID, &n.Kind, &n.Title, &aliases, &summary, &entities, &n.Status, &n.MergedInto,
		&n.Depth, &n.Revision, &n.EmbeddedSHA256, &n.CreatedSequence, &n.UpdatedSequence)
	if err != nil {
		return n, err
	}
	if err := decodeJSON(aliases, &n.Aliases); err != nil {
		return n, err
	}
	if err := decodeJSON(summary, &n.Summary); err != nil {
		return n, err
	}
	return n, decodeJSON(entities, &n.Entities)
}

func scanLink(r *sql.Rows) (tree.Link, error) {
	var l tree.Link
	var evidence string
	if err := r.Scan(&l.From, &l.To, &l.Kind, &evidence, &l.Confidence, &l.Revision); err != nil {
		return l, err
	}
	return l, decodeJSON(evidence, &l.Evidence)
}

// TreeVersion is a cheap change marker, "<last op id>:<node count>". It moves
// whenever nodes, memberships or links change.
func (s *Store) TreeVersion(ctx context.Context, workspace string) (string, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return "", err
	}
	var ops, nodes int64
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT coalesce(max(id),0) FROM knowledge_ops WHERE workspace_id=?1),(SELECT count(*) FROM knowledge_nodes WHERE workspace_id=?1)`, workspace).Scan(&ops, &nodes)
	if err != nil {
		return "", wrap(ctx, "tree version", err)
	}
	return fmt.Sprintf("%d:%d", ops, nodes), nil
}

// ---------- exchange sources ----------

// loadExchanges reads each user message with the assistant messages answering
// it, as upstream loadExchanges.
func loadExchanges(ctx context.Context, tx *sql.Tx, workspace string, ids []string) (map[string]store.Exchange, error) {
	unique := tree.Unique(ids)
	out := make(map[string]store.Exchange, len(unique))
	if len(unique) == 0 {
		return out, nil
	}
	heads, err := collect(ctx, tx, func(r *sql.Rows) (m store.Message, err error) {
		err = r.Scan(&m.ID, &m.ConversationID, &m.TaskID, &m.Sequence, &m.Content, &m.Synthetic, &m.RetentionAllowed)
		return m, err
	}, `SELECT id,conversation_id,task_id,sequence,content,synthetic,retention_allowed FROM messages WHERE workspace_id=? AND role='user' AND id IN (SELECT value FROM json_each(?))`, workspace, jsonIDs(unique))
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*store.Message, len(heads))
	headIDs := make([]string, 0, len(heads))
	for i := range heads {
		byID[heads[i].ID] = &heads[i]
		headIDs = append(headIDs, heads[i].ID)
	}
	answers := map[string][]store.Message{}
	if len(heads) > 0 {
		type answer struct {
			user string
			m    store.Message
		}
		rows, err := collect(ctx, tx, func(r *sql.Rows) (a answer, err error) {
			err = r.Scan(&a.user, &a.m.ID, &a.m.Sequence, &a.m.Content, &a.m.RetentionAllowed)
			return a, err
		}, `SELECT u.id AS user_id,a.id,a.sequence,a.content,a.retention_allowed
			FROM messages u JOIN messages a ON a.workspace_id=u.workspace_id AND a.conversation_id=u.conversation_id AND a.role='assistant' AND a.sequence>u.sequence
			WHERE u.workspace_id=?1 AND u.role='user' AND u.id IN (SELECT value FROM json_each(?2))
			  AND (a.response_to_message_id=u.id OR u.id IN (SELECT value FROM json_each(a.applied_user_ids))
			    OR (a.response_to_message_id IS NULL AND json_array_length(a.applied_user_ids)=0 AND a.task_id IS u.task_id
			        AND a.sequence<COALESCE((SELECT min(n.sequence) FROM messages n WHERE n.workspace_id=u.workspace_id AND n.conversation_id=u.conversation_id AND n.role='user' AND NOT n.synthetic AND n.task_id IS u.task_id AND n.sequence>u.sequence),9223372036854775807)))
			ORDER BY u.id,a.sequence`, workspace, jsonIDs(headIDs))
		if err != nil {
			return nil, err
		}
		for _, a := range rows {
			answers[a.user] = append(answers[a.user], a.m)
		}
	}
	for _, id := range unique {
		out[id] = store.AssembleExchange(id, byID[id], answers[id])
	}
	return out, nil
}

// ReadSources returns the exchange sources of the given user messages, in
// order. A missing, synthetic or not retained exchange has Allowed false and
// no messages.
func (s *Store) ReadSources(ctx context.Context, workspace string, ids []string) ([]tree.ExchangeSource, error) {
	if err := tree.CheckIDs(append([]string{workspace}, ids...)...); err != nil {
		return nil, err
	}
	var loaded map[string]store.Exchange
	err := s.read(ctx, func(tx *sql.Tx) error {
		var err error
		loaded, err = loadExchanges(ctx, tx, workspace, ids)
		return err
	})
	if err != nil {
		return nil, wrap(ctx, "read sources", err)
	}
	out := make([]tree.ExchangeSource, 0, len(ids))
	for _, id := range ids {
		out = append(out, loaded[id].Source)
	}
	return out, nil
}

// ---------- apply ----------

// ApplyOps applies a batch in one transaction: read the snapshot, check
// expected revisions (store.ErrStaleRevision) and the exchange
// (store.ErrInvalidSource), check evidence against retained messages
// (store.ErrInvalidEvidence), run the pure ops (store.ErrInvalidOperation
// wrapping the *tree.Error), write the changed rows and append one
// knowledge_ops row per op. Any failure rolls everything back.
func (s *Store) ApplyOps(ctx context.Context, workspace string, req tree.ApplyRequest) (tree.ApplyResult, error) {
	if err := store.CheckApplyRequest(workspace, req); err != nil {
		return tree.ApplyResult{}, err
	}
	var result tree.ApplyResult
	err := s.write(ctx, func(tx *sql.Tx, now int64) error {
		current, err := readSnapshot(ctx, tx, workspace)
		if err != nil {
			return err
		}
		if err := store.CheckExpected(current, req.Expected); err != nil {
			return err
		}
		var seq int
		err = tx.QueryRowContext(ctx, `SELECT sequence FROM messages WHERE workspace_id=? AND id=? AND role='user' AND NOT synthetic`, workspace, req.UserMessageID).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: exchange source is not a real user message of this workspace", store.ErrInvalidSource)
		}
		if err != nil {
			return err
		}
		exchanges, err := loadExchanges(ctx, tx, workspace, store.BatchExchangeIDs(req))
		if err != nil {
			return err
		}
		applied, err := store.ApplyBatch(current, req, seq, exchanges)
		if err != nil {
			return err
		}
		if err := persist(ctx, tx, workspace, now, store.PlanWrite(current, applied.State, applied.Touched)); err != nil {
			return err
		}
		for _, e := range applied.Log {
			if err := logOp(ctx, tx, workspace, &e.UserMessageID, e.Op, e.Before, e.After); err != nil {
				return err
			}
		}
		result = store.BatchResult(applied)
		return nil
	})
	return result, wrap(ctx, "apply ops", err)
}

func logOp(ctx context.Context, tx *sql.Tx, workspace string, user *string, op string, before, after any) error {
	b, err := store.JSONColumn(before)
	if err != nil {
		return err
	}
	a, err := store.JSONColumn(after)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO knowledge_ops(workspace_id,user_message_id,op,before,after) VALUES(?,?,?,?,?)`, workspace, user, op, b, a)
	return err
}

// persist writes a store.Write in its documented order. Link rows get the
// transaction's timestamp as created_at, kept above every existing link of
// the workspace so that a later transaction never sorts before an earlier one.
func persist(ctx context.Context, tx *sql.Tx, workspace string, now int64, w store.Write) error {
	exec := func(query string, args ...any) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}
	if len(w.Removed) > 0 {
		removed := jsonIDs(w.Removed)
		if err := exec(`DELETE FROM knowledge_links WHERE workspace_id=?1 AND (from_node IN (SELECT value FROM json_each(?2)) OR to_node IN (SELECT value FROM json_each(?2)))`, workspace, removed); err != nil {
			return err
		}
		if err := exec(`DELETE FROM knowledge_node_members WHERE workspace_id=? AND node_id IN (SELECT value FROM json_each(?))`, workspace, removed); err != nil {
			return err
		}
		// Foreign keys among nodes are DEFERRABLE INITIALLY DEFERRED already.
		if err := exec(`DELETE FROM knowledge_nodes WHERE workspace_id=? AND id IN (SELECT value FROM json_each(?))`, workspace, removed); err != nil {
			return err
		}
	}
	for _, n := range w.Nodes {
		title, aliases, summary, entities, err := nodeColumns(n)
		if err != nil {
			return err
		}
		err = exec(`INSERT INTO knowledge_nodes(workspace_id,id,parent_id,kind,title,aliases,summary,entities,status,merged_into,depth,revision,created_sequence,updated_sequence,created_at,updated_at)
			VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13,?14,?15,?15)
			ON CONFLICT(workspace_id,id) DO UPDATE SET parent_id=excluded.parent_id,kind=excluded.kind,title=excluded.title,aliases=excluded.aliases,summary=excluded.summary,entities=excluded.entities,
				status=excluded.status,merged_into=excluded.merged_into,depth=excluded.depth,revision=excluded.revision,updated_sequence=excluded.updated_sequence,updated_at=excluded.updated_at`,
			workspace, n.ID, n.ParentID, string(n.Kind), title, aliases, summary, entities, string(n.Status), n.MergedInto, n.Depth, n.Revision, n.CreatedSequence, n.UpdatedSequence, now)
		if err != nil {
			return err
		}
	}
	for _, n := range w.Moved {
		if err := exec(`UPDATE knowledge_nodes SET depth=?,parent_id=?,updated_at=? WHERE workspace_id=? AND id=?`, n.Depth, n.ParentID, now, workspace, n.ID); err != nil {
			return err
		}
	}
	if len(w.Nodes) > 0 {
		ids := make([]string, 0, len(w.Nodes))
		for _, n := range w.Nodes {
			ids = append(ids, n.ID)
		}
		if err := exec(`DELETE FROM knowledge_node_members WHERE workspace_id=? AND node_id IN (SELECT value FROM json_each(?))`, workspace, jsonIDs(ids)); err != nil {
			return err
		}
		for _, n := range w.Nodes {
			for _, m := range []struct {
				role string
				ids  []string
			}{{store.RoleOwner, n.Owners}, {store.RoleMention, n.Mentions}} {
				for _, id := range m.ids {
					if err := exec(`INSERT INTO knowledge_node_members(workspace_id,node_id,user_message_id,role,created_at) VALUES(?,?,?,?,?)`, workspace, n.ID, id, m.role, now); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, l := range w.DeleteLinks {
		if err := exec(`DELETE FROM knowledge_links WHERE workspace_id=? AND from_node=? AND to_node=? AND kind=?`, workspace, l.From, l.To, string(l.Kind)); err != nil {
			return err
		}
	}
	if len(w.PutLinks) > 0 {
		var last sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT max(created_at) FROM knowledge_links WHERE workspace_id=?`, workspace).Scan(&last); err != nil {
			return err
		}
		created := max(now, last.Int64+1)
		for _, l := range w.PutLinks {
			evidence, err := store.JSONColumn(l.Evidence)
			if err != nil {
				return err
			}
			if err := exec(`DELETE FROM knowledge_links WHERE workspace_id=?1 AND ((from_node=?2 AND to_node=?3 AND kind=?4) OR (?4='reference' AND from_node=?3 AND to_node=?2 AND kind='reference'))`, workspace, l.From, l.To, string(l.Kind)); err != nil {
				return err
			}
			if err := exec(`INSERT INTO knowledge_links(workspace_id,from_node,to_node,kind,evidence,confidence,revision,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`,
				workspace, l.From, l.To, string(l.Kind), evidence, l.Confidence, l.Revision, created, created); err != nil {
				return err
			}
		}
	}
	for _, id := range w.Noise {
		if err := exec(`INSERT INTO knowledge_noise(workspace_id,user_message_id,created_at) VALUES(?,?,?) ON CONFLICT DO NOTHING`, workspace, id, now); err != nil {
			return err
		}
	}
	for _, e := range w.Entities {
		ents, err := store.JSONColumn(e.Entities)
		if err != nil {
			return err
		}
		if err := exec(`INSERT INTO knowledge_entities(workspace_id,user_message_id,entities) VALUES(?,?,?) ON CONFLICT(workspace_id,user_message_id) DO UPDATE SET entities=excluded.entities`, workspace, e.UserMessageID, ents); err != nil {
			return err
		}
	}
	return nil
}

func nodeColumns(n tree.Node) (title, aliases, summary, entities string, err error) {
	if title, err = tree.TextColumn(n.Title); err != nil {
		return
	}
	if aliases, err = store.JSONColumn(n.Aliases); err != nil {
		return
	}
	if summary, err = store.JSONColumn(n.Summary); err != nil {
		return
	}
	entities, err = store.JSONColumn(n.Entities)
	return
}

// ---------- embeddings & dense search ----------

// encodeVector stores a vector as 1024 little-endian float32 values.
func encodeVector(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

func decodeVector(b []byte) ([]float32, error) {
	if len(b) != 4*tree.KnowledgeEmbeddingDimensions {
		return nil, fmt.Errorf("embedding blob has %d bytes, want %d", len(b), 4*tree.KnowledgeEmbeddingDimensions)
	}
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v, nil
}

// SetEmbeddings stores each vector only if its node exists, is not merged and
// its current embed text still hashes to the item's sha256; other items are
// reported stale. A vector that is not 1024 finite numbers fails the whole
// call with tree.ErrSchema. EmbedMS is zero.
func (s *Store) SetEmbeddings(ctx context.Context, workspace string, items []store.NodeVector) (store.EmbedResult, error) {
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.NodeID)
	}
	if err := tree.CheckIDs(append([]string{workspace}, ids...)...); err != nil {
		return store.EmbedResult{}, err
	}
	result := store.EmbedResult{Stored: []string{}, Stale: []string{}}
	err := s.write(ctx, func(tx *sql.Tx, _ int64) error {
		nodes, err := collect(ctx, tx, func(r *sql.Rows) (n tree.Node, err error) {
			var aliases, summary string
			if err = r.Scan(&n.ID, &n.Title, &aliases, &summary, &n.Status); err != nil {
				return n, err
			}
			if err = decodeJSON(aliases, &n.Aliases); err != nil {
				return n, err
			}
			return n, decodeJSON(summary, &n.Summary)
		}, `SELECT id,title,aliases,summary,status FROM knowledge_nodes WHERE workspace_id=? AND id IN (SELECT value FROM json_each(?)) ORDER BY id`, workspace, jsonIDs(ids))
		if err != nil {
			return err
		}
		byID := map[string]tree.Node{}
		for _, n := range nodes {
			byID[n.ID] = n
		}
		for _, it := range items {
			n, ok := byID[it.NodeID]
			if !ok || n.Status == tree.NodeMerged || tree.SHA256Hex(tree.EmbedText(n)) != it.SHA256 {
				result.Stale = append(result.Stale, it.NodeID)
				continue
			}
			v, err := store.StoreVector(it.Vector)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE knowledge_nodes SET embedding=?,embedded_sha256=? WHERE workspace_id=? AND id=?`, encodeVector(v), it.SHA256, workspace, it.NodeID); err != nil {
				return err
			}
			result.Stored = append(result.Stored, it.NodeID)
		}
		return nil
	})
	if err != nil {
		return store.EmbedResult{}, wrap(ctx, "set embeddings", err)
	}
	return result, nil
}

type storedVector struct {
	id, sha256 string
	vector     []float32
}

func readVectors(ctx context.Context, tx *sql.Tx, workspace string, ids []string) ([]storedVector, error) {
	query := `SELECT id,embedded_sha256,embedding FROM knowledge_nodes WHERE workspace_id=? AND status<>'merged' AND embedding IS NOT NULL`
	args := []any{workspace}
	if ids != nil {
		query += ` AND id IN (SELECT value FROM json_each(?))`
		args = append(args, jsonIDs(ids))
	}
	return collect(ctx, tx, func(r *sql.Rows) (v storedVector, err error) {
		var blob []byte
		if err = r.Scan(&v.id, &v.sha256, &blob); err != nil {
			return v, err
		}
		v.vector, err = decodeVector(blob)
		return v, err
	}, query+` ORDER BY id`, args...)
}

// ReadVectors returns the stored vectors of live embedded nodes, by id. A nil
// ids means every such node; an empty one means none.
func (s *Store) ReadVectors(ctx context.Context, workspace string, ids []string) ([]store.StoredVector, error) {
	if err := tree.CheckIDs(append([]string{workspace}, ids...)...); err != nil {
		return nil, err
	}
	var rows []storedVector
	err := s.read(ctx, func(tx *sql.Tx) error {
		var err error
		rows, err = readVectors(ctx, tx, workspace, ids)
		return err
	})
	if err != nil {
		return nil, wrap(ctx, "read vectors", err)
	}
	out := make([]store.StoredVector, 0, len(rows))
	for _, r := range rows {
		out = append(out, store.StoredVector{ID: r.id, SHA256: r.sha256, Vector: store.ReadVector(r.vector)})
	}
	return out, nil
}

// DenseSearch returns up to limit live embedded nodes by cosine similarity to
// vector (1 - cosine distance), best first, ties by id. It is exact: every
// stored vector of the workspace is compared.
func (s *Store) DenseSearch(ctx context.Context, workspace string, vector []float64, limit int) ([]tree.SearchHit, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, fmt.Errorf("%w: negative limit %d", tree.ErrSchema, limit)
	}
	query, err := store.StoreVector(vector)
	if err != nil {
		return nil, err
	}
	var rows []storedVector
	err = s.read(ctx, func(tx *sql.Tx) error {
		var err error
		rows, err = readVectors(ctx, tx, workspace, nil)
		return err
	})
	if err != nil {
		return nil, wrap(ctx, "dense search", err)
	}
	type hit struct {
		id       string
		distance float64
	}
	hits := make([]hit, 0, len(rows))
	for _, r := range rows {
		hits = append(hits, hit{r.id, store.CosineDistance(r.vector, query)})
	}
	// ORDER BY embedding <=> q, id; Postgres sorts NaN after every number.
	slices.SortFunc(hits, func(a, b hit) int {
		an, bn := math.IsNaN(a.distance), math.IsNaN(b.distance)
		switch {
		case an != bn && an:
			return 1
		case an != bn:
			return -1
		case !an && a.distance != b.distance:
			if a.distance < b.distance {
				return -1
			}
			return 1
		}
		return strings.Compare(a.id, b.id)
	})
	out := make([]tree.SearchHit, 0, min(limit, len(hits)))
	for _, h := range hits[:min(limit, len(hits))] {
		out = append(out, tree.SearchHit{ID: h.id, Score: 1 - h.distance})
	}
	if err := store.CheckScores(out); err != nil {
		return nil, err
	}
	return out, nil
}

// ---------- queue ----------

// Enqueue adds a real user message of the workspace to the growth queue. An
// existing row is left as it is. Other ids fail with store.ErrInvalidSource.
func (s *Store) Enqueue(ctx context.Context, workspace, userMessage string) (store.EnqueueResult, error) {
	if err := tree.CheckIDs(workspace, userMessage); err != nil {
		return store.EnqueueResult{}, err
	}
	var result store.EnqueueResult
	err := s.write(ctx, func(tx *sql.Tx, now int64) error {
		err := tx.QueryRowContext(ctx, `INSERT INTO knowledge_tree_queue(workspace_id,user_message_id,conversation_id,sequence,retry_at,created_at,updated_at)
			SELECT workspace_id,id,conversation_id,sequence,?3,?3,?3 FROM messages WHERE workspace_id=?1 AND id=?2 AND role='user' AND NOT synthetic
			ON CONFLICT(workspace_id,user_message_id) DO NOTHING RETURNING state`, workspace, userMessage, now).Scan(&result.State)
		if err == nil {
			result.Created = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT state FROM knowledge_tree_queue WHERE workspace_id=? AND user_message_id=?`, workspace, userMessage).Scan(&result.State)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: only real user messages of this workspace can be queued", store.ErrInvalidSource)
		}
		return err
	})
	if err != nil {
		return store.EnqueueResult{}, wrap(ctx, "enqueue", err)
	}
	return result, nil
}

// EnqueueBackfill queues every real user message of the workspace that is not
// queued yet and returns how many rows it added.
func (s *Store) EnqueueBackfill(ctx context.Context, workspace string) (int, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return 0, err
	}
	var n int64
	err := s.write(ctx, func(tx *sql.Tx, now int64) error {
		r, err := tx.ExecContext(ctx, `INSERT INTO knowledge_tree_queue(workspace_id,user_message_id,conversation_id,sequence,retry_at,created_at,updated_at)
			SELECT workspace_id,id,conversation_id,sequence,?2,?2,?2 FROM messages WHERE workspace_id=?1 AND role='user' AND NOT synthetic ORDER BY sequence
			ON CONFLICT(workspace_id,user_message_id) DO NOTHING`, workspace, now)
		if err != nil {
			return err
		}
		n, err = r.RowsAffected()
		return err
	})
	if err != nil {
		return 0, wrap(ctx, "enqueue backfill", err)
	}
	return int(n), nil
}

// ClaimNext claims the next queue item. With a workspace, only the
// workspace's lowest-sequence open item is considered: it is claimed if it is
// pending and due, or claimed with an expired lease (which counts as another
// attempt). With workspace "", up to 32 workspaces with open items are tried
// in order of their lowest open sequence. ok is false when nothing can run.
func (s *Store) ClaimNext(ctx context.Context, workspace string) (item store.QueueItem, ok bool, err error) {
	if workspace != "" {
		if err := tree.CheckIDs(workspace); err != nil {
			return item, false, err
		}
		return s.claimWorkspace(ctx, workspace)
	}
	var workspaces []string
	err = s.read(ctx, func(tx *sql.Tx) error {
		var err error
		workspaces, err = collect(ctx, tx, scanString, `SELECT workspace_id FROM knowledge_tree_queue WHERE state IN ('pending','claimed') GROUP BY workspace_id ORDER BY min(sequence),workspace_id LIMIT 32`)
		return err
	})
	if err != nil {
		return item, false, wrap(ctx, "claim next", err)
	}
	for _, w := range workspaces {
		if item, ok, err = s.claimWorkspace(ctx, w); err != nil || ok {
			return item, ok, err
		}
	}
	return item, false, nil
}

func (s *Store) claimWorkspace(ctx context.Context, workspace string) (item store.QueueItem, ok bool, err error) {
	err = s.write(ctx, func(tx *sql.Tx, now int64) error {
		// Strict per-workspace order: only the lowest-sequence open item can run.
		var id int64
		var state string
		var until sql.NullInt64
		var retry int64
		err := tx.QueryRowContext(ctx, `SELECT id,state,claimed_until,retry_at FROM knowledge_tree_queue WHERE workspace_id=? AND state IN ('pending','claimed') ORDER BY sequence,id LIMIT 1`, workspace).Scan(&id, &state, &until, &retry)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		leased := until.Valid && until.Int64 > now
		if (state == store.QueueClaimed && leased) || (state == store.QueuePending && retry > now) {
			return nil
		}
		var claimedUntil int64
		err = tx.QueryRowContext(ctx, `UPDATE knowledge_tree_queue SET state='claimed',attempts=attempts+1,claim_id=?,claimed_until=?,updated_at=? WHERE id=?
			RETURNING user_message_id,conversation_id,sequence,attempts,claim_id,claimed_until`, tree.NewUUID(), now+tree.QueueLeaseMS*1000, now, id).
			Scan(&item.UserMessageID, &item.ConversationID, &item.Sequence, &item.Attempts, &item.ClaimID, &claimedUntil)
		if err != nil {
			return err
		}
		item.ClaimedUntil, ok = store.ISOTime(time.UnixMicro(claimedUntil)), true
		return nil
	})
	if err != nil {
		return store.QueueItem{}, false, wrap(ctx, "claim", err)
	}
	return item, ok, nil
}

// Finish marks a claimed item done. It fails with store.ErrStaleClaim unless
// the claim is still held.
func (s *Store) Finish(ctx context.Context, workspace, userMessage, claim string) error {
	if err := tree.CheckIDs(workspace, userMessage, claim); err != nil {
		return err
	}
	err := s.write(ctx, func(tx *sql.Tx, now int64) error {
		r, err := tx.ExecContext(ctx, `UPDATE knowledge_tree_queue SET state='done',claimed_until=NULL,claim_id=NULL,last_error=NULL,updated_at=? WHERE workspace_id=? AND user_message_id=? AND state='claimed' AND claim_id=?`, now, workspace, userMessage, claim)
		return staleClaim(r, err)
	})
	return wrap(ctx, "finish", err)
}

func staleClaim(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: queue claim is no longer held", store.ErrStaleClaim)
	}
	return nil
}

// Fail records a failed attempt: the item waits tree.QueueBackoffMS(attempts)
// and is retried, or, once tree.QueueMaxAttempts attempts were made, is parked
// and the workspace's queue moves on. The error text is cut to 2000 UTF-16
// units. It fails with store.ErrStaleClaim unless the claim is still held.
func (s *Store) Fail(ctx context.Context, workspace, userMessage, claim, message string) (store.FailResult, error) {
	if err := tree.CheckIDs(workspace, userMessage, claim); err != nil {
		return store.FailResult{}, err
	}
	var result store.FailResult
	err := s.write(ctx, func(tx *sql.Tx, now int64) error {
		var attempts int
		err := tx.QueryRowContext(ctx, `SELECT attempts FROM knowledge_tree_queue WHERE workspace_id=? AND user_message_id=? AND state='claimed' AND claim_id=?`, workspace, userMessage, claim).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: queue claim is no longer held", store.ErrStaleClaim)
		}
		if err != nil {
			return err
		}
		state, wait := store.QueuePending, tree.QueueBackoffMS(attempts)
		if attempts >= tree.QueueMaxAttempts {
			state, wait = store.QueueParked, 0
		}
		text, err := tree.TextColumn(jsstr.Slice(message, 0, 2000))
		if err != nil {
			return fmt.Errorf("%w: %v", tree.ErrSchema, err)
		}
		retry := now + int64(wait)*1000
		_, err = tx.ExecContext(ctx, `UPDATE knowledge_tree_queue SET state=?,claimed_until=NULL,claim_id=NULL,last_error=?,retry_at=?,updated_at=? WHERE workspace_id=? AND user_message_id=?`,
			state, text, retry, now, workspace, userMessage)
		if err != nil {
			return err
		}
		result = store.FailResult{State: state, Attempts: attempts, RetryAt: store.ISOTime(time.UnixMicro(retry))}
		return nil
	})
	return result, wrap(ctx, "fail", err)
}

// Release gives a claim back without counting the attempt; the item waits 60
// seconds. It fails with store.ErrStaleClaim unless the claim is still held.
func (s *Store) Release(ctx context.Context, workspace, userMessage, claim string) error {
	if err := tree.CheckIDs(workspace, userMessage, claim); err != nil {
		return err
	}
	err := s.write(ctx, func(tx *sql.Tx, now int64) error {
		r, err := tx.ExecContext(ctx, `UPDATE knowledge_tree_queue SET state='pending',attempts=max(attempts-1,0),claimed_until=NULL,claim_id=NULL,retry_at=?,updated_at=? WHERE workspace_id=? AND user_message_id=? AND state='claimed' AND claim_id=?`,
			now+60_000_000, now, workspace, userMessage, claim)
		return staleClaim(r, err)
	})
	return wrap(ctx, "release", err)
}

// RequeueParked moves the workspace's parked items back to pending with no
// attempts and returns how many it moved.
func (s *Store) RequeueParked(ctx context.Context, workspace string) (int, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return 0, err
	}
	var n int64
	err := s.write(ctx, func(tx *sql.Tx, now int64) error {
		r, err := tx.ExecContext(ctx, `UPDATE knowledge_tree_queue SET state='pending',attempts=0,retry_at=?1,updated_at=?1 WHERE workspace_id=?2 AND state='parked'`, now, workspace)
		if err != nil {
			return err
		}
		n, err = r.RowsAffected()
		return err
	})
	if err != nil {
		return 0, wrap(ctx, "requeue parked", err)
	}
	return int(n), nil
}

// QueueStatus counts the workspace's queue rows by state.
func (s *Store) QueueStatus(ctx context.Context, workspace string) (store.QueueStatus, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return store.QueueStatus{}, err
	}
	var st store.QueueStatus
	err := s.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT state,count(*) FROM knowledge_tree_queue WHERE workspace_id=? GROUP BY state`, workspace)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var state string
			var n int
			if err := rows.Scan(&state, &n); err != nil {
				return err
			}
			switch state {
			case store.QueuePending:
				st.Pending = n
			case store.QueueClaimed:
				st.Claimed = n
			case store.QueueDone:
				st.Done = n
			case store.QueueParked:
				st.Parked = n
			}
		}
		return rows.Err()
	})
	if err != nil {
		return store.QueueStatus{}, wrap(ctx, "queue status", err)
	}
	return st, nil
}

// ---------- forget ----------

// Forget removes exchanges from the tree (memory deletion or suppression):
// their memberships, the facts and links citing them, and nodes left empty.
// Their queue rows are marked done so they are not grown again. The change is
// logged as one "forget" operation. Ids that are not user messages of the
// workspace are ignored.
func (s *Store) Forget(ctx context.Context, workspace string, ids []string) (store.ForgetResult, error) {
	if err := tree.CheckIDs(append([]string{workspace}, ids...)...); err != nil {
		return store.ForgetResult{}, err
	}
	result := store.ForgetResult{Touched: []string{}, Removed: []string{}}
	if len(ids) == 0 {
		return result, nil
	}
	err := s.write(ctx, func(tx *sql.Tx, now int64) error {
		users, err := collect(ctx, tx, scanString, `SELECT id FROM messages WHERE workspace_id=? AND role='user' AND id IN (SELECT value FROM json_each(?))`, workspace, jsonIDs(ids))
		if err != nil || len(users) == 0 {
			return err
		}
		// Not grown yet: never grow it.
		if _, err := tx.ExecContext(ctx, `UPDATE knowledge_tree_queue SET state='done',claim_id=NULL,claimed_until=NULL,last_error='forgotten',updated_at=? WHERE workspace_id=? AND user_message_id IN (SELECT value FROM json_each(?)) AND state<>'done'`, now, workspace, jsonIDs(users)); err != nil {
			return err
		}
		current, err := readSnapshot(ctx, tx, workspace)
		if err != nil {
			return err
		}
		targets := store.ForgetTargets(current, store.InOrder(ids, users))
		if len(targets) == 0 {
			return nil
		}
		forgotten, err := tree.ForgetExchanges(current, targets)
		if err != nil {
			return err
		}
		for _, query := range []string{
			`DELETE FROM knowledge_node_members WHERE workspace_id=? AND user_message_id IN (SELECT value FROM json_each(?))`,
			`DELETE FROM knowledge_noise WHERE workspace_id=? AND user_message_id IN (SELECT value FROM json_each(?))`,
			`DELETE FROM knowledge_entities WHERE workspace_id=? AND user_message_id IN (SELECT value FROM json_each(?))`,
		} {
			if _, err := tx.ExecContext(ctx, query, workspace, jsonIDs(targets)); err != nil {
				return err
			}
		}
		if err := persist(ctx, tx, workspace, now, store.PlanWrite(current, forgotten.State, forgotten.Touched)); err != nil {
			return err
		}
		before, after := store.ForgetImages(current, forgotten, targets)
		if err := logOp(ctx, tx, workspace, nil, "forget", before, after); err != nil {
			return err
		}
		result = store.ForgetResult{Touched: forgotten.Touched, Removed: tree.Unique(forgotten.Removed)}
		return nil
	})
	if err != nil {
		return store.ForgetResult{}, wrap(ctx, "forget", err)
	}
	return result, nil
}
