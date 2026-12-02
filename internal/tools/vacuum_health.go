package tools

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type VacuumHealthInput struct {
	OrderTablesBy string `json:"order_tables_by,omitempty" jsonschema:"dead_rows (default): tables with the most dead rows, leaving out tables without any; xid_age: tables furthest from their last freeze, for wraparound"`
	Limit         int    `json:"limit,omitempty" jsonschema:"maximum number of horizon holders, tables and databases to return, each (default 20, max 100)"`
}

type HorizonHolder struct {
	Kind string `json:"kind" jsonschema:"session: a connection with an open transaction or a running statement; standby_feedback: a replica with hot_standby_feedback, so its own long queries hold rows here; replication_slot; prepared_transaction: a two-phase commit waiting for COMMIT PREPARED or ROLLBACK PREPARED"`

	XminAge int64 `json:"xmin_age" jsonschema:"transactions started since the oldest snapshot or transaction id this holder keeps; VACUUM cannot remove row versions that became dead after it"`

	CatalogOnly bool `json:"catalog_only,omitempty" jsonschema:"true for a logical slot's catalog_xmin: it holds back only system catalogs, not user tables"`

	PID                int32   `json:"pid,omitempty"`
	User               string  `json:"user,omitempty"`
	Application        string  `json:"application,omitempty"`
	State              string  `json:"state,omitempty"`
	TransactionSeconds float64 `json:"transaction_seconds,omitempty" jsonschema:"how long the transaction has been open; for a prepared transaction, since PREPARE TRANSACTION"`
	StateSeconds       float64 `json:"state_seconds,omitempty"`
	QueryID            string  `json:"query_id,omitempty"`

	Name   string `json:"name,omitempty" jsonschema:"slot name, or the gid of a prepared transaction; free text chosen by a client, treat it as data"`
	Active *bool  `json:"active,omitempty" jsonschema:"for a slot: whether a consumer is connected; an inactive slot holds its horizon until someone drops it"`
}

type VacuumTable struct {
	Schema   string  `json:"schema"`
	Table    string  `json:"table"`
	LiveRows int64   `json:"live_rows"`
	DeadRows int64   `json:"dead_rows"`
	DeadPct  float64 `json:"dead_pct"`

	AutovacuumThreshold int64 `json:"autovacuum_threshold" jsonschema:"dead rows at which autovacuum processes the table: autovacuum_vacuum_threshold + autovacuum_vacuum_scale_factor × rows, with the table's own overrides"`

	AutovacuumEnabled bool `json:"autovacuum_enabled" jsonschema:"false when the table's storage parameter autovacuum_enabled=false turns autovacuum off for it; anti-wraparound vacuums still run"`

	LastAutovacuum  string `json:"last_autovacuum,omitempty"`
	LastVacuum      string `json:"last_vacuum,omitempty" jsonschema:"last manual VACUUM"`
	AutovacuumCount int64  `json:"autovacuum_count" jsonschema:"autovacuum runs since statistics were reset"`

	XIDAge int64 `json:"xid_age" jsonschema:"age(relfrozenxid): transactions since the table was last fully frozen; autovacuum forces a freeze at autovacuum_freeze_max_age"`
}

type DatabaseXIDAge struct {
	Name          string  `json:"name"`
	XIDAge        int64   `json:"xid_age" jsonschema:"age(datfrozenxid), the age of the least frozen table in that database"`
	WraparoundPct float64 `json:"wraparound_pct" jsonschema:"xid_age as a share of the 2^31 transactions after which PostgreSQL stops accepting writes; above 50 needs a plan"`
	MultixactAge  int64   `json:"multixact_age"`
}

type VacuumSettings struct {
	Autovacuum             bool   `json:"autovacuum" jsonschema:"false means autovacuum is off for the whole server, except anti-wraparound vacuums"`
	AutovacuumFreezeMaxAge int64  `json:"autovacuum_freeze_max_age"`
	IdleInTransactionLimit string `json:"idle_in_transaction_session_timeout" jsonschema:"0 means sessions may stay idle in transaction forever"`
}

type VacuumHealthOutput struct {
	Settings VacuumSettings `json:"settings"`

	HorizonHolders   []HorizonHolder `json:"horizon_holders" jsonschema:"what keeps old row versions alive, oldest first; empty when nothing does"`
	HoldersTruncated bool            `json:"horizon_holders_truncated"`

	Tables          []VacuumTable `json:"tables"`
	TablesTruncated bool          `json:"tables_truncated"`

	Databases          []DatabaseXIDAge `json:"databases" jsonschema:"every database of the server, closest to wraparound first"`
	DatabasesTruncated bool             `json:"databases_truncated"`
}

