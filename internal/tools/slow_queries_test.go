package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/alaev-dev/pg-doctor/internal/tools"
)

func TestSlowQueries(t *testing.T) {
	ctx := context.Background()
	admin := adminPool(t)

	mustExec(t, admin, `
		CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
		CREATE TABLE events (
			id      bigserial PRIMARY KEY,
			kind    text NOT NULL,
			payload text NOT NULL
		);
		INSERT INTO events (kind, payload)
		SELECT 'k' || (g % 50), repeat('x', 200) FROM generate_series(1, 20000) g;
		ANALYZE events;`)
	mustExec(t, admin, "SELECT pg_stat_statements_reset()")

	// No index on kind, so every call scans the whole table.
	for i := range 30 {
		if _, err := admin.Exec(ctx, "SELECT count(*) FROM events WHERE kind = $1", fmt.Sprintf("k%d", i%50)); err != nil {
			t.Fatalf("run workload: %v", err)
		}
	}
	// A utility statement whose text carries a literal value.
	mustExec(t, admin, "COMMENT ON TABLE events IS 'secret-comment-value'")

	session := readOnlySession(t)
	const workload = "FROM events WHERE kind = $1"

	t.Run("reports the workload with normalized text", func(t *testing.T) {
		out := callTool[tools.SlowQueriesOutput](t, session, "slow_queries", map[string]any{"limit": 100})
		if !out.Available {
			t.Fatalf("want available=true, got hint %q", out.Hint)
		}
		i := slices.IndexFunc(out.Statements, func(s tools.SlowQuery) bool { return strings.Contains(s.Query, workload) })
		if i < 0 {
			t.Fatalf("want a statement containing %q, got %v", workload, queries(out))
		}
		s := out.Statements[i]
		if s.Calls < 30 || s.QueryID == "" || s.TotalTimeMs <= 0 {
			t.Errorf("want calls>=30, a queryid and total time, got %+v", s)
		}
		if out.StatsSince == "" {
			t.Error("want stats_since to be set")
		}
	})

	t.Run("never returns utility statements or their literals", func(t *testing.T) {
		out := callTool[tools.SlowQueriesOutput](t, session, "slow_queries", map[string]any{"order_by": "calls", "limit": 100})
		raw, _ := json.Marshal(out)
		if strings.Contains(string(raw), "secret-comment-value") {
			t.Fatalf("output leaks a literal from a utility statement: %s", raw)
		}
		for _, s := range out.Statements {
			if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(s.Query)), "COMMENT") {
				t.Errorf("utility statement must not be reported: %q", s.Query)
			}
		}
	})

	t.Run("filters by min_calls", func(t *testing.T) {
		out := callTool[tools.SlowQueriesOutput](t, session, "slow_queries", map[string]any{"min_calls": 1000})
		for _, s := range out.Statements {
			if s.Calls < 1000 {
				t.Errorf("statement with %d calls reported despite min_calls=1000: %q", s.Calls, s.Query)
			}
		}
	})

	t.Run("orders by mean time", func(t *testing.T) {
		out := callTool[tools.SlowQueriesOutput](t, session, "slow_queries", map[string]any{"order_by": "mean_time", "limit": 100})
		if !slices.IsSortedFunc(out.Statements, func(a, b tools.SlowQuery) int {
			return compareDesc(a.MeanTimeMs, b.MeanTimeMs)
		}) {
			t.Errorf("statements are not sorted by mean_time_ms descending")
		}
	})

	t.Run("rejects an unknown sort key as a tool error", func(t *testing.T) {
		msg := callToolExpectError(t, session, "slow_queries", map[string]any{"order_by": "random(); DROP TABLE events"})
		if !strings.Contains(msg, "order_by") {
			t.Errorf("error should name the bad argument, got %q", msg)
		}
	})

	t.Run("explains how to enable the extension when it is missing", func(t *testing.T) {
		mustExec(t, admin, "CREATE DATABASE without_pgss")
		other := readOnlySessionFor(t, databaseDSN(t, "without_pgss"))
		out := callTool[tools.SlowQueriesOutput](t, other, "slow_queries", nil)
		if out.Available || !strings.Contains(out.Hint, "CREATE EXTENSION") {
			t.Errorf("want available=false with a hint, got %+v", out)
		}
	})
}

func queries(out tools.SlowQueriesOutput) []string {
	q := make([]string, 0, len(out.Statements))
	for _, s := range out.Statements {
		q = append(q, s.Query)
	}
	return q
}

func compareDesc(a, b float64) int {
	switch {
	case a > b:
		return -1
	case a < b:
		return 1
	}
	return 0
}

// databaseDSN returns the test DSN pointed at another database on the same server.
func databaseDSN(t *testing.T, name string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	u.Path = "/" + name
	return u.String()
}
