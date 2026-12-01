package tools_test

import (
	"context"
	"encoding/json"
	"os"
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

// adminPool is a normal read-write connection that tests use to set up a
// situation in the database. Tools never get one.
func adminPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("admin pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// readOnlySession connects the tools to the test database the same way the
// binary does and returns an in-memory MCP client session for them.
func readOnlySession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	return readOnlySessionFor(t, dsn)
}

func readOnlySessionFor(t *testing.T, dsn string) *mcp.ClientSession {
	t.Helper()
	pool, err := db.Connect(context.Background(), dsn, 5*time.Second)
	if err != nil {
		t.Fatalf("read-only pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return newClientSession(t, pool)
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

// callTool calls a tool and decodes its structured output into T. It fails
// the test if the call or the tool returns an error.
func callTool[T any](t *testing.T, s *mcp.ClientSession, name string, args map[string]any) T {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("%s returned an error: %s", name, contentText(res))
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s output %s: %v", name, raw, err)
	}
	return out
}

// callToolExpectError calls a tool that must fail with a tool error (not a
// protocol error) and returns the error text the agent would read.
func callToolExpectError(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	if !res.IsError {
		t.Fatalf("want %s to return a tool error for %v", name, args)
	}
	return contentText(res)
}

func contentText(res *mcp.CallToolResult) string {
	var text string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	return text
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql); err != nil {
		t.Fatalf("exec setup SQL: %v", err)
	}
}

// eventually polls check until it returns true or the timeout expires.
// Statistics in PostgreSQL are updated asynchronously, so tests wait for them.
func eventually(t *testing.T, timeout time.Duration, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
