package tools_test

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/alaev-dev/pg-doctor/internal/tools"
)

func TestExplainStatement(t *testing.T) {
	ctx := context.Background()
	admin := adminPool(t)
	mustExec(t, admin, `
		CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
		CREATE TABLE invoices (id bigserial PRIMARY KEY, customer_email text NOT NULL, amount numeric NOT NULL);
		INSERT INTO invoices (customer_email, amount)
		SELECT 'c' || g || '@example.com', g FROM generate_series(1, 20000) g;
		ANALYZE invoices;`)
	for _, email := range []string{"c1@example.com", "c2@example.com", "c3@example.com"} {
		if _, err := admin.Exec(ctx, "SELECT id, amount FROM invoices WHERE customer_email = $1", email); err != nil {
			t.Fatalf("workload: %v", err)
		}
	}
	if _, err := admin.Exec(ctx, "UPDATE invoices SET amount = amount + 0 WHERE id = $1", 1); err != nil {
		t.Fatalf("workload: %v", err)
	}
	mustExec(t, admin, "COMMENT ON TABLE invoices IS 'utility statement'")

	session := readOnlySession(t)
	lookup := callTool[tools.SlowQueriesOutput](t, session, "slow_queries", map[string]any{"limit": 100})
	selectID := queryIDContaining(t, lookup, "FROM invoices WHERE customer_email = $1")
	updateID := queryIDContaining(t, lookup, "UPDATE invoices SET amount")

	t.Run("finds the sequential scan behind an unindexed filter", func(t *testing.T) {
		out := callTool[tools.ExplainStatementOutput](t, session, "explain_statement", map[string]any{"queryid": selectID})
		if !slices.Contains(out.SeqScans, "invoices") {
			t.Fatalf("want a seq scan on invoices, got %+v", out.Nodes)
		}
		if !slices.ContainsFunc(out.Nodes, func(n tools.PlanNode) bool { return strings.Contains(n.Condition, "customer_email") }) {
			t.Errorf("want the customer_email filter in the plan, got %+v", out.Nodes)
		}
	})

	t.Run("sees the index once a human creates it", func(t *testing.T) {
		mustExec(t, admin, "CREATE INDEX invoices_customer_email_idx ON invoices (customer_email); ANALYZE invoices;")
		out := callTool[tools.ExplainStatementOutput](t, session, "explain_statement", map[string]any{"queryid": selectID})
		if len(out.SeqScans) != 0 {
			t.Errorf("want no seq scan after the index exists, got %v", out.SeqScans)
		}
		if !slices.ContainsFunc(out.Nodes, func(n tools.PlanNode) bool { return n.Index == "invoices_customer_email_idx" }) {
			t.Errorf("want the new index in the plan, got %+v", out.Nodes)
		}
	})

	t.Run("plans DML without running it", func(t *testing.T) {
		var before string
		if err := admin.QueryRow(ctx, "SELECT sum(amount)::text FROM invoices").Scan(&before); err != nil {
			t.Fatalf("sum: %v", err)
		}
		out := callTool[tools.ExplainStatementOutput](t, session, "explain_statement", map[string]any{"queryid": updateID})
		if len(out.Nodes) == 0 || out.Nodes[0].NodeType != "ModifyTable" {
			t.Errorf("want a ModifyTable plan, got %+v", out.Nodes)
		}
		var after string
		if err := admin.QueryRow(ctx, "SELECT sum(amount)::text FROM invoices").Scan(&after); err != nil {
			t.Fatalf("sum: %v", err)
		}
		if before != after {
			t.Errorf("explaining an UPDATE changed data: %s -> %s", before, after)
		}
	})

	t.Run("does not plan utility statements", func(t *testing.T) {
		var commentID string
		err := admin.QueryRow(ctx, "SELECT queryid::text FROM pg_stat_statements WHERE query LIKE 'COMMENT ON TABLE invoices%' LIMIT 1").Scan(&commentID)
		if err != nil {
			t.Fatalf("find utility statement: %v", err)
		}
		msg := callToolExpectError(t, session, "explain_statement", map[string]any{"queryid": commentID})
		if !strings.Contains(msg, "no statement") {
			t.Errorf("want a 'no statement' error, got %q", msg)
		}
	})

	t.Run("accepts only a numeric id, never SQL", func(t *testing.T) {
		for _, bad := range []string{"1; DROP TABLE invoices", "SELECT 1", ""} {
			callToolExpectError(t, session, "explain_statement", map[string]any{"queryid": bad})
		}
	})

	t.Run("explains an unknown id instead of failing obscurely", func(t *testing.T) {
		msg := callToolExpectError(t, session, "explain_statement", map[string]any{"queryid": "424242"})
		if !strings.Contains(msg, "no statement with queryid 424242") {
			t.Errorf("unexpected error: %q", msg)
		}
	})
}

