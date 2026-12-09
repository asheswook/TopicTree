package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/store/storetest"
)

// open returns a store on a fresh database file.
func open(t *testing.T) storetest.Backend {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tree.db")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return storetest.Backend{
		Open: func(id string) (store.Workspace, error) {
			w, err := s.Workspace(id)
			if err != nil {
				return nil, err
			}
			return w, nil
		},
		Queued: s.QueuedWorkspaces,
		Rewind: func(ctx context.Context, workspace string, d time.Duration) error {
			if _, err := s.db.ExecContext(ctx, `UPDATE knowledge_tree_queue SET retry_at=retry_at-?1,claimed_until=claimed_until-?1 WHERE workspace_id=?2`, d.Microseconds(), workspace); err != nil {
				return err
			}
			_, err := s.db.ExecContext(ctx, `UPDATE agent_turns SET created_at=created_at-?1 WHERE workspace_id=?2`, d.Microseconds(), workspace)
			return err
		},
		Ops: func(ctx context.Context, workspace string) ([]storetest.OpRow, error) {
			rows, err := s.db.QueryContext(ctx, `SELECT op,user_message_id,before,after FROM knowledge_ops WHERE workspace_id=? ORDER BY id`, workspace)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var out []storetest.OpRow
			for rows.Next() {
				var r storetest.OpRow
				var before, after string
				if err := rows.Scan(&r.Op, &r.UserMessageID, &before, &after); err != nil {
					return nil, err
				}
				r.Before, r.After = json.RawMessage(before), json.RawMessage(after)
				out = append(out, r)
			}
			return out, rows.Err()
		},
		Exec: func(ctx context.Context, query string) error {
			_, err := s.db.ExecContext(ctx, query)
			return err
		},
		// The write lock covers the whole database file.
		Lock: func(ctx context.Context, _ string) (func(), error) {
			connector, err := sqlite.NewConnector("file:" + path)
			if err != nil {
				return nil, err
			}
			db := sql.OpenDB(connector)
			conn, err := db.Conn(ctx)
			if err != nil {
				db.Close()
				return nil, err
			}
			if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
				conn.Close()
				db.Close()
				return nil, err
			}
			return func() {
				// Rolling back a transaction that wrote nothing cannot lose data.
				_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
				conn.Close()
				db.Close()
			}, nil
		},
	}
}

func TestContract(t *testing.T) { storetest.Run(t, open) }
