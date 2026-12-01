package tools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxQueryTextLen caps the statement text returned to the agent, so one huge
// generated query cannot eat its context window.
const maxQueryTextLen = 2000

// SlowQueriesInput is what the agent can pass to slow_queries.
type SlowQueriesInput struct {
	OrderBy  string `json:"order_by,omitempty" jsonschema:"sort key: total_time (default), mean_time, calls or shared_blks_read"`
	MinCalls int64  `json:"min_calls,omitempty" jsonschema:"only report statements executed at least this many times (default 1)"`
	Limit    int    `json:"limit,omitempty" jsonschema:"maximum number of statements to return (default 20, max 100)"`
}

// SlowQuery is one normalized statement from pg_stat_statements.
type SlowQuery struct {
	// QueryID is a string because the 64-bit hash does not fit a JSON number
	// in JavaScript clients.
	QueryID         string  `json:"queryid"`
	Query           string  `json:"query"`
	Calls           int64   `json:"calls"`
	TotalTimeMs     float64 `json:"total_time_ms"`
	MeanTimeMs      float64 `json:"mean_time_ms"`
	Rows            int64   `json:"rows"`
	SharedBlksHit   int64   `json:"shared_blks_hit"`
	SharedBlksRead  int64   `json:"shared_blks_read"`
	ShareOfTotalPct float64 `json:"share_of_total_time_pct"`
}

// SlowQueriesOutput is the structured result of slow_queries.
type SlowQueriesOutput struct {
	// Available is false when pg_stat_statements is not installed or not
	// preloaded. Hint then says what a human has to do.
	Available  bool        `json:"available"`
	Hint       string      `json:"hint,omitempty"`
	Statements []SlowQuery `json:"statements"`
	// HiddenStatements counts statements of other roles whose text this role
	// may not read (it needs pg_read_all_stats, part of pg_monitor).
	HiddenStatements int64  `json:"hidden_statements"`
	StatsSince       string `json:"stats_since,omitempty"`
}

// orderByColumns maps the public sort keys to SQL. Only these fixed strings
// are ever placed into the query text.
var orderByColumns = map[string]string{
	"total_time":       "total_exec_time",
	"mean_time":        "mean_exec_time",
	"calls":            "calls",
	"shared_blks_read": "shared_blks_read",
}

// dmlStatement matches statement text that starts, after optional comments,
// with a plain query or DML keyword. Utility statements (DDL, ALTER ROLE ...
// PASSWORD) are excluded: pg_stat_statements does not replace their literals,
// so their text can carry secrets.
const dmlStatement = `^(\s|/\*([^*]|\*+[^*/])*\*+/|--[^\n]*\n)*(select|with|insert|update|delete|merge|values|table)\M`

const slowQueriesSQL = `
WITH db AS (SELECT oid FROM pg_database WHERE datname = current_database()),
stmts AS (
  SELECT * FROM %[1]s.pg_stat_statements
  WHERE dbid = (SELECT oid FROM db) AND toplevel
),
total AS (SELECT sum(total_exec_time) AS t FROM stmts)
SELECT queryid::text, left(query, %[2]d), calls, total_exec_time, mean_exec_time, rows,
       shared_blks_hit, shared_blks_read,
       CASE WHEN (SELECT t FROM total) > 0 THEN 100 * total_exec_time / (SELECT t FROM total) ELSE 0 END
FROM stmts
WHERE queryid IS NOT NULL
  AND query ~* $3
  AND calls >= $1
ORDER BY %[3]s DESC
LIMIT $2`

const hiddenStatementsSQL = `
SELECT count(*) FROM %s.pg_stat_statements
WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database()) AND queryid IS NULL`

const statementsStatsSinceSQL = `SELECT stats_reset FROM %s.pg_stat_statements_info`

const extensionSchemaSQL = `
SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
WHERE e.extname = 'pg_stat_statements'`

const (
	hintNotInstalled = "pg_stat_statements is not installed in this database. A human has to add it to " +
		"shared_preload_libraries, restart PostgreSQL and run CREATE EXTENSION pg_stat_statements."
	hintNotLoaded = "The pg_stat_statements extension exists but the library is not loaded. A human has to add it to " +
		"shared_preload_libraries and restart PostgreSQL."
)

// SlowQueries runs the queries behind the slow_queries tool.
func SlowQueries(ctx context.Context, q Querier, in SlowQueriesInput) (SlowQueriesOutput, error) {
	orderKey := in.OrderBy
	if orderKey == "" {
		orderKey = "total_time"
	}
	orderCol, ok := orderByColumns[orderKey]
	if !ok {
		return SlowQueriesOutput{}, fmt.Errorf("order_by must be one of total_time, mean_time, calls, shared_blks_read; got %q", in.OrderBy)
	}
	if in.MinCalls < 0 {
		return SlowQueriesOutput{}, fmt.Errorf("min_calls must not be negative, got %d", in.MinCalls)
	}
	minCalls := max(in.MinCalls, 1)

	out := SlowQueriesOutput{Statements: []SlowQuery{}}

	var schema string
	err := q.QueryRow(ctx, extensionSchemaSQL).Scan(&schema)
	if errors.Is(err, pgx.ErrNoRows) {
		out.Hint = hintNotInstalled
		return out, nil
	}
	if err != nil {
		return SlowQueriesOutput{}, fmt.Errorf("find pg_stat_statements schema: %w", err)
	}
	ext := pgx.Identifier{schema}.Sanitize()

	rows, err := q.Query(ctx, fmt.Sprintf(slowQueriesSQL, ext, maxQueryTextLen, orderCol), minCalls, clampLimit(in.Limit), dmlStatement)
	if isNotLoaded(err) {
		out.Hint = hintNotLoaded
		return out, nil
	}
	if err != nil {
		return SlowQueriesOutput{}, fmt.Errorf("query pg_stat_statements: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s SlowQuery
		if err := rows.Scan(&s.QueryID, &s.Query, &s.Calls, &s.TotalTimeMs, &s.MeanTimeMs, &s.Rows,
			&s.SharedBlksHit, &s.SharedBlksRead, &s.ShareOfTotalPct); err != nil {
			return SlowQueriesOutput{}, fmt.Errorf("scan pg_stat_statements row: %w", err)
		}
		out.Statements = append(out.Statements, s)
	}
	if err := rows.Err(); err != nil {
		if isNotLoaded(err) {
			out.Hint = hintNotLoaded
			return out, nil
		}
		return SlowQueriesOutput{}, fmt.Errorf("read pg_stat_statements rows: %w", err)
	}
	out.Available = true

	if err := q.QueryRow(ctx, fmt.Sprintf(hiddenStatementsSQL, ext)).Scan(&out.HiddenStatements); err != nil {
		return SlowQueriesOutput{}, fmt.Errorf("count hidden statements: %w", err)
	}
	var since *time.Time
	if err := q.QueryRow(ctx, fmt.Sprintf(statementsStatsSinceSQL, ext)).Scan(&since); err != nil {
		return SlowQueriesOutput{}, fmt.Errorf("query pg_stat_statements reset time: %w", err)
	}
	out.StatsSince = formatTime(since)
	return out, nil
}

// isNotLoaded reports the error PostgreSQL raises when the extension exists
// but its library is missing from shared_preload_libraries.
func isNotLoaded(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55000" // object_not_in_prerequisite_state
}

func slowQueriesHandler(q Querier) mcp.ToolHandlerFor[SlowQueriesInput, SlowQueriesOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in SlowQueriesInput) (*mcp.CallToolResult, SlowQueriesOutput, error) {
		out, err := SlowQueries(ctx, q, in)
		return nil, out, err
	}
}
