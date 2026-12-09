// Package postgres stores knowledge trees in Postgres with pgvector, as
// upstream store.ts does: the same tables (schema.sql, from migration 064),
// the same queries, advisory locks and HNSW dense search.
//
// Every method takes an explicit workspace id; callers authorize access. A
// workspace row is created by the first PutMessage for it.
//
// Domain failures are the store package's sentinels (store.ErrStaleRevision,
// store.ErrInvalidSource, store.ErrInvalidEvidence, store.ErrInvalidOperation,
// store.ErrStaleClaim) and tree.ErrSchema for ids and vectors that upstream's
// request schemas would reject. When ctx ends, the error satisfies
// errors.Is(err, ctx.Err()).
package postgres

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/tree"
)

//go:embed schema.sql
var schema string

// Store is a knowledge tree store on a Postgres database. It is safe for
// concurrent use.
type Store struct {
	pool *pgxpool.Pool
}

// Open connects to the database at dsn and creates or updates the schema
// (schema.sql, idempotent). The database needs the pgvector extension
// available. Close the store when done.
func Open(ctx context.Context, dsn string) (*Store, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("postgres: open: %w", err)
	}
	s := &Store{pool: pool}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the connections. It waits for queries in flight.
func (s *Store) Close() { s.pool.Close() }

func (s *Store) migrate(ctx context.Context) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Two processes opening the same new database must not race on CREATE.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('knowledge-tree:schema',0))`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
	return wrap(ctx, "migrate", err)
}

// wrap adds the operation to a driver error and keeps cancellation visible.
func wrap(ctx context.Context, op string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		return fmt.Errorf("postgres: %s: %w (%v)", op, ctx.Err(), err)
	}
	if isDomain(err) {
		return err
	}
	return fmt.Errorf("postgres: %s: %w", op, err)
}

func isDomain(err error) bool {
	for _, d := range []error{tree.ErrSchema, store.ErrStaleRevision, store.ErrInvalidSource, store.ErrInvalidEvidence, store.ErrInvalidOperation, store.ErrStaleClaim, store.ErrUnknownTurn} {
		if errors.Is(err, d) {
			return true
		}
	}
	return false
}

func lockTree(ctx context.Context, tx pgx.Tx, workspace string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, workspace+":knowledge-tree")
	return err
}

func lockQueue(ctx context.Context, tx pgx.Tx, workspace string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, workspace+":knowledge-queue")
	return err
}

// ---------- messages ----------

// PutMessage inserts a message, or replaces every field of the message with
// the same id except its conversation. The workspace row is created if needed.
func (s *Store) PutMessage(ctx context.Context, workspace string, m store.Message) error {
	if err := store.CheckMessage(workspace, m); err != nil {
		return err
	}
	applied := m.AppliedUserIDs
	if applied == nil {
		applied = []string{}
	}
	content, err := tree.TextColumn(m.Content)
	if err != nil {
		return fmt.Errorf("%w: %v", tree.ErrSchema, err)
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces(id) VALUES($1) ON CONFLICT DO NOTHING`, workspace); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO messages(workspace_id,id,conversation_id,task_id,role,sequence,content,synthetic,retention_allowed,response_to_message_id,applied_user_ids)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::uuid[])
			ON CONFLICT(workspace_id,id) DO UPDATE SET task_id=EXCLUDED.task_id,role=EXCLUDED.role,sequence=EXCLUDED.sequence,content=EXCLUDED.content,
				synthetic=EXCLUDED.synthetic,retention_allowed=EXCLUDED.retention_allowed,response_to_message_id=EXCLUDED.response_to_message_id,applied_user_ids=EXCLUDED.applied_user_ids`,
			workspace, m.ID, m.ConversationID, m.TaskID, m.Role, m.Sequence, content, m.Synthetic, m.RetentionAllowed, m.ResponseTo, applied)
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
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockMessages(ctx, tx, workspace); err != nil {
			return err
		}
		out, err = putExchange(ctx, tx, workspace, x)
		return err
	})
	if err != nil {
		return store.StoredExchange{}, wrap(ctx, "put exchange", err)
	}
	return out, nil
}

// lockMessages creates the workspace row if needed and takes the
// workspace's message lock: sequences are assigned under it, so concurrent
// exchanges get distinct, increasing sequences. Lock order: messages, then
// queue (lockQueue).
func lockMessages(ctx context.Context, tx pgx.Tx, workspace string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO workspaces(id) VALUES($1) ON CONFLICT DO NOTHING`, workspace); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, workspace+":messages")
	return err
}