func queryIDContaining(t *testing.T, out tools.SlowQueriesOutput, fragment string) string {
	t.Helper()
	i := slices.IndexFunc(out.Statements, func(s tools.SlowQuery) bool { return strings.Contains(s.Query, fragment) })
	if i < 0 {
		t.Fatalf("no statement containing %q in %v", fragment, queries(out))
	}
	return out.Statements[i].QueryID
}

func TestExplainStatementRefusesTextWithASemicolon(t *testing.T) {
	ctx := context.Background()
	admin := adminPool(t)
	mustExec(t, admin, `
		CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
		CREATE TABLE ledger (id bigserial PRIMARY KEY, amount numeric NOT NULL);`)
	if _, err := admin.Exec(ctx, "SELECT /* step 1; step 2 */ count(*) FROM ledger WHERE amount > $1", 10); err != nil {
		t.Fatalf("workload: %v", err)
	}
	session := readOnlySession(t)
	id := queryIDContaining(t, callTool[tools.SlowQueriesOutput](t, session, "slow_queries", map[string]any{"limit": 100}), "FROM ledger WHERE amount > $1")
	msg := callToolExpectError(t, session, "explain_statement", map[string]any{"queryid": id})
	if !strings.Contains(msg, "semicolon") {
		t.Errorf("want a refusal that names the semicolon, got %q", msg)
	}
}

func TestExplainStatementExplainsAnUntypedParameter(t *testing.T) {
	ctx := context.Background()
	admin := adminPool(t)
	mustExec(t, admin, `
		CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
		CREATE TABLE labels (id int PRIMARY KEY);`)
	if _, err := admin.Exec(ctx, "SELECT g FROM labels, generate_series(1, 3) g"); err != nil {
		t.Fatalf("workload: %v", err)
	}
	session := readOnlySession(t)
	id := queryIDContaining(t, callTool[tools.SlowQueriesOutput](t, session, "slow_queries", map[string]any{"limit": 100}), "FROM labels, generate_series")
	msg := callToolExpectError(t, session, "explain_statement", map[string]any{"queryid": id})
	if !strings.Contains(msg, "cannot infer the type") {
		t.Errorf("want an explanation of the untyped parameter, got %q", msg)
	}
}

func TestExplainStatementExplainsAMissingSelectPrivilege(t *testing.T) {
	ctx := context.Background()
	admin := adminPool(t)
	mustExec(t, admin, `
		CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
		CREATE TABLE payouts (id bigserial PRIMARY KEY, account text NOT NULL);
		CREATE ROLE monitor_only LOGIN PASSWORD 'pw' IN ROLE pg_monitor;`)
	if _, err := admin.Exec(ctx, "SELECT id FROM payouts WHERE account = $1", "a"); err != nil {
		t.Fatalf("workload: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	u.User = url.UserPassword("monitor_only", "pw")
	session := readOnlySessionFor(t, u.String())
	id := queryIDContaining(t, callTool[tools.SlowQueriesOutput](t, session, "slow_queries", map[string]any{"limit": 100}), "FROM payouts WHERE account = $1")
	msg := callToolExpectError(t, session, "explain_statement", map[string]any{"queryid": id})
	if !strings.Contains(msg, "GRANT SELECT") || !strings.Contains(msg, "payouts") {
		t.Errorf("want the missing privilege named with its fix, got %q", msg)
	}
}
