package postgres

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/asheswook/topictree/internal/store"
	"github.com/asheswook/topictree/internal/store/storetest"
	"github.com/asheswook/topictree/internal/tree"
)

// The tests need a Postgres server with pgvector. With TOPICTREE_PG_DSN set they use
// that server: the role needs CREATEDB, and the tests create and drop their
// own topictree_test_* databases only. Otherwise TestMain starts a throwaway cluster
// with initdb in a temporary directory on a free port (binaries from PATH or
// /opt/homebrew/bin) and removes it afterwards; without the binaries the
// tests are skipped.

var (
	adminDSN string // a DSN for the maintenance database of the test server
	skipWhy  string // non-empty when no server is available
	template string // database with the schema, cloned for each test
)

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, "postgres tests:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	if dsn := os.Getenv("TOPICTREE_PG_DSN"); dsn != "" {
		adminDSN = dsn
	} else {
		stop, dsn, err := startCluster()
		if err != nil {
			return 0, err
		}
		if stop == nil {
			skipWhy = dsn
			return m.Run(), nil
		}
		defer stop()
		adminDSN = dsn
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	template = "topictree_test_template_" + strings.ReplaceAll(tree.NewUUID()[:8], "-", "")
	if err := admin(ctx, "CREATE DATABASE "+template); err != nil {
		return 0, err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := admin(ctx, "DROP DATABASE IF EXISTS "+template+" WITH (FORCE)"); err != nil {
			fmt.Fprintln(os.Stderr, "drop template:", err)
		}
	}()
	s, err := Open(ctx, withDatabase(adminDSN, template))
	if err != nil {
		return 0, err
	}
	s.Close()
	return m.Run(), nil
}

// startCluster runs initdb and starts postgres. It returns a nil stop and a
// reason when the binaries are missing.
func startCluster() (stop func(), dsn string, err error) {
	bin := func(name string) string {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
		if p := filepath.Join("/opt/homebrew/bin", name); fileExists(p) {
			return p
		}
		return ""
	}
	initdb, pgctl := bin("initdb"), bin("pg_ctl")
	if initdb == "" || pgctl == "" {
		return nil, "TOPICTREE_PG_DSN is unset and initdb/pg_ctl were not found", nil
	}
	dir, err := os.MkdirTemp("", "topictreepg")
	if err != nil {
		return nil, "", err
	}
	cleanup := func() { os.RemoveAll(dir) }
	data := filepath.Join(dir, "data")
	if out, err := exec.Command(initdb, "-D", data, "-U", "postgres", "--auth=trust", "-E", "UTF8", "--locale=C").CombinedOutput(); err != nil {
		cleanup()
		return nil, "", fmt.Errorf("initdb: %v\n%s", err, out)
	}
	port, err := freePort()
	if err != nil {
		cleanup()
		return nil, "", err
	}
	opts := fmt.Sprintf("-p %d -k %s -c listen_addresses=127.0.0.1 -c fsync=off -c max_connections=200", port, dir)
	if out, err := exec.Command(pgctl, "start", "-w", "-t", "60", "-D", data, "-l", filepath.Join(dir, "log"), "-o", opts).CombinedOutput(); err != nil {
		cleanup()
		return nil, "", fmt.Errorf("pg_ctl start: %v\n%s", err, out)
	}
	stop = func() {
		if out, err := exec.Command(pgctl, "stop", "-m", "immediate", "-w", "-t", "60", "-D", data).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "pg_ctl stop: %v\n%s", err, out)
		}
		cleanup()
	}
	return stop, fmt.Sprintf("postgres://postgres@127.0.0.1:%d/postgres?sslmode=disable", port), nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func withDatabase(dsn, db string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme == "" {
		return dsn + " dbname=" + db
	}
	u.Path = "/" + db
	return u.String()
}

func admin(ctx context.Context, sql string) error {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(ctx, sql)
	return err
}

// open returns a store on a fresh copy of the template database.
func open(t *testing.T) storetest.Backend {
	t.Helper()
	if skipWhy != "" {
		t.Skip(skipWhy)
	}
	ctx := t.Context()
	name := "topictree_test_" + strings.ReplaceAll(tree.NewUUID(), "-", "")
	// CREATE DATABASE ... TEMPLATE fails while another session uses the
	// template; tests only connect to their copies, so retry briefly.
	var err error
	for range 50 {
		if err = admin(ctx, "CREATE DATABASE "+name+" TEMPLATE "+template); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := admin(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop database: %v", err)
		}
	})
	dsn := withDatabase(adminDSN, name)
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(s.Close)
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
			by := fmt.Sprintf("%d microseconds", d.Microseconds())
			if _, err := s.pool.Exec(ctx, `UPDATE knowledge_tree_queue SET retry_at=retry_at-$2::interval,claimed_until=claimed_until-$2::interval WHERE workspace_id=$1`, workspace, by); err != nil {
				return err
			}
			_, err := s.pool.Exec(ctx, `UPDATE agent_turns SET created_at=created_at-$2::interval WHERE workspace_id=$1`, workspace, by)
			return err
		},
		Ops: func(ctx context.Context, workspace string) ([]storetest.OpRow, error) {
			rows, err := s.pool.Query(ctx, `SELECT op,user_message_id,before::text,after::text FROM knowledge_ops WHERE workspace_id=$1 ORDER BY id`, workspace)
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
				r.Before, r.After = []byte(before), []byte(after)
				out = append(out, r)
			}
			return out, rows.Err()
		},
		Exec: func(ctx context.Context, query string) error {
			_, err := s.pool.Exec(ctx, query)
			return err
		},
		Lock: func(ctx context.Context, workspace string) (func(), error) {
			pool, err := pgxpool.New(ctx, dsn)
			if err != nil {
				return nil, err
			}
			conn, err := pool.Acquire(ctx)
			if err != nil {
				pool.Close()
				return nil, err
			}
			if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1,0))`, workspace+":knowledge-tree"); err != nil {
				conn.Release()
				pool.Close()
				return nil, err
			}
			return func() {
				// Closing the session releases the lock even if the unlock fails.
				_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1,0))`, workspace+":knowledge-tree")
				conn.Release()
				pool.Close()
			}, nil
		},
	}
}

func TestContract(t *testing.T) { storetest.Run(t, open) }
