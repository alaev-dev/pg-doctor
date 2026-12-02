package server

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const diagnoseSlowDatabase = `Find out why this PostgreSQL database is slow, using only the pg-doctor tools.

1. Call slow_queries (order_by total_time). For the top statements, compare calls with mean_time_ms: a slow statement and a cheap statement that runs very often call for different fixes. Note stats_since.
2. For the heaviest statements, call explain_statement with their queryid. A Seq Scan on a large table with a selective filter suggests a missing index: confirm with describe_table that no index covers the column, then say which index would help and why.
3. Call blocking_locks. If sessions wait, name the root blocker (waiting=false), its application, user and state, and how long its transaction has been open.
4. Call table_bloat. Large bloat on a table that appears in the slow statements makes scans slower; say whether VACUUM is enough or a rewrite is needed, and what that locks.
   If a table keeps many dead rows although it was vacuumed recently, call vacuum_health: an old horizon holder (often a session idle in transaction) keeps VACUUM, VACUUM FULL and pg_repack from removing them, so name it before suggesting any vacuum.
5. Call replication_status if reads go to replicas or disk usage grows.
6. Call unused_indexes only if writes are slow or disk is the concern.

%sReport:
- the most likely cause, with the numbers that support it;
- other findings, ordered by impact;
- for each fix: the statement a human would run, what it locks, and how to check it worked;
- what the data cannot tell you (statistics reset time, replicas, estimates).`

const investigateLocks = `Requests in this database hang. Use pg-doctor to find out why.

1. Call blocking_locks. If nothing waits, say so and stop: the problem is elsewhere (CPU, I/O, network, the application's connection pool).
2. Build the chain from waiting sessions to blockers. The root blockers are those with waiting=false.
3. For each root blocker report pid, application, user, state and transaction_seconds. 'idle in transaction' means a client opened a transaction and stopped sending commands.
4. Recommend what a human should do: ask the owning team first, then pg_cancel_backend(pid), and pg_terminate_backend(pid) only if cancel does not help. Mention idle_in_transaction_session_timeout and lock_timeout as prevention.

Do not guess what the blocked statements do: pg-doctor deliberately does not show query text. Use query_id with slow_queries if you need the statement shape.`

func registerPrompts(s *mcp.Server) {
	s.AddPrompt(&mcp.Prompt{
		Name:        "diagnose_slow_database",
		Title:       "Diagnose a slow database",
		Description: "Step-by-step investigation of a slow PostgreSQL database with pg-doctor's tools, ending in a ranked list of causes and fixes for a human to apply.",
		Arguments: []*mcp.PromptArgument{{
			Name:        "symptom",
			Description: "What the user sees, for example 'checkout API p99 went from 80ms to 2s after the deploy'. Optional.",
		}},
	}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		symptom := ""
		if s := req.Params.Arguments["symptom"]; s != "" {
			symptom = fmt.Sprintf("The user reports: %q. Keep it in mind when ranking causes.\n\n", s)
		}
		return userPrompt("Diagnose a slow database", fmt.Sprintf(diagnoseSlowDatabase, symptom)), nil
	})

	s.AddPrompt(&mcp.Prompt{
		Name:        "investigate_locks",
		Title:       "Investigate hanging requests",
		Description: "Find the root blocker when requests to the database hang, and what a human should do about it.",
	}, func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return userPrompt("Investigate hanging requests", investigateLocks), nil
	})
}

func userPrompt(description, text string) *mcp.GetPromptResult {
	return &mcp.GetPromptResult{
		Description: description,
		Messages:    []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: text}}},
	}
}