// putExchange is PutExchange inside a transaction holding lockMessages, for
// a checked exchange.
func putExchange(ctx context.Context, tx pgx.Tx, workspace string, x tree.NewExchange) (store.StoredExchange, error) {
	var out store.StoredExchange
	ids := tree.ExchangeIDs(x)
	type row struct {
		id, conversation, role string
		sequence               int
		responseTo             *string
	}
	existing, err := collect(ctx, tx, func(r pgx.Rows) (m row, err error) {
		err = r.Scan(&m.id, &m.conversation, &m.role, &m.sequence, &m.responseTo)
		return m, err
	}, `SELECT id::text,conversation_id::text,role,sequence,response_to_message_id::text FROM messages WHERE workspace_id=$1 AND id=ANY($2::uuid[])`, workspace, ids)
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
		var state string
		err := tx.QueryRow(ctx, `SELECT state FROM knowledge_tree_queue WHERE workspace_id=$1 AND user_message_id=$2`, workspace, x.User.ID).Scan(&state)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
		out.Queued = state == store.QueuePending || state == store.QueueClaimed
		return out, nil
	}
	var last int
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(sequence),0) FROM messages WHERE workspace_id=$1`, workspace).Scan(&last); err != nil {
		return out, err
	}
	out.Sequence, out.Created, out.Queued = last+1, true, true
	for _, m := range store.ExchangeMessages(x, last+1) {
		content, err := tree.TextColumn(m.Content)
		if err != nil {
			return out, fmt.Errorf("%w: %v", tree.ErrSchema, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO messages(workspace_id,id,conversation_id,role,sequence,content,retention_allowed,response_to_message_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
			workspace, m.ID, m.ConversationID, m.Role, m.Sequence, content, m.RetentionAllowed, m.ResponseTo); err != nil {
			return out, err
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO knowledge_tree_queue(workspace_id,user_message_id,conversation_id,sequence) VALUES($1,$2,$3,$4)`,
		workspace, x.User.ID, x.ConversationID, last+1)
	return out, err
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
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces(id) VALUES($1) ON CONFLICT DO NOTHING`, workspace); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM agent_turns WHERE workspace_id=$1 AND created_at<now()-$2::interval`, workspace, ttl()); err != nil {
			return err
		}
		var completed *time.Time
		err := tx.QueryRow(ctx, `INSERT INTO agent_turns(workspace_id,agent,session_id,turn_key,conversation_id,user_message_id,assistant_message_id,prompt)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT(workspace_id,agent,session_id,turn_key) DO UPDATE SET prompt=CASE WHEN agent_turns.completed_at IS NULL THEN excluded.prompt ELSE agent_turns.prompt END
			RETURNING conversation_id::text,user_message_id::text,assistant_message_id::text,completed_at`,
			workspace, t.Agent, t.SessionID, t.Key, tree.ConversationID(t.Agent, t.SessionID), tree.NewUUID(), tree.NewUUID(), prompt).
			Scan(&out.ConversationID, &out.UserMessageID, &out.AssistantMessageID, &completed)
		out.Completed = completed != nil
		return err
	})
	if err != nil {
		return store.PendingTurn{}, wrap(ctx, "record turn", err)
	}
	return out, nil
}

func ttl() string { return fmt.Sprintf("%d microseconds", store.TurnTTL.Microseconds()) }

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
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The message lock orders this against PutExchange; the queue lock
		// against a claim, so an update never lands after its item is claimed.
		if err := lockMessages(ctx, tx, workspace); err != nil {
			return err
		}
		if err := lockQueue(ctx, tx, workspace); err != nil {
			return err
		}
		var conv, user, assistant, prompt string
		var completed *time.Time
		err := tx.QueryRow(ctx, `SELECT conversation_id::text,user_message_id::text,assistant_message_id::text,prompt,completed_at FROM agent_turns
			WHERE workspace_id=$1 AND agent=$2 AND session_id=$3 AND turn_key=$4 AND created_at>=now()-$5::interval`,
			workspace, agent, session, key, ttl()).Scan(&conv, &user, &assistant, &prompt, &completed)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s turn %q of session %q", store.ErrUnknownTurn, agent, key, session)
		}
		if err != nil {
			return err
		}
		if completed == nil {
			out.Exchange, err = putExchange(ctx, tx, workspace, tree.NewExchange{ConversationID: conv,
				User: tree.ExchangeText{ID: user, Text: prompt}, Assistant: []tree.ExchangeText{{ID: assistant, Text: text}}, RetentionAllowed: true})
			if err != nil {
				return err
			}
			out.Outcome = store.ReplyCreated
			_, err = tx.Exec(ctx, `UPDATE agent_turns SET reply=$5,completed_at=now() WHERE workspace_id=$1 AND agent=$2 AND session_id=$3 AND turn_key=$4`, workspace, agent, session, key, text)
			return err
		}
		out.Exchange = store.StoredExchange{UserMessageID: user, AssistantMessageIDs: []string{assistant}}
		var state *string
		var grown bool
		err = tx.QueryRow(ctx, `SELECT m.sequence,q.state,EXISTS(SELECT 1 FROM knowledge_ops o WHERE o.workspace_id=m.workspace_id AND o.user_message_id=m.id)
			FROM messages m LEFT JOIN knowledge_tree_queue q ON q.workspace_id=m.workspace_id AND q.user_message_id=m.id WHERE m.workspace_id=$1 AND m.id=$2`,
			workspace, user).Scan(&out.Exchange.Sequence, &state, &grown)
		if err != nil {
			return err
		}
		st := ""
		if state != nil {
			st = *state
		}
		out.Exchange.Queued = st == store.QueuePending || st == store.QueueClaimed
		if st != store.QueuePending || grown {
			out.Outcome = store.ReplyIgnored
			return nil
		}
		out.Outcome = store.ReplyUpdated
		if _, err := tx.Exec(ctx, `UPDATE messages SET content=$3 WHERE workspace_id=$1 AND id=$2 AND role='assistant'`, workspace, assistant, text); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE agent_turns SET reply=$5 WHERE workspace_id=$1 AND agent=$2 AND session_id=$3 AND turn_key=$4`, workspace, agent, session, key, text)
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
	out, err := collect(ctx, s.pool, scanString, `SELECT DISTINCT workspace_id::text FROM knowledge_tree_queue WHERE state IN ('pending','claimed') ORDER BY 1`)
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
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT memo::text FROM knowledge_tree_memo WHERE workspace_id=$1`, workspace).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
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
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces(id) VALUES($1) ON CONFLICT DO NOTHING`, workspace); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO knowledge_tree_memo(workspace_id,memo) VALUES($1,$2::jsonb) ON CONFLICT(workspace_id) DO UPDATE SET memo=EXCLUDED.memo,updated_at=now()`, workspace, raw)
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
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		snap, err = readSnapshot(ctx, tx, workspace)
		return err
	})
	return snap, wrap(ctx, "read snapshot", err)
}

