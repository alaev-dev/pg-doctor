# pg-doctor — rules for agents

MCP server in Go (1.25) that gives AI agents read-only PostgreSQL diagnostics.

## Hard rules

- **Read-only by construction.** Never add a tool that runs SQL supplied by the caller. Never weaken `internal/db.Connect` (read-only session, statement timeout).
- **Statistics, not data.** A tool may return names, sizes, counts, plans and settings. It must never return rows from user tables.
- **Logs go to stderr.** stdout carries the MCP protocol; writing to it breaks the client.
- Every tool is registered in `internal/tools/tools.go` with `readOnlyHint` and a description that tells the agent the caveats of the data (for example: stats reset time, replicas).

## How to add a tool

1. `internal/tools/<tool>.go`: typed `Input` / `Output` structs with `jsonschema` descriptions, a plain function that does the work, and a thin `mcp.ToolHandlerFor` wrapper.
2. Validate input in the function and return an error; the SDK turns it into a tool error the agent can read.
3. `internal/tools/<tool>_test.go`: set up a real situation in PostgreSQL, call the tool through the in-memory MCP client (`newClientSession`), assert on the structured output. Cover at least one "must not report" case.

## Before every commit

```bash
gofmt -l . && go vet ./... && go test -race ./...
```

All three must be clean. Tests need Docker.

## Style

- Wrap errors with context: `fmt.Errorf("query unused indexes: %w", err)`.
- No new dependencies without a reason in the commit message.
