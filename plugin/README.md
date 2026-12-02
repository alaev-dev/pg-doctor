# pg-doctor plugin for Claude Code

Read-only PostgreSQL diagnostics in Claude Code:

- the **pg-doctor MCP server**: eight read-only tools and two prompts;
- the **postgres-diagnosis skill**: which tool to start with for which symptom, how to read the numbers, and how to recommend fixes a human can apply safely;
- the **pg-doctor subagent**: investigates in its own context and can use only pg-doctor's tools, so it has no shell, no files and no SQL;
- **/pg-health [symptom]**: a health check through the subagent.

## Install

```bash
go install github.com/alaev-dev/pg-doctor/cmd/pg-doctor@latest   # the MCP server binary
export PG_DOCTOR_DATABASE_URL=postgres://pgdoctor:...@localhost:5432/app
```

Then in Claude Code:

```
/plugin marketplace add alaev-dev/pg-doctor
/plugin install pg-doctor@pg-doctor
```

`PG_DOCTOR_DATABASE_URL` is separate from your application's `DATABASE_URL` on purpose: give pg-doctor its own role with `pg_monitor`, plus `SELECT` on the tables you want bloat estimates and plans for. See the [main README](../README.md) for that trade-off, the safety model and remote mode.
