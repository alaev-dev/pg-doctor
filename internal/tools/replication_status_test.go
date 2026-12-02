package tools_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/testpg"
	"github.com/alaev-dev/pg-doctor/internal/tools"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestReplicationStatus(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a replica container")
	}
	ctx := context.Background()
	admin := adminPool(t)
	session := readOnlySession(t)

	t.Run("a primary without replicas reports none", func(t *testing.T) {
		out := callTool[tools.ReplicationStatusOutput](t, session, "replication_status", nil)
		if out.Role != "primary" || len(out.Replicas) != 0 || out.Standby != nil {
			t.Fatalf("want a primary with no replicas, got %+v", out)
		}
	})

	t.Run("reports an abandoned slot that keeps WAL", func(t *testing.T) {
		mustExec(t, admin, "SELECT pg_create_physical_replication_slot('abandoned_slot', true)")
		t.Cleanup(func() { mustExec(t, admin, "SELECT pg_drop_replication_slot('abandoned_slot')") })
		mustExec(t, admin, "CREATE TABLE wal_filler AS SELECT g, repeat('x', 100) AS pad FROM generate_series(1, 50000) g")
		out := callTool[tools.ReplicationStatusOutput](t, session, "replication_status", nil)
		i := slices.IndexFunc(out.Slots, func(s tools.ReplicationSlot) bool { return s.Name == "abandoned_slot" })
		if i < 0 || out.Slots[i].Active || out.Slots[i].RetainedWALBytes < 1<<20 {
			t.Errorf("want an inactive slot retaining over 1 MiB, got %+v", out.Slots)
		}
	})

	replica, err := testpg.Current().StartReplica(ctx, "reporting_replica")
	if err != nil {
		t.Fatalf("start replica: %v", err)
	}
	t.Cleanup(func() {
		_ = replica.Stop()
		_, _ = admin.Exec(context.Background(), "SELECT pg_drop_replication_slot('reporting_replica')")
	})
	replicaAdmin, err := pgxpool.New(ctx, replica.DSN)
	if err != nil {
		t.Fatalf("replica admin pool: %v", err)
	}
	t.Cleanup(replicaAdmin.Close)

	var streaming tools.ReplicationStatusOutput
	eventually(t, 30*time.Second, "the replica to stream", func() bool {
		streaming = callTool[tools.ReplicationStatusOutput](t, session, "replication_status", nil)
		return len(streaming.Replicas) == 1 && streaming.Replicas[0].State == "streaming"
	})

	t.Run("a healthy replica shows no meaningful lag", func(t *testing.T) {
		if lag := streaming.Replicas[0].ReplayLagBytes; lag > 1<<20 {
			t.Errorf("want under 1 MiB of replay lag on an idle healthy replica, got %d", lag)
		}
	})

	t.Run("vacuum_health shows the slot of a replica with hot_standby_feedback as a horizon holder", func(t *testing.T) {
		var holder tools.HorizonHolder
		eventually(t, 30*time.Second, "the replica's feedback to reach its slot", func() bool {
			out := callTool[tools.VacuumHealthOutput](t, session, "vacuum_health", nil)
			i := slices.IndexFunc(out.HorizonHolders, func(h tools.HorizonHolder) bool { return h.Name == "reporting_replica" })
			if i >= 0 {
				holder = out.HorizonHolders[i]
			}
			return i >= 0
		})
		if holder.Kind != "replication_slot" || holder.CatalogOnly || holder.Active == nil || !*holder.Active {
			t.Errorf("want an active physical slot holding user tables, got %+v", holder)
		}
	})

	if _, err := replicaAdmin.Exec(ctx, "SELECT pg_wal_replay_pause()"); err != nil {
		t.Fatalf("pause replay: %v", err)
	}
	t.Cleanup(func() { _, _ = replicaAdmin.Exec(context.Background(), "SELECT pg_wal_replay_resume()") })
	mustExec(t, admin, "INSERT INTO wal_filler SELECT g, repeat('y', 100) FROM generate_series(1, 200000) g")

	t.Run("the primary sees replay falling behind while sending keeps up", func(t *testing.T) {
		var out tools.ReplicationStatusOutput
		eventually(t, 30*time.Second, "replay lag to grow", func() bool {
			out = callTool[tools.ReplicationStatusOutput](t, session, "replication_status", nil)
			return len(out.Replicas) == 1 && out.Replicas[0].ReplayLagBytes > 10<<20
		})
		r := out.Replicas[0]
		if r.SentLagBytes >= r.ReplayLagBytes {
			t.Errorf("want sent lag well below replay lag, got sent %d, replay %d", r.SentLagBytes, r.ReplayLagBytes)
		}
		i := slices.IndexFunc(out.Slots, func(s tools.ReplicationSlot) bool { return s.Name == "reporting_replica" })
		if i < 0 || !out.Slots[i].Active {
			t.Errorf("want the replica's slot active, got %+v", out.Slots)
		}
	})

	t.Run("the replica itself reports that replay is paused", func(t *testing.T) {
		replicaSession := readOnlySessionFor(t, replica.DSN)
		var out tools.ReplicationStatusOutput
		eventually(t, 30*time.Second, "the replica to report paused replay", func() bool {
			out = callTool[tools.ReplicationStatusOutput](t, replicaSession, "replication_status", nil)
			return out.Standby != nil && out.Standby.ReplayPauseState == "paused" && out.Standby.ReceivedNotReplayedBytes > 0
		})
		if out.Role != "replica" {
			t.Errorf("want role replica, got %q", out.Role)
		}
	})
}