// readSnapshot runs upstream's five queries. Noise ties on sequence are broken
// by id (upstream leaves them unordered).
func readSnapshot(ctx context.Context, tx pgx.Tx, workspace string) (tree.Snapshot, error) {
	nodes, err := collect(ctx, tx, scanNode, `SELECT id,parent_id,kind,title,aliases,summary,entities,status,merged_into,depth,revision,embedded_sha256,created_sequence,updated_sequence
		FROM knowledge_nodes WHERE workspace_id=$1 ORDER BY created_sequence,id`, workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	members, err := collect(ctx, tx, func(r pgx.Rows) (m store.SequencedMember, err error) {
		err = r.Scan(&m.NodeID, &m.UserMessageID, &m.Role, &m.Sequence)
		return m, err
	}, `SELECT k.node_id,k.user_message_id,k.role,m.sequence FROM knowledge_node_members k JOIN messages m ON m.workspace_id=k.workspace_id AND m.id=k.user_message_id
		WHERE k.workspace_id=$1 ORDER BY m.sequence,k.user_message_id`, workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	links, err := collect(ctx, tx, scanLink, `SELECT from_node,to_node,kind,evidence,confidence::text,revision FROM knowledge_links WHERE workspace_id=$1 ORDER BY created_at,from_node,to_node,kind`, workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	noise, err := collect(ctx, tx, scanString, `SELECT n.user_message_id FROM knowledge_noise n JOIN messages m ON m.workspace_id=n.workspace_id AND m.id=n.user_message_id
		WHERE n.workspace_id=$1 ORDER BY m.sequence,n.user_message_id`, workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	type ents struct {
		id   string
		list []string
	}
	rows, err := collect(ctx, tx, func(r pgx.Rows) (e ents, err error) {
		var raw []byte
		if err = r.Scan(&e.id, &raw); err != nil {
			return e, err
		}
		return e, decodeJSON(raw, &e.list)
	}, `SELECT user_message_id,entities FROM knowledge_entities WHERE workspace_id=$1`, workspace)
	if err != nil {
		return tree.Snapshot{}, err
	}
	entities := make(map[string][]string, len(rows))
	for _, e := range rows {
		entities[e.id] = e.list
	}
	return store.AssembleSnapshot(nodes, members, links, noise, entities), nil
}

func collect[T any](ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, scan func(pgx.Rows) (T, error), sql string, args ...any) ([]T, error) {
	rows, err := q.Query(ctx, sql, args...)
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

func scanString(r pgx.Rows) (s string, err error) {
	err = r.Scan(&s)
	return s, err
}

func decodeJSON(raw []byte, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("decode json column: %w", err)
	}
	return nil
}

func scanNode(r pgx.Rows) (tree.Node, error) {
	var n tree.Node
	var aliases, summary, entities []byte
	err := r.Scan(&n.ID, &n.ParentID, &n.Kind, &n.Title, &aliases, &summary, &entities, &n.Status, &n.MergedInto,
		&n.Depth, &n.Revision, &n.EmbeddedSHA256, &n.CreatedSequence, &n.UpdatedSequence)
	if err != nil {
		return n, err
	}
	for _, c := range []struct {
		raw []byte
		v   any
	}{{aliases, &n.Aliases}, {summary, &n.Summary}, {entities, &n.Entities}} {
		if err := decodeJSON(c.raw, c.v); err != nil {
			return n, err
		}
	}
	return n, nil
}

func scanLink(r pgx.Rows) (tree.Link, error) {
	var l tree.Link
	var evidence []byte
	var confidence string
	if err := r.Scan(&l.From, &l.To, &l.Kind, &evidence, &confidence, &l.Revision); err != nil {
		return l, err
	}
	// upstream: numeric arrives as text and is coerced with Number().
	c, err := strconv.ParseFloat(confidence, 64)
	if err != nil {
		return l, fmt.Errorf("decode confidence: %w", err)
	}
	l.Confidence = c
	return l, decodeJSON(evidence, &l.Evidence)
}

// TreeVersion is a cheap change marker, "<last op id>:<node count>". It moves
// whenever nodes, memberships or links change.
func (s *Store) TreeVersion(ctx context.Context, workspace string) (string, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return "", err
	}
	var ops, nodes int64
	err := s.pool.QueryRow(ctx, `SELECT (SELECT coalesce(max(id),0) FROM knowledge_ops WHERE workspace_id=$1),(SELECT count(*) FROM knowledge_nodes WHERE workspace_id=$1)`, workspace).Scan(&ops, &nodes)
	if err != nil {
		return "", wrap(ctx, "tree version", err)
	}
	return fmt.Sprintf("%d:%d", ops, nodes), nil
}

// ---------- exchange sources ----------

// loadExchanges reads each user message with the assistant messages answering
// it, as upstream loadExchanges.
func loadExchanges(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, workspace string, ids []string) (map[string]store.Exchange, error) {
	unique := tree.Unique(ids)
	out := make(map[string]store.Exchange, len(unique))
	if len(unique) == 0 {
		return out, nil
	}
	heads, err := collect(ctx, q, func(r pgx.Rows) (m store.Message, err error) {
		err = r.Scan(&m.ID, &m.ConversationID, &m.TaskID, &m.Sequence, &m.Content, &m.Synthetic, &m.RetentionAllowed)
		return m, err
	}, `SELECT id,conversation_id,task_id,sequence,content,synthetic,retention_allowed FROM messages WHERE workspace_id=$1 AND role='user' AND id=ANY($2::uuid[])`, workspace, unique)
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
		rows, err := collect(ctx, q, func(r pgx.Rows) (a answer, err error) {
			err = r.Scan(&a.user, &a.m.ID, &a.m.Sequence, &a.m.Content, &a.m.RetentionAllowed)
			return a, err
		}, `SELECT u.id AS user_id,a.id,a.sequence,a.content,a.retention_allowed
			FROM messages u JOIN messages a ON a.workspace_id=u.workspace_id AND a.conversation_id=u.conversation_id AND a.role='assistant' AND a.sequence>u.sequence
			WHERE u.workspace_id=$1 AND u.role='user' AND u.id=ANY($2::uuid[])
			  AND (a.response_to_message_id=u.id OR u.id=ANY(a.applied_user_ids)
			    OR (a.response_to_message_id IS NULL AND cardinality(a.applied_user_ids)=0 AND a.task_id IS NOT DISTINCT FROM u.task_id
			        AND a.sequence<COALESCE((SELECT min(n.sequence) FROM messages n WHERE n.workspace_id=u.workspace_id AND n.conversation_id=u.conversation_id AND n.role='user' AND NOT n.synthetic AND n.task_id IS NOT DISTINCT FROM u.task_id AND n.sequence>u.sequence),9223372036854775807)))
			ORDER BY u.id,a.sequence`, workspace, headIDs)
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
	loaded, err := loadExchanges(ctx, s.pool, workspace, ids)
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

// ApplyOps applies a batch in one transaction, serialized per workspace: read
// the snapshot, check expected revisions (store.ErrStaleRevision) and the
// exchange (store.ErrInvalidSource), check evidence against retained messages
// (store.ErrInvalidEvidence), run the pure ops (store.ErrInvalidOperation
// wrapping the *tree.Error), write the changed rows and append one
// knowledge_ops row per op. Any failure rolls everything back.
func (s *Store) ApplyOps(ctx context.Context, workspace string, req tree.ApplyRequest) (tree.ApplyResult, error) {
	if err := store.CheckApplyRequest(workspace, req); err != nil {
		return tree.ApplyResult{}, err
	}
	var result tree.ApplyResult
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockTree(ctx, tx, workspace); err != nil {
			return err
		}
		current, err := readSnapshot(ctx, tx, workspace)
		if err != nil {
			return err
		}
		if err := store.CheckExpected(current, req.Expected); err != nil {
			return err
		}
		var seq int
		err = tx.QueryRow(ctx, `SELECT sequence FROM messages WHERE workspace_id=$1 AND id=$2 AND role='user' AND NOT synthetic`, workspace, req.UserMessageID).Scan(&seq)
		if errors.Is(err, pgx.ErrNoRows) {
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
		if err := persist(ctx, tx, workspace, store.PlanWrite(current, applied.State, applied.Touched)); err != nil {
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

func logOp(ctx context.Context, tx pgx.Tx, workspace string, user *string, op string, before, after any) error {
	b, err := store.JSONColumn(before)
	if err != nil {
		return err
	}
	a, err := store.JSONColumn(after)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO knowledge_ops(workspace_id,user_message_id,op,before,after) VALUES($1,$2,$3,$4::text::jsonb,$5::text::jsonb)`, workspace, user, op, b, a)
	return err
}

// persist writes a store.Write in its documented order.
func persist(ctx context.Context, tx pgx.Tx, workspace string, w store.Write) error {
	exec := func(sql string, args ...any) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}
	if len(w.Removed) > 0 {
		if err := exec(`DELETE FROM knowledge_links WHERE workspace_id=$1 AND (from_node=ANY($2::uuid[]) OR to_node=ANY($2::uuid[]))`, workspace, w.Removed); err != nil {
			return err
		}
		if err := exec(`DELETE FROM knowledge_node_members WHERE workspace_id=$1 AND node_id=ANY($2::uuid[])`, workspace, w.Removed); err != nil {
			return err
		}
		if err := exec(`SET CONSTRAINTS ALL DEFERRED`); err != nil {
			return err
		}
		if err := exec(`DELETE FROM knowledge_nodes WHERE workspace_id=$1 AND id=ANY($2::uuid[])`, workspace, w.Removed); err != nil {
			return err
		}
	}
	for _, n := range w.Nodes {
		title, aliases, summary, entities, err := nodeColumns(n)
		if err != nil {
			return err
		}
		err = exec(`INSERT INTO knowledge_nodes(workspace_id,id,parent_id,kind,title,aliases,summary,entities,status,merged_into,depth,revision,created_sequence,updated_sequence)
			VALUES($1,$2,$3,$4,$5,$6::text::jsonb,$7::text::jsonb,$8::text::jsonb,$9,$10,$11,$12,$13,$14)
			ON CONFLICT(workspace_id,id) DO UPDATE SET parent_id=EXCLUDED.parent_id,kind=EXCLUDED.kind,title=EXCLUDED.title,aliases=EXCLUDED.aliases,summary=EXCLUDED.summary,entities=EXCLUDED.entities,
				status=EXCLUDED.status,merged_into=EXCLUDED.merged_into,depth=EXCLUDED.depth,revision=EXCLUDED.revision,updated_sequence=EXCLUDED.updated_sequence,updated_at=now()`,
			workspace, n.ID, n.ParentID, string(n.Kind), title, aliases, summary, entities, string(n.Status), n.MergedInto, n.Depth, n.Revision, n.CreatedSequence, n.UpdatedSequence)
		if err != nil {
			return err
		}
	}
	for _, n := range w.Moved {
		if err := exec(`UPDATE knowledge_nodes SET depth=$3,parent_id=$4,updated_at=now() WHERE workspace_id=$1 AND id=$2`, workspace, n.ID, n.Depth, n.ParentID); err != nil {
			return err
		}
	}
	if len(w.Nodes) > 0 {
		ids := make([]string, 0, len(w.Nodes))
		for _, n := range w.Nodes {
			ids = append(ids, n.ID)
		}
		if err := exec(`DELETE FROM knowledge_node_members WHERE workspace_id=$1 AND node_id=ANY($2::uuid[])`, workspace, ids); err != nil {
			return err
		}
		for _, n := range w.Nodes {
			for _, m := range []struct {
				role string
				ids  []string
			}{{store.RoleOwner, n.Owners}, {store.RoleMention, n.Mentions}} {
				for _, id := range m.ids {
					if err := exec(`INSERT INTO knowledge_node_members(workspace_id,node_id,user_message_id,role) VALUES($1,$2,$3,$4)`, workspace, n.ID, id, m.role); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, l := range w.DeleteLinks {
		if err := exec(`DELETE FROM knowledge_links WHERE workspace_id=$1 AND from_node=$2 AND to_node=$3 AND kind=$4`, workspace, l.From, l.To, string(l.Kind)); err != nil {
			return err
		}
	}
	for _, l := range w.PutLinks {
		evidence, err := store.JSONColumn(l.Evidence)
		if err != nil {
			return err
		}
		if err := exec(`DELETE FROM knowledge_links WHERE workspace_id=$1 AND ((from_node=$2 AND to_node=$3 AND kind=$4) OR ($4='reference' AND from_node=$3 AND to_node=$2 AND kind='reference'))`, workspace, l.From, l.To, string(l.Kind)); err != nil {
			return err
		}
		if err := exec(`INSERT INTO knowledge_links(workspace_id,from_node,to_node,kind,evidence,confidence,revision) VALUES($1,$2,$3,$4,$5::text::jsonb,$6::text::numeric,$7)`,
			workspace, l.From, l.To, string(l.Kind), evidence, strconv.FormatFloat(l.Confidence, 'g', -1, 64), l.Revision); err != nil {
			return err
		}
	}
	for _, id := range w.Noise {
		if err := exec(`INSERT INTO knowledge_noise(workspace_id,user_message_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, workspace, id); err != nil {
			return err
		}
	}
	for _, e := range w.Entities {
		ents, err := store.JSONColumn(e.Entities)
		if err != nil {
			return err
		}
		if err := exec(`INSERT INTO knowledge_entities(workspace_id,user_message_id,entities) VALUES($1,$2,$3::text::jsonb) ON CONFLICT(workspace_id,user_message_id) DO UPDATE SET entities=EXCLUDED.entities`, workspace, e.UserMessageID, ents); err != nil {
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

// SetEmbeddings stores each vector only if its node exists, is not merged and
// its current embed text still hashes to the item's sha256; other items are
// reported stale. A vector that is not 1024 finite numbers fails the whole
// call with tree.ErrSchema. EmbedMS is zero.
func (s *Store) SetEmbeddings(ctx context.Context, workspace string, items []store.NodeVector) (store.EmbedResult, error) {
	ids := []string{workspace}
	for _, it := range items {
		ids = append(ids, it.NodeID)
	}
	if err := tree.CheckIDs(ids...); err != nil {
		return store.EmbedResult{}, err
	}
	result := store.EmbedResult{Stored: []string{}, Stale: []string{}}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		nodes, err := collect(ctx, tx, func(r pgx.Rows) (n tree.Node, err error) {
			var aliases, summary []byte
			if err = r.Scan(&n.ID, &n.Title, &aliases, &summary, &n.Status); err != nil {
				return n, err
			}
			if err = decodeJSON(aliases, &n.Aliases); err != nil {
				return n, err
			}
			return n, decodeJSON(summary, &n.Summary)
		}, `SELECT id,title,aliases,summary,status FROM knowledge_nodes WHERE workspace_id=$1 AND id=ANY($2::uuid[]) ORDER BY id FOR UPDATE`, workspace, ids[1:])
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
			if _, err := tx.Exec(ctx, `UPDATE knowledge_nodes SET embedding=$3::text::vector,embedded_sha256=$4 WHERE workspace_id=$1 AND id=$2`, workspace, it.NodeID, pgvector.NewVector(v).String(), it.SHA256); err != nil {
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

// ReadVectors returns the stored vectors of live embedded nodes, by id. A nil
// ids means every such node; an empty one means none.
func (s *Store) ReadVectors(ctx context.Context, workspace string, ids []string) ([]store.StoredVector, error) {
	if err := tree.CheckIDs(append([]string{workspace}, ids...)...); err != nil {
		return nil, err
	}
	sql := `SELECT id,embedded_sha256,embedding::text FROM knowledge_nodes WHERE workspace_id=$1 AND status<>'merged' AND embedding IS NOT NULL`
	args := []any{workspace}
	if ids != nil {
		sql += ` AND id=ANY($2::uuid[])`
		args = append(args, ids)
	}
	out, err := collect(ctx, s.pool, func(r pgx.Rows) (v store.StoredVector, err error) {
		var text string
		if err = r.Scan(&v.ID, &v.SHA256, &text); err != nil {
			return v, err
		}
		v.Vector, err = parseVector(text)
		return v, err
	}, sql+` ORDER BY id`, args...)
	if err != nil {
		return nil, wrap(ctx, "read vectors", err)
	}
	return orEmpty(out), nil
}

// DenseSearch returns up to limit live embedded nodes by cosine similarity to
// vector (1 - cosine distance), best first, ties by id. It uses the HNSW index
// with iterative scan, so on large workspaces the result is approximate.
func (s *Store) DenseSearch(ctx context.Context, workspace string, vector []float64, limit int) ([]tree.SearchHit, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, fmt.Errorf("%w: negative limit %d", tree.ErrSchema, limit)
	}
	v, err := store.StoreVector(vector)
	if err != nil {
		return nil, err
	}
	query := pgvector.NewVector(v).String()
	var hits []tree.SearchHit
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL hnsw.iterative_scan = relaxed_order`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SET LOCAL hnsw.ef_search = 100`); err != nil {
			return err
		}
		hits, err = collect(ctx, tx, func(r pgx.Rows) (h tree.SearchHit, err error) {
			err = r.Scan(&h.ID, &h.Score)
			return h, err
		}, `SELECT id,1-(embedding <=> $2::text::vector) AS score FROM knowledge_nodes WHERE workspace_id=$1 AND status<>'merged' AND embedding IS NOT NULL ORDER BY embedding <=> $2::text::vector,id LIMIT $3`, workspace, query, limit)
		return err
	})
	if err != nil {
		return nil, wrap(ctx, "dense search", err)
	}
	if err := store.CheckScores(hits); err != nil {
		return nil, err
	}
	return orEmpty(hits), nil
}

// parseVector reads pgvector's text output as upstream does with JSON.parse:
// each element is the float64 nearest to the printed decimal.
func parseVector(text string) ([]float64, error) {
	if len(text) < 2 || text[0] != '[' || text[len(text)-1] != ']' {
		return nil, fmt.Errorf("malformed vector %.20q", text)
	}
	parts := strings.Split(text[1:len(text)-1], ",")
	out := make([]float64, len(parts))
	for i, p := range parts {
		x, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return nil, fmt.Errorf("malformed vector: %w", err)
		}
		out[i] = x
	}
	return out, nil
}

func orEmpty[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}

// ---------- queue ----------

// Enqueue adds a real user message of the workspace to the growth queue. An
// existing row is left as it is. Other ids fail with store.ErrInvalidSource.
func (s *Store) Enqueue(ctx context.Context, workspace, userMessage string) (store.EnqueueResult, error) {
	if err := tree.CheckIDs(workspace, userMessage); err != nil {
		return store.EnqueueResult{}, err
	}
	var state string
	err := s.pool.QueryRow(ctx, `INSERT INTO knowledge_tree_queue(workspace_id,user_message_id,conversation_id,sequence)
		SELECT workspace_id,id,conversation_id,sequence FROM messages WHERE workspace_id=$1 AND id=$2 AND role='user' AND NOT synthetic
		ON CONFLICT(workspace_id,user_message_id) DO NOTHING RETURNING state`, workspace, userMessage).Scan(&state)
	if err == nil {
		return store.EnqueueResult{Created: true, State: state}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return store.EnqueueResult{}, wrap(ctx, "enqueue", err)
	}
	err = s.pool.QueryRow(ctx, `SELECT state FROM knowledge_tree_queue WHERE workspace_id=$1 AND user_message_id=$2`, workspace, userMessage).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.EnqueueResult{}, fmt.Errorf("%w: only real user messages of this workspace can be queued", store.ErrInvalidSource)
	}
	if err != nil {
		return store.EnqueueResult{}, wrap(ctx, "enqueue", err)
	}
	return store.EnqueueResult{State: state}, nil
}

// EnqueueBackfill queues every real user message of the workspace that is not
// queued yet and returns how many rows it added.
func (s *Store) EnqueueBackfill(ctx context.Context, workspace string) (int, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return 0, err
	}
	tag, err := s.pool.Exec(ctx, `INSERT INTO knowledge_tree_queue(workspace_id,user_message_id,conversation_id,sequence)
		SELECT workspace_id,id,conversation_id,sequence FROM messages WHERE workspace_id=$1 AND role='user' AND NOT synthetic ORDER BY sequence
		ON CONFLICT(workspace_id,user_message_id) DO NOTHING`, workspace)
	if err != nil {
		return 0, wrap(ctx, "enqueue backfill", err)
	}
	return int(tag.RowsAffected()), nil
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
	workspaces, err := collect(ctx, s.pool, scanString, `SELECT workspace_id FROM knowledge_tree_queue WHERE state IN ('pending','claimed') GROUP BY workspace_id ORDER BY min(sequence),workspace_id LIMIT 32`)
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
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, workspace); err != nil {
			return err
		}
		// Strict per-workspace order: only the lowest-sequence open item can run.
		var id int64
		var state string
		var leased *bool
		var due bool
		err := tx.QueryRow(ctx, `SELECT id,state,claimed_until > now(),retry_at <= now() FROM knowledge_tree_queue WHERE workspace_id=$1 AND state IN ('pending','claimed') ORDER BY sequence,id LIMIT 1`, workspace).Scan(&id, &state, &leased, &due)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if (state == store.QueueClaimed && leased != nil && *leased) || (state == store.QueuePending && !due) {
			return nil
		}
		var until time.Time
		err = tx.QueryRow(ctx, `UPDATE knowledge_tree_queue SET state='claimed',attempts=attempts+1,claim_id=$2,claimed_until=now()+$3::interval,updated_at=now() WHERE id=$1
			RETURNING user_message_id,conversation_id,sequence,attempts,claim_id,claimed_until`, id, tree.NewUUID(), fmt.Sprintf("%d milliseconds", tree.QueueLeaseMS)).
			Scan(&item.UserMessageID, &item.ConversationID, &item.Sequence, &item.Attempts, &item.ClaimID, &until)
		if err != nil {
			return err
		}
		item.ClaimedUntil, ok = store.ISOTime(until), true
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
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, workspace); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE knowledge_tree_queue SET state='done',claimed_until=NULL,claim_id=NULL,last_error=NULL,updated_at=now() WHERE workspace_id=$1 AND user_message_id=$2 AND state='claimed' AND claim_id=$3`, workspace, userMessage, claim)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: queue claim is no longer held", store.ErrStaleClaim)
		}
		return nil
	})
	return wrap(ctx, "finish", err)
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
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, workspace); err != nil {
			return err
		}
		var attempts int
		err := tx.QueryRow(ctx, `SELECT attempts FROM knowledge_tree_queue WHERE workspace_id=$1 AND user_message_id=$2 AND state='claimed' AND claim_id=$3 FOR UPDATE`, workspace, userMessage, claim).Scan(&attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: queue claim is no longer held", store.ErrStaleClaim)
		}
		if err != nil {
			return err
		}
		state, wait := failState(attempts)
		text, err := tree.TextColumn(jsstr.Slice(message, 0, 2000))
		if err != nil {
			return fmt.Errorf("%w: %v", tree.ErrSchema, err)
		}
		var retry time.Time
		err = tx.QueryRow(ctx, `UPDATE knowledge_tree_queue SET state=$3,claimed_until=NULL,claim_id=NULL,last_error=$4,retry_at=now()+$5::interval,updated_at=now() WHERE workspace_id=$1 AND user_message_id=$2 RETURNING retry_at`,
			workspace, userMessage, state, text, fmt.Sprintf("%d milliseconds", wait)).Scan(&retry)
		if err != nil {
			return err
		}
		result = store.FailResult{State: state, Attempts: attempts, RetryAt: store.ISOTime(retry)}
		return nil
	})
	return result, wrap(ctx, "fail", err)
}

func failState(attempts int) (string, int) {
	if attempts >= tree.QueueMaxAttempts {
		return store.QueueParked, 0
	}
	return store.QueuePending, tree.QueueBackoffMS(attempts)
}

// Release gives a claim back without counting the attempt; the item waits 60
// seconds. It fails with store.ErrStaleClaim unless the claim is still held.
func (s *Store) Release(ctx context.Context, workspace, userMessage, claim string) error {
	if err := tree.CheckIDs(workspace, userMessage, claim); err != nil {
		return err
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, workspace); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE knowledge_tree_queue SET state='pending',attempts=GREATEST(attempts-1,0),claimed_until=NULL,claim_id=NULL,retry_at=now()+interval '60 seconds',updated_at=now() WHERE workspace_id=$1 AND user_message_id=$2 AND state='claimed' AND claim_id=$3`, workspace, userMessage, claim)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: queue claim is no longer held", store.ErrStaleClaim)
		}
		return nil
	})
	return wrap(ctx, "release", err)
}

