package tools

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultLimit = 20
	maxLimit     = 100
)

// UnusedIndexesInput is what the agent can pass to unused_indexes.
type UnusedIndexesInput struct {
	MinSizeBytes int64 `json:"min_size_bytes,omitempty" jsonschema:"only report indexes at least this large, in bytes (default 0)"`
	Limit        int   `json:"limit,omitempty" jsonschema:"maximum number of indexes to return (default 20, max 100)"`
}

// UnusedIndex describes one index with zero scans.
type UnusedIndex struct {
	Schema     string `json:"schema"`
	Table      string `json:"table"`
	Index      string `json:"index"`
	SizeBytes  int64  `json:"size_bytes"`
	Definition string `json:"definition"`
}

// UnusedIndexesOutput is the structured result of unused_indexes.
type UnusedIndexesOutput struct {
	Indexes []UnusedIndex `json:"indexes"`
	// StatsSince is when statistics for this database were last reset. Empty if never.
	StatsSince string `json:"stats_since,omitempty"`
}

const unusedIndexesSQL = `
SELECT s.schemaname, s.relname, s.indexrelname,
       pg_relation_size(s.indexrelid) AS size_bytes,
       pg_get_indexdef(s.indexrelid)  AS definition
FROM pg_stat_user_indexes s
WHERE s.idx_scan = 0
  AND NOT EXISTS (SELECT 1 FROM pg_constraint c WHERE c.conindid = s.indexrelid)
  AND pg_relation_size(s.indexrelid) >= $1
ORDER BY size_bytes DESC, s.schemaname, s.indexrelname
LIMIT $2`

const statsSinceSQL = `SELECT stats_reset FROM pg_stat_database WHERE datname = current_database()`

// UnusedIndexes runs the query behind the unused_indexes tool.
func UnusedIndexes(ctx context.Context, q Querier, in UnusedIndexesInput) (UnusedIndexesOutput, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	if in.MinSizeBytes < 0 {
		return UnusedIndexesOutput{}, fmt.Errorf("min_size_bytes must not be negative, got %d", in.MinSizeBytes)
	}

	rows, err := q.Query(ctx, unusedIndexesSQL, in.MinSizeBytes, limit)
	if err != nil {
		return UnusedIndexesOutput{}, fmt.Errorf("query unused indexes: %w", err)
	}
	defer rows.Close()

	out := UnusedIndexesOutput{Indexes: []UnusedIndex{}}
	for rows.Next() {
		var ix UnusedIndex
		if err := rows.Scan(&ix.Schema, &ix.Table, &ix.Index, &ix.SizeBytes, &ix.Definition); err != nil {
			return UnusedIndexesOutput{}, fmt.Errorf("scan unused index row: %w", err)
		}
		out.Indexes = append(out.Indexes, ix)
	}
	if err := rows.Err(); err != nil {
		return UnusedIndexesOutput{}, fmt.Errorf("read unused index rows: %w", err)
	}

	var since *time.Time
	if err := q.QueryRow(ctx, statsSinceSQL).Scan(&since); err != nil {
		return UnusedIndexesOutput{}, fmt.Errorf("query stats reset time: %w", err)
	}
	if since != nil {
		out.StatsSince = since.UTC().Format(time.RFC3339)
	}
	return out, nil
}

func unusedIndexesHandler(q Querier) mcp.ToolHandlerFor[UnusedIndexesInput, UnusedIndexesOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in UnusedIndexesInput) (*mcp.CallToolResult, UnusedIndexesOutput, error) {
		out, err := UnusedIndexes(ctx, q, in)
		return nil, out, err
	}
}
