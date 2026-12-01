# pg-doctor — rules for agents

MCP server in Go (1.26) that gives AI agents read-only PostgreSQL diagnostics.

## Hard rules

- **Read-only by construction.** Never add a tool that runs SQL supplied by the caller. Never weaken `internal/db.Connect` (read-only session, statement timeout).
- **Statistics, not data.** A tool may return names, sizes, counts, plans and settings. It must never return rows from user tables.
- **Logs go to stderr.** stdout carries the MCP protocol; writing to it breaks the client.
- Every tool is registered in `internal/tools/tools.go` with `readOnlyHint` and a description that tells the agent the caveats of the data (for example: stats reset time, replicas), and belongs to an OAuth scope in `internal/tools/scopes.go`. `TestEveryToolIsReadOnlyAndDescribed` enforces all of this.
- **Never return query text from `pg_stat_activity`** or utility statements from `pg_stat_statements`: they carry literal values. Use `query_id` to refer to a statement.

## How to add a tool

1. `internal/tools/<tool>.go`: typed `Input` / `Output` structs with `jsonschema` descriptions, a plain function that does the work, and a thin `mcp.ToolHandlerFor` wrapper. Lists take a `limit` capped by `clampLimit` and say when they are `truncated`.
2. Validate input in the function and return an error; the SDK turns it into a tool error the agent can read.
3. `internal/tools/<tool>_test.go`: set up a real situation in PostgreSQL, call the tool through the in-memory MCP client (`newClientSession`), assert on the structured output. Cover at least one "must not report" case.

## Layout

- `cmd/pg-doctor`: flags, stdio and HTTP modes, the `token` subcommand.
- `internal/tools`: the tools and their scopes. No MCP transport or auth logic here.
- `internal/server`: assembles the MCP server (instructions, prompts) and the middleware chain: tracing → audit → authorize → rate limit. HTTP handler with OAuth resource metadata.
- `internal/oauth`: static token hashes and RFC 7662 introspection.
- `internal/telemetry`: OpenTelemetry setup and the pgx query tracer.
- `internal/db`: the read-only connection. Options run before the safety settings.

## Before every commit

```bash
gofmt -l . && go vet ./... && go test -race ./...
```

All three must be clean. Tests need Docker.

## Style

- **No comments in code**, doc comments included. When behavior is not obvious, pin it with a test whose name states the behavior (`TestTracedConnectionStaysReadOnly`, `t.Run("caches rejections so garbage tokens do not reach the authorization server")`). Field semantics an agent needs go into `jsonschema` tags, where the agent reads them in the output schema.
- Wrap errors with context: `fmt.Errorf("query unused indexes: %w", err)`.
- No new dependencies without a reason in the commit message.
