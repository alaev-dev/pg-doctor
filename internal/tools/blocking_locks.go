package tools

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// BlockingLocksInput is what the agent can pass to blocking_locks.
type BlockingLocksInput struct {
	MinWaitSeconds float64 `json:"min_wait_seconds,omitempty" jsonschema:"only report sessions that have waited at least this long (default 0)"`
	Limit          int     `json:"limit,omitempty" jsonschema:"maximum number of waiting sessions to return (default 20, max 100)"`
}

// LockWait is a session that waits for a lock another session holds.
type LockWait struct {
	PID         int32   `json:"pid"`
	User        string  `json:"user"`
	Application string  `json:"application"`
	QueryID     string  `json:"query_id,omitempty"`
	LockType    string  `json:"lock_type"`
	Mode        string  `json:"mode"`
	Relation    string  `json:"relation,omitempty"`
	WaitSeconds float64 `json:"wait_seconds"`
	BlockedBy   []int32 `json:"blocked_by"`
}

// LockBlocker is a session that holds a lock others wait for.
type LockBlocker struct {
	PID                int32   `json:"pid"`
	User               string  `json:"user"`
	Application        string  `json:"application"`
	State              string  `json:"state"`
	TransactionSeconds float64 `json:"transaction_seconds"`
	StateSeconds       float64 `json:"state_seconds"`
	// Waiting is true when the blocker itself waits for a lock, so it is a
	// link in a chain, not the root cause.
	Waiting         bool   `json:"waiting"`
	BlockedSessions int    `json:"blocked_sessions"`
	QueryID         string `json:"query_id,omitempty"`
}

// BlockingLocksOutput is the structured result of blocking_locks.
type BlockingLocksOutput struct {
	Waits     []LockWait    `json:"waits"`
	Blockers  []LockBlocker `json:"blockers"`
	Truncated bool          `json:"truncated"`
}

// lockWaitsSQL lists sessions of the current database that wait for a lock.
// It never selects pg_stat_activity.query: that text holds literal values.
// pg_blocking_pids is not free on a busy server; this tool is for diagnosis,
// not for polling.
const lockWaitsSQL = `
SELECT a.pid, coalesce(a.usename, ''), coalesce(a.application_name, ''), coalesce(a.query_id::text, ''),
       l.locktype, l.mode,
       -- A row-level wait is a wait on the other transaction's id; the table
       -- is then known from the tuple lock the waiter already holds.
       coalesce(coalesce(l.relation, (SELECT t.relation FROM pg_locks t
                                       WHERE t.pid = a.pid AND t.locktype = 'tuple' LIMIT 1))::regclass::text, ''),
       coalesce(extract(epoch FROM now() - l.waitstart), 0)::float8,
       pg_blocking_pids(a.pid)
FROM pg_stat_activity a
JOIN pg_locks l ON l.pid = a.pid AND NOT l.granted
WHERE a.datname = current_database()
  AND cardinality(pg_blocking_pids(a.pid)) > 0
  AND coalesce(extract(epoch FROM now() - l.waitstart), 0) >= $1
ORDER BY l.waitstart NULLS LAST, a.pid
LIMIT $2`

const lockBlockersSQL = `
SELECT a.pid, coalesce(a.usename, ''), coalesce(a.application_name, ''), coalesce(a.state, ''),
       coalesce(extract(epoch FROM now() - a.xact_start), 0)::float8,
       coalesce(extract(epoch FROM now() - a.state_change), 0)::float8,
       coalesce(a.wait_event_type = 'Lock', false),
       coalesce(a.query_id::text, '')
FROM pg_stat_activity a
WHERE a.pid = ANY($1)
ORDER BY a.xact_start NULLS LAST, a.pid`

// BlockingLocks runs the queries behind the blocking_locks tool.
func BlockingLocks(ctx context.Context, q Querier, in BlockingLocksInput) (BlockingLocksOutput, error) {
	if in.MinWaitSeconds < 0 {
		return BlockingLocksOutput{}, fmt.Errorf("min_wait_seconds must not be negative, got %g", in.MinWaitSeconds)
	}
	limit := clampLimit(in.Limit)

	// Ask for one extra row to know whether the list was cut.
	rows, err := q.Query(ctx, lockWaitsSQL, in.MinWaitSeconds, limit+1)
	if err != nil {
		return BlockingLocksOutput{}, fmt.Errorf("query lock waits: %w", err)
	}
	defer rows.Close()

	out := BlockingLocksOutput{Waits: []LockWait{}, Blockers: []LockBlocker{}}
	blocked := map[int32]int{} // blocker pid -> sessions it blocks
	var blockerPIDs []int32
	for rows.Next() {
		var w LockWait
		if err := rows.Scan(&w.PID, &w.User, &w.Application, &w.QueryID, &w.LockType, &w.Mode,
			&w.Relation, &w.WaitSeconds, &w.BlockedBy); err != nil {
			return BlockingLocksOutput{}, fmt.Errorf("scan lock wait row: %w", err)
		}
		if len(out.Waits) == limit {
			out.Truncated = true
			continue
		}
		out.Waits = append(out.Waits, w)
		for _, pid := range w.BlockedBy {
			if blocked[pid] == 0 {
				blockerPIDs = append(blockerPIDs, pid)
			}
			blocked[pid]++
		}
	}
	if err := rows.Err(); err != nil {
		return BlockingLocksOutput{}, fmt.Errorf("read lock wait rows: %w", err)
	}
	if len(blockerPIDs) == 0 {
		return out, nil
	}

	brows, err := q.Query(ctx, lockBlockersSQL, blockerPIDs)
	if err != nil {
		return BlockingLocksOutput{}, fmt.Errorf("query lock blockers: %w", err)
	}
	defer brows.Close()
	for brows.Next() {
		var b LockBlocker
		if err := brows.Scan(&b.PID, &b.User, &b.Application, &b.State, &b.TransactionSeconds,
			&b.StateSeconds, &b.Waiting, &b.QueryID); err != nil {
			return BlockingLocksOutput{}, fmt.Errorf("scan lock blocker row: %w", err)
		}
		b.BlockedSessions = blocked[b.PID]
		out.Blockers = append(out.Blockers, b)
	}
	if err := brows.Err(); err != nil {
		return BlockingLocksOutput{}, fmt.Errorf("read lock blocker rows: %w", err)
	}
	return out, nil
}

func blockingLocksHandler(q Querier) mcp.ToolHandlerFor[BlockingLocksInput, BlockingLocksOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in BlockingLocksInput) (*mcp.CallToolResult, BlockingLocksOutput, error) {
		out, err := BlockingLocks(ctx, q, in)
		return nil, out, err
	}
}
