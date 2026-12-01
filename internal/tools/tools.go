// Package tools holds the MCP tools pg-doctor exposes to AI agents.
// Every tool is read-only and returns statistics, never table rows.
package tools

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Querier is the part of *pgxpool.Pool the tools need. It keeps tools testable.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Register adds all pg-doctor tools to the server.
func Register(s *mcp.Server, q Querier) {
	closedWorld := false
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closedWorld}

	mcp.AddTool(s, &mcp.Tool{
		Name:  "unused_indexes",
		Title: "Unused indexes",
		Description: "Lists indexes that have not been scanned since statistics were last reset. " +
			"Indexes that back a constraint (primary key, unique, exclusion) are excluded because they enforce correctness, not only speed. " +
			"Before suggesting a DROP, check stats_since and whether read replicas use the index: replica scans are not counted on the primary.",
		Annotations: readOnly,
	}, unusedIndexesHandler(q))

	mcp.AddTool(s, &mcp.Tool{
		Name:  "slow_queries",
		Title: "Slow queries",
		Description: "Lists the statements that cost this database the most execution time, from pg_stat_statements. " +
			"Query text is normalized: literal values are replaced by $1, $2. Only SELECT, INSERT, UPDATE, DELETE and MERGE are returned; " +
			"utility statements such as DDL or ALTER ROLE are left out because their text can contain secrets. " +
			"Counters are cumulative since stats_since and cover every client, so a high total_time can come from a cheap query that runs very often: compare calls and mean_time_ms. " +
			"If available is false, the extension is missing and hint says what a human has to do; pg-doctor cannot install it. " +
			"hidden_statements counts statements whose text this role may not read.",
		Annotations: readOnly,
	}, slowQueriesHandler(q))

	mcp.AddTool(s, &mcp.Tool{
		Name:  "table_bloat",
		Title: "Table bloat",
		Description: "Estimates wasted space in tables from planner statistics (pg_stats) without reading the tables. " +
			"These are estimates: they are as fresh as the last ANALYZE (see last_analyze) and can be off by 10-20% for tables with wide or variable-width rows. " +
			"Bloat is space the table occupies beyond what its live rows need; plain VACUUM makes it reusable but does not return it to the operating system. " +
			"Before suggesting VACUUM FULL, mention that it holds an ACCESS EXCLUSIVE lock for the whole rewrite; pg_repack avoids that. " +
			"Tables whose column statistics this role cannot see are skipped and counted in tables_without_stats.",
		Annotations: readOnly,
	}, tableBloatHandler(q))

	mcp.AddTool(s, &mcp.Tool{
		Name:  "blocking_locks",
		Title: "Blocking locks",
		Description: "Shows sessions in the current database that wait for a lock, and the sessions that block them (pg_blocking_pids). " +
			"A blocker with waiting=false is a root cause. State 'idle in transaction' means a client opened a transaction and stopped sending commands, usually an application bug or a forgotten console session. " +
			"Query text is never returned because it can contain row values; query_id matches queryid in slow_queries when compute_query_id is on. " +
			"pg-doctor cannot cancel sessions: suggest pg_cancel_backend or pg_terminate_backend to a human, and name the blocker's application and user first. " +
			"The role needs pg_monitor to see sessions of other roles.",
		Annotations: readOnly,
	}, blockingLocksHandler(q))
}

const (
	defaultLimit = 20
	maxLimit     = 100
)

// clampLimit applies the default and the ceiling every list tool shares, so
// one call cannot flood the agent's context.
func clampLimit(n int) int {
	if n <= 0 {
		return defaultLimit
	}
	return min(n, maxLimit)
}

// formatTime renders an optional timestamp as RFC 3339 in UTC, or "" for NULL.
func formatTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
