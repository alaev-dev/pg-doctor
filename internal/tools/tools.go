// Package tools holds the MCP tools pg-doctor exposes to AI agents.
// Every tool is read-only and returns statistics, never table rows.
package tools

import (
	"context"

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
}
