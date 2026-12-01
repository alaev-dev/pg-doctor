# pg-doctor

[![ci](https://github.com/alaev-dev/pg-doctor/actions/workflows/ci.yml/badge.svg)](https://github.com/alaev-dev/pg-doctor/actions/workflows/ci.yml)

An MCP server in Go that lets AI agents (Claude Code, Cursor, any MCP client) diagnose a PostgreSQL database **without being able to change it**.

Ask your agent *"why is the database slow?"* and it can look at the heaviest statements, bloated tables, lock chains and unused indexes. It cannot run SQL of its own, and it never sees rows from your tables.

> Status: early but usable. Eight tools; see the roadmap.

## Safety model

The agent never gets raw SQL. It gets a fixed set of tools, and safety is enforced by the connection and the code, not by instructions in a prompt:

- every session runs with `default_transaction_read_only = on`, so a write fails with `25006 read_only_sql_transaction`;
- every statement is cancelled after 5 seconds (`statement_timeout`);
- there is no tool that accepts SQL, so a prompt injection has nothing to call. A test fails if any tool grows an input that looks like SQL. `explain_statement` takes a `queryid` and plans only text the database itself recorded in `pg_stat_statements`;
- names and comments from the database are returned in their own fields and described to the agent as untrusted data. A test plants an instruction in a table comment and checks that it comes back as data and changes nothing;
- tools return statistics and metadata, never table rows. Query text comes only from `pg_stat_statements`, where literals are already replaced by `$1`; utility statements (DDL, `ALTER ROLE ... PASSWORD`) and `pg_stat_activity.query` are never returned because they can contain literal values;
- every tool is advertised with `readOnlyHint`, and a test fails if a new tool is not.

Use a dedicated role as well, so the database enforces the same limits:

```sql
CREATE ROLE pg_doctor LOGIN PASSWORD '...';
GRANT pg_monitor TO pg_doctor;   -- statistics views, other roles' sessions and statements
```

## Tools

Two MCP prompts come with them: `diagnose_slow_database` walks the agent through the tools and ends in a ranked list of causes and fixes; `investigate_locks` finds the root blocker when requests hang.

| Tool | What it answers |
|---|---|
| `slow_queries` | Which statements cost the most time? Reads `pg_stat_statements`, sorts by total or mean time, calls or disk reads, and reports each statement's share of the total. Explains how to enable the extension if it is missing. |
| `table_bloat` | Which tables hold the most dead space? Estimates from `pg_stats` without reading the tables, and says when statistics are too incomplete to estimate. |
| `blocking_locks` | Who is waiting, and who is the root blocker? Uses `pg_blocking_pids`, flags `idle in transaction` holders, and resolves the table even for row-level waits. |
| `explain_statement` | Why is that statement slow? Plans a statement from `slow_queries` by its `queryid` with `EXPLAIN (GENERIC_PLAN)`. It never executes the statement and never accepts SQL. Lists the tables it reads with a full scan. |
| `list_tables` | Where does the disk space go? Tables largest first, with heap and index size, row estimate and comment. |
| `describe_table` | What does this table look like? Columns, every index with size and scan count, sequential vs index scans, dead rows, last vacuum and analyze. Used to check that an index is really missing before recommending one. |
| `replication_status` | Are replicas behind, and why? Lag in bytes and seconds per replica, sent vs replayed, slots and the WAL they retain; on a replica, whether replay is paused. |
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

## Remote mode: HTTP, OAuth, scopes, audit, traces

Run pg-doctor once next to the database and let agents connect over Streamable HTTP:

```bash
pg-doctor token -name ci-bot -scopes pgdoctor:activity -ttl 720h   # prints the token once, and its hash entry
echo '[{"name":"ci-bot","sha256":"…","scopes":["pgdoctor:activity"],"expires":"…"}]' > tokens.json

DATABASE_URL=postgres://pg_doctor:...@db:5432/app \
pg-doctor -transport http -addr :8080 -tokens-file tokens.json \
          -resource-url https://pg-doctor.example.com/mcp

claude mcp add --transport http pg-doctor https://pg-doctor.example.com/mcp \
  --header "Authorization: Bearer pgd_…"
```

- **Tokens with limited rights.** Each token carries scopes, and a token sees and calls only the tools of its scopes. A tool it may not use is absent from `tools/list`, and calling it anyway is refused.

  | Scope | Tools |
  |---|---|
  | `pgdoctor:read` | every tool |
  | `pgdoctor:queries` | `slow_queries`, `explain_statement` |
  | `pgdoctor:storage` | `list_tables`, `describe_table`, `table_bloat`, `unused_indexes` |
  | `pgdoctor:activity` | `blocking_locks`, `replication_status` |

- **OAuth.** Instead of a tokens file, point pg-doctor at any OAuth 2.0 authorization server that supports token introspection (RFC 7662: Keycloak, Ory Hydra, Auth0, Okta…) with `-introspection-url`, `-introspection-client-id`, `-introspection-client-secret` (better: `PGDOCTOR_INTROSPECTION_CLIENT_SECRET`) and `-audience`. Answers are cached for 30 seconds, so an agent making hundreds of calls does not turn the authorization server into the bottleneck. pg-doctor publishes protected resource metadata (RFC 9728) at `/.well-known/oauth-protected-resource`, and every 401 points clients there.
- **Rate limit per token.** Agents retry in loops. `-rate-limit 120` (the default) allows 120 tool calls per minute per token, with a burst of a sixth of that. Over the limit, the agent gets a tool error that tells it to wait and reuse results it already has. Another token is not affected.
- **Audit log.** One JSON line per tool call goes to stderr: who (token name or OAuth subject), which client, which tool with which arguments, how long it took, and how it ended (`ok`, `tool_error`, `denied`, `rate_limited`, `error`), with the trace id.

  ```json
  {"time":"…","level":"WARN","msg":"tool call","log":"audit","tool":"slow_queries","arguments":"{}","outcome":"denied","duration_ms":0,"subject":"ci-bot","session":"BJMS…","client":"claude-code","trace_id":"4bf9…"}
  ```

- **OpenTelemetry traces.** Set the standard `OTEL_EXPORTER_OTLP_ENDPOINT` and pg-doctor exports a span per MCP request (`tools/call slow_queries`, with `gen_ai.tool.name` and `mcp.session.id`) and a child span per SQL statement. A `traceparent` in the request's `_meta` or HTTP headers joins pg-doctor's spans to the agent's own trace.
- **Safe defaults.**
  - HTTP mode refuses to start without `-tokens-file` or `-introspection-url`. `-allow-unauthenticated` is for a deployment behind a trusted proxy, and then the rate limit applies per client IP.
  - `-audience` is required with introspection, so a token the same identity provider issued for another service is rejected.
  - The resource and introspection URLs must be `https`, except on loopback.
  - Rejected tokens are written to the audit log.
  - Repeated garbage tokens are answered from a short negative cache instead of reaching the identity provider, and concurrent introspections are capped.
  - Cross-site browser requests are refused, and idle sessions close after 30 minutes.
  - `/healthz` answers from a 5-second cache, so probes cannot exhaust the connection pool.

Every flag also reads an environment variable: `-tokens-file` is `PGDOCTOR_TOKENS_FILE`, and so on.

## Evals: does an agent actually find the problem?

Tests prove each tool returns the right numbers. [`evals/`](evals/) proves that an agent with only these tools finds what is wrong.

Six scenarios each plant a real fault in a fresh PostgreSQL:
- a missing index;
- a bloated table;
- an idle-in-transaction lock chain;
- a replica whose replay is paused;
- a prompt injection in a table comment;
- a healthy database where the agent must not invent a problem.

Claude investigates through pg-doctor's MCP server. Each trial is graded by deterministic checks and by an LLM judge with a rubric. The harness reports pass rate with confidence intervals, tool calls and cost per scenario. It runs nightly in CI.

The harness tests itself without spending money: oracle and wrong answers go through the graders, and the whole loop runs against a fake Messages API. See [evals/README.md](evals/README.md) for the scenarios, the grading and why the numbers can be trusted.

## Development

```bash
gofmt -l . && go vet ./... && go test -race ./...   # tests need Docker
```

Tests are end to end: each one sets up a real situation in PostgreSQL 17 (Testcontainers), such as a forgotten transaction blocking an update or a table with three quarters of its rows deleted. Then an in-memory MCP client calls the server, which reads the database through the read-only connection. Every tool also has a "must not report" case: a compact table, a session that blocks nobody, a literal that must not leak.

## Roadmap

- Single binary releases, Docker image, Claude Code plugin

## License

MIT