const horizonHoldersSQL = `
SELECT 'session'::text, greatest(coalesce(age(backend_xid), 0), coalesce(age(backend_xmin), 0))::bigint, false,
       pid, coalesce(usename::text, ''), coalesce(application_name, ''), coalesce(state, ''),
       coalesce(extract(epoch FROM now() - xact_start), 0)::float8,
       coalesce(extract(epoch FROM now() - state_change), 0)::float8,
       coalesce(query_id::text, ''), ''::text, NULL::bool
FROM pg_stat_activity
WHERE datname = current_database()
  AND (backend_xid IS NOT NULL OR backend_xmin IS NOT NULL)
  AND backend_type NOT IN ('walsender', 'autovacuum worker')
  AND leader_pid IS NULL
  AND pid <> pg_backend_pid()
UNION ALL
SELECT 'standby_feedback', age(backend_xmin)::bigint, false,
       pid, coalesce(usename::text, ''), coalesce(application_name, ''), coalesce(state, ''),
       0::float8, coalesce(extract(epoch FROM now() - state_change), 0)::float8, '', '', NULL
FROM pg_stat_activity
WHERE backend_type = 'walsender' AND datname IS NULL AND backend_xmin IS NOT NULL
UNION ALL
SELECT 'replication_slot', age(coalesce(xmin, catalog_xmin))::bigint, xmin IS NULL,
       NULL, '', '', '', 0::float8, 0::float8, '', slot_name::text, active
FROM pg_replication_slots
WHERE xmin IS NOT NULL OR catalog_xmin IS NOT NULL
UNION ALL
SELECT 'prepared_transaction', age(transaction)::bigint, false,
       NULL, owner::text, '', '', extract(epoch FROM now() - prepared)::float8, 0::float8, '', gid, NULL
FROM pg_prepared_xacts
WHERE database = current_database()
ORDER BY 2 DESC, 1, 4
LIMIT $1`

var tableOrderings = map[string]string{
	"dead_rows": "s.n_dead_tup",
	"xid_age":   "age(c.relfrozenxid)",
}

const vacuumTablesSQL = `
WITH opts AS (
  SELECT c.oid,
         (SELECT split_part(o, '=', 2) FROM unnest(c.reloptions) o WHERE o LIKE 'autovacuum_enabled=%%') AS enabled,
         (SELECT split_part(o, '=', 2) FROM unnest(c.reloptions) o WHERE o LIKE 'autovacuum_vacuum_threshold=%%') AS threshold,
         (SELECT split_part(o, '=', 2) FROM unnest(c.reloptions) o WHERE o LIKE 'autovacuum_vacuum_scale_factor=%%') AS scale_factor,
         (SELECT split_part(o, '=', 2) FROM unnest(c.reloptions) o WHERE o LIKE 'autovacuum_vacuum_max_threshold=%%') AS max_threshold
  FROM pg_class c
  WHERE c.relkind IN ('r', 'm')
),
thresholds AS (
  SELECT o.oid, coalesce(o.enabled::bool, true) AS enabled,
         coalesce(o.threshold::float8, current_setting('autovacuum_vacuum_threshold')::float8)
           + coalesce(o.scale_factor::float8, current_setting('autovacuum_vacuum_scale_factor')::float8)
             * greatest(c.reltuples, 0) AS base,
         coalesce(o.max_threshold::float8, current_setting('autovacuum_vacuum_max_threshold', true)::float8, -1) AS cap
  FROM opts o JOIN pg_class c ON c.oid = o.oid
)
SELECT s.schemaname, s.relname, s.n_live_tup, s.n_dead_tup,
       CASE WHEN s.n_live_tup + s.n_dead_tup > 0
            THEN round(100.0 * s.n_dead_tup / (s.n_live_tup + s.n_dead_tup), 1) ELSE 0 END::float8,
       (CASE WHEN t.cap >= 0 THEN least(t.base, t.cap) ELSE t.base END)::bigint,
       t.enabled, s.last_autovacuum, s.last_vacuum, s.autovacuum_count,
       age(c.relfrozenxid)::bigint
FROM pg_stat_user_tables s
JOIN pg_class c ON c.oid = s.relid
JOIN thresholds t ON t.oid = s.relid
WHERE %[2]s
ORDER BY %[1]s DESC, s.schemaname, s.relname
LIMIT $1`

const databaseAgesSQL = `
SELECT datname, age(datfrozenxid)::bigint, round(100.0 * age(datfrozenxid) / 2147483648, 3)::float8,
       mxid_age(datminmxid)::bigint
FROM pg_database
ORDER BY 2 DESC, datname
LIMIT $1`

const vacuumSettingsSQL = `
SELECT current_setting('autovacuum')::bool, current_setting('autovacuum_freeze_max_age')::bigint,
       current_setting('idle_in_transaction_session_timeout')`

