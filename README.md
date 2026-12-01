# pg-doctor

[![ci](https://github.com/alaev-dev/pg-doctor/actions/workflows/ci.yml/badge.svg)](https://github.com/alaev-dev/pg-doctor/actions/workflows/ci.yml)

An MCP server in Go that lets AI agents (Claude Code, Cursor, any MCP client) diagnose a PostgreSQL database **without being able to change it**.

Ask your agent *"why is the database slow?"* and it can look at the heaviest statements, bloated tables, lock chains and unused indexes. It cannot run SQL of its own, and it never sees rows from your tables.

> Status: early but usable. Four tools so far; see the roadmap.

## Safety model

The agent never gets raw SQL. It gets a fixed set of tools, and safety is enforced by the connection and the code, not by instructions in a prompt:

- every session runs with `default_transaction_read_only = on`, so a write fails with `25006 read_only_sql_transaction`;
- every statement is cancelled after 5 seconds (`statement_timeout`);
- there is no tool that accepts SQL, so a prompt injection has nothing to call;
- tools return statistics and metadata, never table rows. Query text comes only from `pg_stat_statements`, where literals are already replaced by `$1`; utility statements (DDL, `ALTER ROLE ... PASSWORD`) and `pg_stat_activity.query` are never returned because they can contain literal values;
- every tool is advertised with `readOnlyHint`, and a test fails if a new tool is not.

Use a dedicated role as well, so the database enforces the same limits:

```sql
CREATE ROLE pg_doctor LOGIN PASSWORD '...';
GRANT pg_monitor TO pg_doctor;   -- statistics views, other roles' sessions and statements
```

## Tools

| Tool | What it answers |
|---|---|
| `slow_queries` | Which statements cost the most time? Reads `pg_stat_statements`, sorts by total or mean time, calls or disk reads, and reports each statement's share of the total. Explains how to enable the extension if it is missing. |
| `table_bloat` | Which tables hold the most dead space? Estimates from `pg_stats` without reading the tables, and says when statistics are too incomplete to estimate. |
| `blocking_locks` | Who is waiting, and who is the root blocker? Uses `pg_blocking_pids`, flags `idle in transaction` holders, and resolves the table even for row-level waits. |
| `unused_indexes` | Which indexes have never been scanned since statistics were reset? Skips indexes that back a constraint and reports `stats_since`. |

Each tool returns structured JSON with an output schema, caps its result size, and its description tells the agent what the numbers do *not* mean (statistics reset time, replicas, estimates).

## Quick start

```bash
go build -o pg-doctor ./cmd/pg-doctor

# Claude Code
claude mcp add pg-doctor -e DATABASE_URL=postgres://pg_doctor:...@localhost:5432/app -- "$PWD/pg-doctor"
```

`slow_queries` needs `pg_stat_statements` in `shared_preload_libraries` and `CREATE EXTENSION pg_stat_statements` in the database.

Then ask the agent something like *"Why is this database slow?"* or *"Are there indexes we could drop?"*

## Development

```bash
gofmt -l . && go vet ./... && go test -race ./...   # tests need Docker
```

Tests are end to end: each one sets up a real situation in PostgreSQL 17 (Testcontainers), such as a forgotten transaction blocking an update or a table with three quarters of its rows deleted. Then an in-memory MCP client calls the server, which reads the database through the read-only connection. Every tool also has a "must not report" case: a compact table, a session that blocks nobody, a literal that must not leak.

## Roadmap

- Remote mode: Streamable HTTP with OAuth, per-token tool scopes and rate limits, an audit log and OpenTelemetry traces
- Evals: planted problems (missing index, bloat, lock chain, replica lag, prompt injection in a table comment) that a real agent must find using only these tools, run nightly in CI with success rate, tool calls and cost
- `explain_statement` (plan by `queryid`, never executes), `replication_status`, `describe_table`
- Single binary releases, Docker image, Claude Code plugin

## License

MIT
