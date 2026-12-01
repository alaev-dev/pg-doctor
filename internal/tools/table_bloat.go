package tools

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultMinBloatBytes = 1 << 20 // 1 MiB: below this, bloat is noise

// TableBloatInput is what the agent can pass to table_bloat.
type TableBloatInput struct {
	MinBloatBytes *int64 `json:"min_bloat_bytes,omitempty" jsonschema:"only report tables with at least this much estimated bloat, in bytes (default 1048576)"`
	Limit         int    `json:"limit,omitempty" jsonschema:"maximum number of tables to return (default 20, max 100)"`
}

// BloatedTable is the bloat estimate for one table.
type BloatedTable struct {
	Schema              string  `json:"schema"`
	Table               string  `json:"table"`
	SizeBytes           int64   `json:"size_bytes"`
	EstimatedBloatBytes int64   `json:"estimated_bloat_bytes"`
	BloatPct            float64 `json:"bloat_pct"`
	EstimatedLiveRows   int64   `json:"estimated_live_rows"`
	DeadRows            int64   `json:"dead_rows"`
	LastVacuum          string  `json:"last_vacuum,omitempty"`
	LastAnalyze         string  `json:"last_analyze,omitempty"`
}

// TableBloatOutput is the structured result of table_bloat.
type TableBloatOutput struct {
	Tables    []BloatedTable `json:"tables"`
	Truncated bool           `json:"truncated"`
	// TablesWithoutStats counts analyzed tables that were skipped because
	// pg_stats does not show every column to this role.
	TablesWithoutStats int `json:"tables_without_stats"`
}

// tableBloatSQL estimates the size each table would have if it were packed
// tightly, from row counts and average column widths in pg_stats, and
// compares it with the real size. The arithmetic follows the heap page
// layout: 24-byte page header, 23-byte tuple header plus null bitmap aligned
// to 8 bytes, data aligned to 8 bytes, 4-byte line pointer per tuple.
// It reads only catalogs and statistics, never the tables.
const tableBloatSQL = `
WITH tbl AS (
  SELECT c.oid, n.nspname AS schema_name, c.relname AS table_name, c.reltuples,
         pg_relation_size(c.oid) AS size_bytes,
         current_setting('block_size')::numeric AS bs,
         coalesce((SELECT substring(o FROM 'fillfactor=([0-9]+)')::numeric
                   FROM unnest(c.reloptions) o WHERE o LIKE 'fillfactor=%'), 100) AS fillfactor
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE c.relkind IN ('r', 'm')
    AND n.nspname NOT IN ('pg_catalog', 'information_schema')
    AND n.nspname !~ '^pg_toast'
    AND c.reltuples > 0
),
widths AS (
  SELECT t.oid,
         count(*) AS cols,
         count(s.attname) AS cols_with_stats,
         bool_or(coalesce(s.null_frac, 0) > 0) AS has_nulls,
         sum((1 - coalesce(s.null_frac, 0)) * coalesce(s.avg_width, 0)) AS data_width
  FROM tbl t
  JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum > 0 AND NOT a.attisdropped
  LEFT JOIN pg_stats s ON s.schemaname = t.schema_name AND s.tablename = t.table_name
                      AND s.attname = a.attname AND NOT s.inherited
  GROUP BY t.oid
),
est AS (
  SELECT t.*, w.cols = w.cols_with_stats AS has_stats,
         ceil((23 + CASE WHEN w.has_nulls THEN ceil(w.cols / 8.0) ELSE 0 END) / 8.0) * 8
           + ceil(w.data_width / 8.0) * 8 + 4 AS tuple_bytes
  FROM tbl t JOIN widths w ON w.oid = t.oid
),
bloat AS (
  SELECT e.*,
         greatest(e.size_bytes
                  - ceil(e.reltuples / greatest(floor((e.bs - 24) * e.fillfactor / 100 / e.tuple_bytes), 1)) * e.bs,
                  0)::bigint AS bloat_bytes
  FROM est e
)
SELECT b.schema_name, b.table_name, b.size_bytes, b.bloat_bytes,
       CASE WHEN b.size_bytes > 0 THEN round(100.0 * b.bloat_bytes / b.size_bytes, 1) ELSE 0 END::float8,
       b.reltuples::bigint, coalesce(s.n_dead_tup, 0),
       greatest(s.last_vacuum, s.last_autovacuum), greatest(s.last_analyze, s.last_autoanalyze),
       b.has_stats
FROM bloat b
LEFT JOIN pg_stat_user_tables s ON s.relid = b.oid
WHERE NOT b.has_stats OR b.bloat_bytes >= $1
ORDER BY b.bloat_bytes DESC, b.schema_name, b.table_name`

// TableBloat runs the query behind the table_bloat tool.
func TableBloat(ctx context.Context, q Querier, in TableBloatInput) (TableBloatOutput, error) {
	minBloat := int64(defaultMinBloatBytes)
	if in.MinBloatBytes != nil {
		minBloat = *in.MinBloatBytes
	}
	if minBloat < 0 {
		return TableBloatOutput{}, fmt.Errorf("min_bloat_bytes must not be negative, got %d", minBloat)
	}
	limit := clampLimit(in.Limit)

	rows, err := q.Query(ctx, tableBloatSQL, minBloat)
	if err != nil {
		return TableBloatOutput{}, fmt.Errorf("query table bloat: %w", err)
	}
	defer rows.Close()

	out := TableBloatOutput{Tables: []BloatedTable{}}
	for rows.Next() {
		var (
			bt                  BloatedTable
			lastVac, lastAnalyz *time.Time
			hasStats            bool
		)
		if err := rows.Scan(&bt.Schema, &bt.Table, &bt.SizeBytes, &bt.EstimatedBloatBytes, &bt.BloatPct,
			&bt.EstimatedLiveRows, &bt.DeadRows, &lastVac, &lastAnalyz, &hasStats); err != nil {
			return TableBloatOutput{}, fmt.Errorf("scan table bloat row: %w", err)
		}
		switch {
		case !hasStats:
			out.TablesWithoutStats++
		case len(out.Tables) == limit:
			out.Truncated = true
		default:
			bt.LastVacuum = formatTime(lastVac)
			bt.LastAnalyze = formatTime(lastAnalyz)
			out.Tables = append(out.Tables, bt)
		}
	}
	if err := rows.Err(); err != nil {
		return TableBloatOutput{}, fmt.Errorf("read table bloat rows: %w", err)
	}
	return out, nil
}

func tableBloatHandler(q Querier) mcp.ToolHandlerFor[TableBloatInput, TableBloatOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in TableBloatInput) (*mcp.CallToolResult, TableBloatOutput, error) {
		out, err := TableBloat(ctx, q, in)
		return nil, out, err
	}
}
