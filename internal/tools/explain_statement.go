package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxPlanNodes = 200

type ExplainStatementInput struct {
	QueryID string `json:"queryid" jsonschema:"queryid of a statement reported by slow_queries"`
}

type PlanNode struct {
	Depth         int     `json:"depth"`
	NodeType      string  `json:"node_type"`
	Relation      string  `json:"relation,omitempty"`
	Index         string  `json:"index,omitempty"`
	EstimatedRows float64 `json:"estimated_rows"`
	TotalCost     float64 `json:"total_cost"`
	Condition     string  `json:"condition,omitempty"`
}

type ExplainStatementOutput struct {
	QueryID       string     `json:"queryid"`
	Query         string     `json:"query"`
	TotalCost     float64    `json:"total_cost"`
	EstimatedRows float64    `json:"estimated_rows"`
	SeqScans      []string   `json:"seq_scans" jsonschema:"tables the plan reads in full"`
	Nodes         []PlanNode `json:"nodes" jsonschema:"plan tree flattened depth first; depth gives the nesting"`
	Truncated     bool       `json:"truncated"`
}

type RawConnPool interface {
	Acquire(ctx context.Context) (*pgxpool.Conn, error)
}

const statementTextSQL = `
SELECT query FROM %s.pg_stat_statements
WHERE queryid = $1
  AND dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
  AND toplevel
  AND query ~* $2
  AND query NOT LIKE '/* pg-doctor */%%'
LIMIT 1`

var queryIDPattern = regexp.MustCompile(`^-?[0-9]{1,20}$`)

func ExplainStatement(ctx context.Context, q Querier, in ExplainStatementInput) (ExplainStatementOutput, error) {
	if !queryIDPattern.MatchString(in.QueryID) {
		return ExplainStatementOutput{}, fmt.Errorf("queryid must be the numeric id from slow_queries, got %q", in.QueryID)
	}
	queryID, err := strconv.ParseInt(in.QueryID, 10, 64)
	if err != nil {
		return ExplainStatementOutput{}, fmt.Errorf("queryid %q is out of range: %w", in.QueryID, err)
	}
	pool, ok := q.(RawConnPool)
	if !ok {
		return ExplainStatementOutput{}, errors.New("explain_statement needs a connection pool")
	}

	var version int
	if err := q.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&version); err != nil {
		return ExplainStatementOutput{}, fmt.Errorf("read server version: %w", err)
	}
	if version < 160000 {
		return ExplainStatementOutput{}, fmt.Errorf("explain_statement needs PostgreSQL 16 or newer (EXPLAIN GENERIC_PLAN); this server is %d", version)
	}

	var schema string
	err = q.QueryRow(ctx, extensionSchemaSQL).Scan(&schema)
	if errors.Is(err, pgx.ErrNoRows) {
		return ExplainStatementOutput{}, errors.New(hintNotInstalled)
	}
	if err != nil {
		return ExplainStatementOutput{}, fmt.Errorf("find pg_stat_statements schema: %w", err)
	}
	var text string
	err = q.QueryRow(ctx, fmt.Sprintf(statementTextSQL, pgx.Identifier{schema}.Sanitize()), queryID, dmlStatement).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return ExplainStatementOutput{}, fmt.Errorf("no statement with queryid %s in this database: statistics may have been reset, or it is not a query or DML statement", in.QueryID)
	}
	if err != nil {
		return ExplainStatementOutput{}, fmt.Errorf("look up statement text: %w", err)
	}
	text = strings.TrimRight(strings.TrimSpace(text), "; \t\n")

	if strings.Contains(text, ";") {
		return ExplainStatementOutput{}, errors.New("statement text contains a semicolon; refusing to plan it")
	}

	plan, err := explainGeneric(ctx, pool, text)
	if err != nil {
		return ExplainStatementOutput{}, err
	}
	shown, _ := quarantineSQLComments(text)
	out := ExplainStatementOutput{
		QueryID:       in.QueryID,
		Query:         truncateText(shown, maxQueryTextLen),
		TotalCost:     plan.TotalCost,
		EstimatedRows: plan.PlanRows,
		SeqScans:      []string{},
		Nodes:         []PlanNode{},
	}
	flattenPlan(plan, 0, &out)
	return out, nil
}

func explainGeneric(ctx context.Context, pool RawConnPool, text string) (*planJSON, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Release()

	results, err := conn.Conn().PgConn().Exec(ctx, ownStatementMarker+"EXPLAIN (GENERIC_PLAN, FORMAT JSON) "+text).ReadAll()
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && (pgErr.Code == "42P18" || pgErr.Code == "42725") {
			return nil, fmt.Errorf("PostgreSQL cannot infer the type of a $n parameter in this statement (%s), so it cannot be planned without values; try another statement, or ask a human to run EXPLAIN with real values", pgErr.Message)
		}
		if errors.As(err, &pgErr) && pgErr.Code == "42501" {
			return nil, fmt.Errorf("pg-doctor's role may not read a table in this statement (%s): PostgreSQL checks SELECT privileges even to plan a statement it will not run. Continue with describe_table, and tell the user that GRANT SELECT on that table to pg-doctor's role enables plans; pg-doctor returns no rows either way", pgErr.Message)
		}
		return nil, fmt.Errorf("explain statement: %w", err)
	}
	if len(results) != 1 || len(results[0].Rows) != 1 || len(results[0].Rows[0]) != 1 {
		return nil, errors.New("explain statement: unexpected result shape")
	}
	var doc []struct {
		Plan planJSON `json:"Plan"`
	}
	if err := json.Unmarshal(results[0].Rows[0][0], &doc); err != nil || len(doc) != 1 {
		return nil, fmt.Errorf("decode plan: %v", err)
	}
	return &doc[0].Plan, nil
}

type planJSON struct {
	NodeType     string     `json:"Node Type"`
	RelationName string     `json:"Relation Name"`
	IndexName    string     `json:"Index Name"`
	TotalCost    float64    `json:"Total Cost"`
	PlanRows     float64    `json:"Plan Rows"`
	IndexCond    string     `json:"Index Cond"`
	RecheckCond  string     `json:"Recheck Cond"`
	Filter       string     `json:"Filter"`
	HashCond     string     `json:"Hash Cond"`
	MergeCond    string     `json:"Merge Cond"`
	JoinFilter   string     `json:"Join Filter"`
	Plans        []planJSON `json:"Plans"`
}

func flattenPlan(p *planJSON, depth int, out *ExplainStatementOutput) {
	if len(out.Nodes) == maxPlanNodes {
		out.Truncated = true
		return
	}
	cond := strings.Join(nonEmpty(p.IndexCond, p.RecheckCond, p.HashCond, p.MergeCond, p.JoinFilter, p.Filter), " AND ")
	out.Nodes = append(out.Nodes, PlanNode{
		Depth: depth, NodeType: p.NodeType, Relation: p.RelationName, Index: p.IndexName,
		EstimatedRows: p.PlanRows, TotalCost: p.TotalCost, Condition: cond,
	})
	if p.NodeType == "Seq Scan" && p.RelationName != "" {
		out.SeqScans = append(out.SeqScans, p.RelationName)
	}
	for i := range p.Plans {
		flattenPlan(&p.Plans[i], depth+1, out)
	}
}

func nonEmpty(s ...string) []string {
	var out []string
	for _, v := range s {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func explainStatementHandler(q Querier) mcp.ToolHandlerFor[ExplainStatementInput, ExplainStatementOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in ExplainStatementInput) (*mcp.CallToolResult, ExplainStatementOutput, error) {
		out, err := ExplainStatement(ctx, q, in)
		return nil, out, err
	}
}