// RequeueParked moves the workspace's parked items back to pending with no
// attempts and returns how many it moved.
func (s *Store) RequeueParked(ctx context.Context, workspace string) (int, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return 0, err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE knowledge_tree_queue SET state='pending',attempts=0,retry_at=now(),updated_at=now() WHERE workspace_id=$1 AND state='parked'`, workspace)
	if err != nil {
		return 0, wrap(ctx, "requeue parked", err)
	}
	return int(tag.RowsAffected()), nil
}

// QueueStatus counts the workspace's queue rows by state.
func (s *Store) QueueStatus(ctx context.Context, workspace string) (store.QueueStatus, error) {
	if err := tree.CheckIDs(workspace); err != nil {
		return store.QueueStatus{}, err
	}
	type count struct {
		state string
		n     int
	}
	rows, err := collect(ctx, s.pool, func(r pgx.Rows) (c count, err error) {
		err = r.Scan(&c.state, &c.n)
		return c, err
	}, `SELECT state,count(*) FROM knowledge_tree_queue WHERE workspace_id=$1 GROUP BY state`, workspace)
	if err != nil {
		return store.QueueStatus{}, wrap(ctx, "queue status", err)
	}
	var st store.QueueStatus
	for _, c := range rows {
		switch c.state {
		case store.QueuePending:
			st.Pending = c.n
		case store.QueueClaimed:
			st.Claimed = c.n
		case store.QueueDone:
			st.Done = c.n
		case store.QueueParked:
			st.Parked = c.n
		}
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
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockTree(ctx, tx, workspace); err != nil {
			return err
		}
		users, err := collect(ctx, tx, scanString, `SELECT id FROM messages WHERE workspace_id=$1 AND role='user' AND id=ANY($2::uuid[])`, workspace, ids)
		if err != nil || len(users) == 0 {
			return err
		}
		// Not grown yet: never grow it.
		if _, err := tx.Exec(ctx, `UPDATE knowledge_tree_queue SET state='done',claim_id=NULL,claimed_until=NULL,last_error='forgotten',updated_at=now() WHERE workspace_id=$1 AND user_message_id=ANY($2::uuid[]) AND state<>'done'`, workspace, users); err != nil {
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
		exec := func(sql string) error {
			_, err := tx.Exec(ctx, sql, workspace, targets)
			return err
		}
		for _, sql := range []string{
			`DELETE FROM knowledge_node_members WHERE workspace_id=$1 AND user_message_id=ANY($2::uuid[])`,
			`DELETE FROM knowledge_noise WHERE workspace_id=$1 AND user_message_id=ANY($2::uuid[])`,
			`DELETE FROM knowledge_entities WHERE workspace_id=$1 AND user_message_id=ANY($2::uuid[])`,
		} {
			if err := exec(sql); err != nil {
				return err
			}
		}
		if err := persist(ctx, tx, workspace, store.PlanWrite(current, forgotten.State, forgotten.Touched)); err != nil {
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