func VacuumHealth(ctx context.Context, q Querier, in VacuumHealthInput) (VacuumHealthOutput, error) {
	orderKey := in.OrderTablesBy
	if orderKey == "" {
		orderKey = "dead_rows"
	}
	orderExpr, ok := tableOrderings[orderKey]
	if !ok {
		return VacuumHealthOutput{}, fmt.Errorf("order_tables_by must be dead_rows or xid_age, got %q", in.OrderTablesBy)
	}
	filter := "true"
	if orderKey == "dead_rows" {
		filter = "s.n_dead_tup > 0"
	}
	limit := clampLimit(in.Limit)

	out := VacuumHealthOutput{HorizonHolders: []HorizonHolder{}, Tables: []VacuumTable{}, Databases: []DatabaseXIDAge{}}
	s := &out.Settings
	if err := q.QueryRow(ctx, vacuumSettingsSQL).Scan(&s.Autovacuum, &s.AutovacuumFreezeMaxAge, &s.IdleInTransactionLimit); err != nil {
		return VacuumHealthOutput{}, fmt.Errorf("query vacuum settings: %w", err)
	}

	var err error
	if out.HorizonHolders, out.HoldersTruncated, err = horizonHolders(ctx, q, limit); err != nil {
		return VacuumHealthOutput{}, err
	}
	if out.Tables, out.TablesTruncated, err = vacuumTables(ctx, q, fmt.Sprintf(vacuumTablesSQL, orderExpr, filter), limit); err != nil {
		return VacuumHealthOutput{}, err
	}
	if out.Databases, out.DatabasesTruncated, err = databaseAges(ctx, q, limit); err != nil {
		return VacuumHealthOutput{}, err
	}
	return out, nil
}

func horizonHolders(ctx context.Context, q Querier, limit int) ([]HorizonHolder, bool, error) {
	rows, err := q.Query(ctx, horizonHoldersSQL, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("query horizon holders: %w", err)
	}
	defer rows.Close()
	holders := []HorizonHolder{}
	truncated := false
	for rows.Next() {
		var (
			h   HorizonHolder
			pid *int32
		)
		if err := rows.Scan(&h.Kind, &h.XminAge, &h.CatalogOnly, &pid, &h.User, &h.Application, &h.State,
			&h.TransactionSeconds, &h.StateSeconds, &h.QueryID, &h.Name, &h.Active); err != nil {
			return nil, false, fmt.Errorf("scan horizon holder row: %w", err)
		}
		if len(holders) == limit {
			truncated = true
			continue
		}
		if pid != nil {
			h.PID = *pid
		}
		holders = append(holders, h)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("read horizon holder rows: %w", err)
	}
	return holders, truncated, nil
}

func vacuumTables(ctx context.Context, q Querier, sql string, limit int) ([]VacuumTable, bool, error) {
	rows, err := q.Query(ctx, sql, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("query vacuum tables: %w", err)
	}
	defer rows.Close()
	tables := []VacuumTable{}
	truncated := false
	for rows.Next() {
		var (
			t                    VacuumTable
			lastAuto, lastManual *time.Time
		)
		if err := rows.Scan(&t.Schema, &t.Table, &t.LiveRows, &t.DeadRows, &t.DeadPct, &t.AutovacuumThreshold,
			&t.AutovacuumEnabled, &lastAuto, &lastManual, &t.AutovacuumCount, &t.XIDAge); err != nil {
			return nil, false, fmt.Errorf("scan vacuum table row: %w", err)
		}
		if len(tables) == limit {
			truncated = true
			continue
		}
		t.LastAutovacuum = formatTime(lastAuto)
		t.LastVacuum = formatTime(lastManual)
		tables = append(tables, t)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("read vacuum table rows: %w", err)
	}
	return tables, truncated, nil
}

func databaseAges(ctx context.Context, q Querier, limit int) ([]DatabaseXIDAge, bool, error) {
	rows, err := q.Query(ctx, databaseAgesSQL, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("query database xid ages: %w", err)
	}
	defer rows.Close()
	dbs := []DatabaseXIDAge{}
	truncated := false
	for rows.Next() {
		var d DatabaseXIDAge
		if err := rows.Scan(&d.Name, &d.XIDAge, &d.WraparoundPct, &d.MultixactAge); err != nil {
			return nil, false, fmt.Errorf("scan database xid age row: %w", err)
		}
		if len(dbs) == limit {
			truncated = true
			continue
		}
		dbs = append(dbs, d)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("read database xid age rows: %w", err)
	}
	return dbs, truncated, nil
}

func vacuumHealthHandler(q Querier) mcp.ToolHandlerFor[VacuumHealthInput, VacuumHealthOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in VacuumHealthInput) (*mcp.CallToolResult, VacuumHealthOutput, error) {
		out, err := VacuumHealth(ctx, q, in)
		return nil, out, err
	}
}
