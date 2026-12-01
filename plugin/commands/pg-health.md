---
description: Check the PostgreSQL database for slow queries, lock chains, bloat and replication problems with the read-only pg-doctor tools
argument-hint: [symptom, e.g. "checkout p99 went from 80ms to 2s"]
---

Run a health check of the PostgreSQL database with the pg-doctor subagent.

Symptom reported by the user, if any: $ARGUMENTS

Ask the pg-doctor subagent to investigate, starting from the symptom if there is one and otherwise covering slow statements, lock waits, bloat, unused indexes and replication. Then present its findings to the user ordered by impact. Keep the fixes as recommendations: pg-doctor is read-only and nothing has been changed.
