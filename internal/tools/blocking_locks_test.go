package tools_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/tools"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestBlockingLocks(t *testing.T) {
	ctx := context.Background()
	admin := adminPool(t)
	mustExec(t, admin, `
		CREATE TABLE accounts (id int PRIMARY KEY, balance int NOT NULL, note text NOT NULL);
		INSERT INTO accounts VALUES (1, 100, 'first'), (2, 50, 'second');`)
	session := readOnlySession(t)

	t.Run("reports nothing when no session waits", func(t *testing.T) {
		out := callTool[tools.BlockingLocksOutput](t, session, "blocking_locks", nil)
		if len(out.Waits) != 0 || len(out.Blockers) != 0 {
			t.Fatalf("want no waits, got %+v", out)
		}
	})

	// holder updates a row and keeps its transaction open, the way an
	// application that forgot to commit does.
	holder, holderPID := acquireConn(t, admin)
	mustExecConn(t, holder, "BEGIN")
	mustExecConn(t, holder, "UPDATE accounts SET balance = balance - 10 WHERE id = 1")

	// bystander is idle in a transaction too, but blocks nobody.
	bystander, bystanderPID := acquireConn(t, admin)
	mustExecConn(t, bystander, "BEGIN")
	mustExecConn(t, bystander, "SELECT balance FROM accounts WHERE id = 2")

	// waiter tries to update the same row and blocks. Its statement carries
	// a literal that must never reach the agent.
	waiter, waiterPID := acquireConn(t, admin)
	waiterCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	waiterDone := make(chan error, 1)
	go func() {
		_, err := waiter.Exec(waiterCtx, "UPDATE accounts SET note = 'secret-note-42' WHERE id = 1")
		waiterDone <- err
	}()

	var out tools.BlockingLocksOutput
	eventually(t, 10*time.Second, "the waiter to show up as blocked", func() bool {
		out = callTool[tools.BlockingLocksOutput](t, session, "blocking_locks", nil)
		return len(out.Waits) > 0
	})

	t.Run("names the waiting session, the table and the root blocker", func(t *testing.T) {
		if len(out.Waits) != 1 {
			t.Fatalf("want exactly one wait, got %+v", out.Waits)
		}
		w := out.Waits[0]
		if w.PID != waiterPID || !slices.Contains(w.BlockedBy, holderPID) {
			t.Errorf("want pid %d blocked by %d, got %+v", waiterPID, holderPID, w)
		}
		if w.Relation != "accounts" {
			t.Errorf("want relation accounts, got %q", w.Relation)
		}
		i := slices.IndexFunc(out.Blockers, func(b tools.LockBlocker) bool { return b.PID == holderPID })
		if i < 0 {
			t.Fatalf("want blocker %d in %+v", holderPID, out.Blockers)
		}
		b := out.Blockers[i]
		if b.State != "idle in transaction" || b.Waiting || b.BlockedSessions != 1 {
			t.Errorf("want an idle-in-transaction root blocker of one session, got %+v", b)
		}
	})

	t.Run("does not report a session that blocks nobody", func(t *testing.T) {
		for _, b := range out.Blockers {
			if b.PID == bystanderPID {
				t.Errorf("bystander %d must not be reported as a blocker", bystanderPID)
			}
		}
		for _, w := range out.Waits {
			if w.PID == bystanderPID {
				t.Errorf("bystander %d must not be reported as waiting", bystanderPID)
			}
		}
	})

	t.Run("never returns query text", func(t *testing.T) {
		raw, _ := json.Marshal(out)
		if strings.Contains(string(raw), "secret-note-42") {
			t.Fatalf("output leaks a literal from a query: %s", raw)
		}
	})

	t.Run("filters by wait time", func(t *testing.T) {
		long := callTool[tools.BlockingLocksOutput](t, session, "blocking_locks", map[string]any{"min_wait_seconds": 3600})
		if len(long.Waits) != 0 {
			t.Errorf("no session has waited an hour, got %+v", long.Waits)
		}
	})

	mustExecConn(t, holder, "ROLLBACK")
	if err := <-waiterDone; err != nil {
		t.Fatalf("waiter should finish after the holder rolls back: %v", err)
	}
	mustExecConn(t, bystander, "ROLLBACK")
}

func acquireConn(t *testing.T, pool *pgxpool.Pool) (*pgxpool.Conn, int32) {
	t.Helper()
	conn, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	t.Cleanup(conn.Release)
	var pid int32
	if err := conn.QueryRow(context.Background(), "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatalf("backend pid: %v", err)
	}
	return conn, pid
}

func mustExecConn(t *testing.T, conn *pgxpool.Conn, sql string) {
	t.Helper()
	if _, err := conn.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}
