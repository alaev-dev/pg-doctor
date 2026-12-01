package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/db"
	"github.com/alaev-dev/pg-doctor/internal/testpg"
	"github.com/alaev-dev/pg-doctor/internal/tools"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var dsn string

func TestMain(m *testing.M) { os.Exit(testpg.Main(m, &dsn)) }

// TestUnusedIndexes checks the tool end to end: a real MCP client calls the
// server, which reads a real PostgreSQL through a read-only connection.
func TestUnusedIndexes(t *testing.T) {
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("admin pool: %v", err)
	}
	defer admin.Close()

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

	pool, err := db.Connect(ctx, dsn, 5*time.Second)
	if err != nil {
		t.Fatalf("read-only pool: %v", err)
	}
	defer pool.Close()
	session := newClientSession(t, pool)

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
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "unused_indexes",
			Arguments: map[string]any{"min_size_bytes": -1},
		})
		if err != nil {
			t.Fatalf("call tool: %v", err)
		}
		if !res.IsError {
			t.Fatal("want IsError for negative min_size_bytes")
		}
	})

	t.Run("is advertised as read-only", func(t *testing.T) {
		list, err := session.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("list tools: %v", err)
		}
		i := slices.IndexFunc(list.Tools, func(tl *mcp.Tool) bool { return tl.Name == "unused_indexes" })
		if i < 0 {
			t.Fatal("unused_indexes is not registered")
		}
		if a := list.Tools[i].Annotations; a == nil || !a.ReadOnlyHint {
			t.Error("unused_indexes must carry readOnlyHint")
		}
	})
}

func newClientSession(t *testing.T, q tools.Querier) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()

	server := mcp.NewServer(&mcp.Implementation{Name: "pg-doctor", Version: "test"}, nil)
	tools.Register(server, q)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callUnusedIndexes(t *testing.T, s *mcp.ClientSession, args map[string]any) tools.UnusedIndexesOutput {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "unused_indexes", Arguments: args})
	if err != nil {
		t.Fatalf("call tool: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool returned an error: %+v", res.Content)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var out tools.UnusedIndexesOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode structured content %s: %v", raw, err)
	}
	return out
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

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql); err != nil {
		t.Fatalf("exec setup SQL: %v", err)
	}
}

func indexNames(out tools.UnusedIndexesOutput) []string {
	names := make([]string, 0, len(out.Indexes))
	for _, ix := range out.Indexes {
		names = append(names, ix.Index)
	}
	return names
}
