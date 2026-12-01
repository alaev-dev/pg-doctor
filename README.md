# pg-doctor

An MCP server in Go that lets AI agents (Claude Code, Cursor, any MCP client) diagnose a PostgreSQL database **without being able to change it**.

> Status: early. One tool so far; see the roadmap.

## Safety model

The agent never gets raw SQL. It gets a fixed set of tools, and safety is enforced by the connection, not by instructions in a prompt:

- every session runs with `default_transaction_read_only = on`, so a write fails with `25006 read_only_sql_transaction`;
- every statement is cancelled after 5 seconds (`statement_timeout`);
- tools return statistics and metadata, never table rows;
- tools are advertised to the client with `readOnlyHint`.

Use a dedicated role as well, so the database enforces the same limits:

```sql
CREATE ROLE pg_doctor LOGIN PASSWORD '...';
GRANT pg_monitor TO pg_doctor;   -- read access to statistics views
```

## Tools

| Tool | What it answers |
|---|---|
| `unused_indexes` | Which indexes have never been scanned since statistics were reset? Skips indexes that back a primary key, unique or exclusion constraint, and reports `stats_since` so the agent knows how much history it is looking at. |

## Quick start

```bash
go build -o pg-doctor ./cmd/pg-doctor

# Claude Code
claude mcp add pg-doctor -e DATABASE_URL=postgres://pg_doctor:...@localhost:5432/app -- "$PWD/pg-doctor"
```

Then ask the agent something like *"Are there indexes in this database we could drop?"*

## Development

```bash
go vet ./...
go test -race ./...   # needs Docker: tests run against a real PostgreSQL 17 via Testcontainers
```

Tools are tested end to end: an in-memory MCP client calls the server, which reads a real database through the read-only connection.

## Roadmap

- `slow_queries` from `pg_stat_statements`
- `explain` for a query plan, without executing the query
- `table_bloat`, `locks`, `replication_lag`
- HTTP transport with OAuth and scoped tokens, plus an audit log of every tool call
- evals: scenarios where an agent must find a planted problem (for example a missing index) using only these tools
