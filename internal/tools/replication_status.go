package tools

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ReplicationStatusInput has no parameters; the struct keeps the schema explicit.
type ReplicationStatusInput struct{}

// ReplicaLag is one standby connected to this primary.
type ReplicaLag struct {
	ApplicationName string `json:"application_name"`
	ClientAddr      string `json:"client_addr,omitempty"`
	State           string `json:"state"`
	SyncState       string `json:"sync_state"`
	// SentLagBytes is WAL not yet sent: network or sender trouble.
	SentLagBytes int64 `json:"sent_lag_bytes"`
	// ReplayLagBytes is WAL the standby has not applied yet. If it is large
	// while SentLagBytes is small, the standby receives but does not replay.
	ReplayLagBytes   int64   `json:"replay_lag_bytes"`
	WriteLagSeconds  float64 `json:"write_lag_seconds"`
	FlushLagSeconds  float64 `json:"flush_lag_seconds"`
	ReplayLagSeconds float64 `json:"replay_lag_seconds"`
}

// ReplicationSlot is a slot that makes the server keep WAL for a consumer.
type ReplicationSlot struct {
	Name             string `json:"name"`
	Type             string `json:"type"`
	Database         string `json:"database,omitempty"`
	Active           bool   `json:"active"`
	RetainedWALBytes int64  `json:"retained_wal_bytes"`
	WALStatus        string `json:"wal_status,omitempty"`
}

// StandbyState describes this server when it is itself a replica.
type StandbyState struct {
	// ReceivedNotReplayedBytes is WAL received from the primary but not yet applied.
	ReceivedNotReplayedBytes int64 `json:"received_not_replayed_bytes"`
	// ReplayPauseState is "not paused", "pause requested" or "paused", or
	// "unknown" if this role may not read it.
	ReplayPauseState string `json:"replay_pause_state"`
	// SecondsSinceLastReplayedCommit grows while the primary is idle even
	// when the replica is fully caught up; check ReceivedNotReplayedBytes too.
	SecondsSinceLastReplayedCommit float64 `json:"seconds_since_last_replayed_commit"`
}

// ReplicationStatusOutput is the structured result of replication_status.
type ReplicationStatusOutput struct {
	Role     string            `json:"role"`
	Replicas []ReplicaLag      `json:"replicas"`
	Slots    []ReplicationSlot `json:"slots"`
	Standby  *StandbyState     `json:"standby,omitempty"`
}

const replicasSQL = `
SELECT coalesce(application_name, ''), coalesce(client_addr::text, ''), coalesce(state, ''), coalesce(sync_state, ''),
       coalesce(pg_wal_lsn_diff(pg_current_wal_lsn(), sent_lsn), 0)::bigint,
       coalesce(pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn), 0)::bigint,
       coalesce(extract(epoch FROM write_lag), 0)::float8,
       coalesce(extract(epoch FROM flush_lag), 0)::float8,
       coalesce(extract(epoch FROM replay_lag), 0)::float8
FROM pg_stat_replication
ORDER BY application_name, client_addr`

const slotsSQL = `
SELECT slot_name, slot_type, coalesce(database, ''), active,
       coalesce(pg_wal_lsn_diff(
         CASE WHEN pg_is_in_recovery() THEN pg_last_wal_receive_lsn() ELSE pg_current_wal_lsn() END,
         restart_lsn), 0)::bigint,
       coalesce(wal_status, '')
FROM pg_replication_slots
ORDER BY active, 5 DESC, slot_name`

const standbySQL = `
SELECT coalesce(pg_wal_lsn_diff(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn()), 0)::bigint,
       coalesce(extract(epoch FROM now() - pg_last_xact_replay_timestamp()), -1)::float8`

// ReplicationStatus runs the queries behind the replication_status tool.
func ReplicationStatus(ctx context.Context, q Querier, _ ReplicationStatusInput) (ReplicationStatusOutput, error) {
	out := ReplicationStatusOutput{Replicas: []ReplicaLag{}, Slots: []ReplicationSlot{}}

	var inRecovery bool
	if err := q.QueryRow(ctx, "SELECT pg_is_in_recovery()").Scan(&inRecovery); err != nil {
		return out, fmt.Errorf("query recovery state: %w", err)
	}
	if inRecovery {
		out.Role = "replica"
		st := &StandbyState{ReplayPauseState: "unknown"}
		if err := q.QueryRow(ctx, standbySQL).Scan(&st.ReceivedNotReplayedBytes, &st.SecondsSinceLastReplayedCommit); err != nil {
			return out, fmt.Errorf("query standby state: %w", err)
		}
		// Reading the pause state may need privileges this role lacks; the
		// rest of the answer is still useful without it.
		var pause string
		if err := q.QueryRow(ctx, "SELECT pg_get_wal_replay_pause_state()").Scan(&pause); err == nil {
			st.ReplayPauseState = pause
		}
		out.Standby = st
	} else {
		out.Role = "primary"
		rows, err := q.Query(ctx, replicasSQL)
		if err != nil {
			return out, fmt.Errorf("query replicas: %w", err)
		}
		for rows.Next() {
			var r ReplicaLag
			if err := rows.Scan(&r.ApplicationName, &r.ClientAddr, &r.State, &r.SyncState, &r.SentLagBytes,
				&r.ReplayLagBytes, &r.WriteLagSeconds, &r.FlushLagSeconds, &r.ReplayLagSeconds); err != nil {
				rows.Close()
				return out, fmt.Errorf("scan replica row: %w", err)
			}
			out.Replicas = append(out.Replicas, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, fmt.Errorf("read replica rows: %w", err)
		}
	}

	rows, err := q.Query(ctx, slotsSQL)
	if err != nil {
		return out, fmt.Errorf("query replication slots: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s ReplicationSlot
		if err := rows.Scan(&s.Name, &s.Type, &s.Database, &s.Active, &s.RetainedWALBytes, &s.WALStatus); err != nil {
			return out, fmt.Errorf("scan slot row: %w", err)
		}
		out.Slots = append(out.Slots, s)
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("read slot rows: %w", err)
	}
	return out, nil
}

func replicationStatusHandler(q Querier) mcp.ToolHandlerFor[ReplicationStatusInput, ReplicationStatusOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in ReplicationStatusInput) (*mcp.CallToolResult, ReplicationStatusOutput, error) {
		out, err := ReplicationStatus(ctx, q, in)
		return nil, out, err
	}
}
