package tools_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/tools"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestUnusedIndexes checks the tool end to end: a real MCP client calls the
// server, which reads a real PostgreSQL through a read-only connection.
func TestUnusedIndexes(t *testing.T) {
	admin := adminPool(t)

	mustExec(t, admin, `
		CREATE TABLE orders (
			id           bigserial PRIMARY KEY,
			customer_id  bigint NOT NULL,
			status       text   NOT NULL,
			external_ref text   NOT NULL
		);
		CREATE INDEX orders_status_idx   ON orders (status);
		CREATE INDEX orders_customer_idx ON orders (customer_id);
		ALTER TABLE orders ADD CONSTRAINT orders_external_ref_key UNIQUE (external_ref);
		INSERT INTO orders (customer_id, status, external_ref)
		SELECT g % 100, 'new', 'ref-' || g FROM generate_series(1, 1000) g;
		ANALYZE orders;`)
	useIndex(t, admin, "orders_customer_idx", "SELECT count(*) FROM orders WHERE customer_id = 7")

	session := readOnlySession(t)

	t.Run("reports only unscanned indexes that do not back a constraint", func(t *testing.T) {
		out := callUnusedIndexes(t, session, map[string]any{"limit": 10})
		got := indexNames(out)

		if !slices.Contains(got, "orders_status_idx") {
			t.Errorf("want orders_status_idx in %v", got)
		}
		for _, notWanted := range []string{"orders_customer_idx", "orders_pkey", "orders_external_ref_key"} {
			if slices.Contains(got, notWanted) {
				t.Errorf("%s must not be reported, got %v", notWanted, got)
			}
		}
	})

	t.Run("filters by minimum size", func(t *testing.T) {
		out := callUnusedIndexes(t, session, map[string]any{"min_size_bytes": 1 << 40})
		if len(out.Indexes) != 0 {
			t.Errorf("want no indexes larger than 1 TiB, got %v", indexNames(out))
		}
	})

	t.Run("rejects negative size as a tool error the agent can read", func(t *testing.T) {
		callToolExpectError(t, session, "unused_indexes", map[string]any{"min_size_bytes": -1})
	})
}

// useIndex runs query with sequential scans disabled, flushes statistics and
// waits until pg_stat_user_indexes shows a scan of index.
func useIndex(t *testing.T, pool *pgxpool.Pool, index, query string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()

	for _, stmt := range []string{"SET enable_seqscan = off", "SET enable_bitmapscan = off", query, "SELECT pg_stat_force_next_flush()"} {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		var scans int64
		err := pool.QueryRow(ctx, "SELECT idx_scan FROM pg_stat_user_indexes WHERE indexrelname = $1", index).Scan(&scans)
		if err != nil {
			t.Fatalf("read idx_scan: %v", err)
		}
		if scans > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still shows 0 scans after running %q", index, query)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func indexNames(out tools.UnusedIndexesOutput) []string {
	names := make([]string, 0, len(out.Indexes))
	for _, ix := range out.Indexes {
		names = append(names, ix.Index)
	}
	return names
}

func callUnusedIndexes(t *testing.T, s *mcp.ClientSession, args map[string]any) tools.UnusedIndexesOutput {
	t.Helper()
	return callTool[tools.UnusedIndexesOutput](t, s, "unused_indexes", args)
}
