package tools_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/tools"
	"github.com/jackc/pgx/v5"
)

func TestVacuumHealth(t *testing.T) {
	ctx := context.Background()
	admin := adminPool(t)
	mustExec(t, admin, `
		CREATE TABLE jobs (id int PRIMARY KEY, state text NOT NULL);
		INSERT INTO jobs SELECT g, 'queued' FROM generate_series(1, 2000) g;
		CREATE TABLE payroll (id int PRIMARY KEY, amount int NOT NULL) WITH (autovacuum_enabled = false);
		INSERT INTO payroll SELECT g, g FROM generate_series(1, 100) g;
		ANALYZE jobs, payroll;`)
	session := readOnlySession(t)

	t.Run("reports no holder when no transaction is open", func(t *testing.T) {
		out := callTool[tools.VacuumHealthOutput](t, session, "vacuum_health", nil)
		if len(out.HorizonHolders) != 0 {
			t.Fatalf("pg-doctor's own statement and idle sessions must not count, got %+v", out.HorizonHolders)
		}
	})

	t.Run("reports server settings and every database's distance to wraparound", func(t *testing.T) {
		out := callTool[tools.VacuumHealthOutput](t, session, "vacuum_health", nil)
		if !out.Settings.Autovacuum || out.Settings.AutovacuumFreezeMaxAge != 200_000_000 || out.Settings.IdleInTransactionLimit != "0" {
			t.Errorf("want the default autovacuum settings, got %+v", out.Settings)
		}
		i := slices.IndexFunc(out.Databases, func(d tools.DatabaseXIDAge) bool { return d.Name == "app" })
		if i < 0 || out.Databases[i].XIDAge <= 0 || out.Databases[i].WraparoundPct >= 1 {
			t.Errorf("want app with a young xid age, got %+v", out.Databases)
		}
	})

	exporter := connectAs(t, "nightly-export")
	var exporterPID int32
	if err := exporter.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&exporterPID); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"BEGIN ISOLATION LEVEL REPEATABLE READ", "SELECT count(*) FROM payroll"} {
		if _, err := exporter.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() { _, _ = exporter.Exec(context.Background(), "ROLLBACK") })

	bystander, bystanderPID := acquireConn(t, admin)
	mustExecConn(t, bystander, "SELECT 1")

	churn, _ := acquireConn(t, admin)
	for range 5 {
		mustExecConn(t, churn, "UPDATE jobs SET state = 'secret-state-7' WHERE true")
	}
	mustExecConn(t, churn, "SELECT pg_stat_force_next_flush()")
	mustExecConn(t, churn, "VACUUM jobs")

	twoPhase, _ := acquireConn(t, admin)
	mustExecConn(t, twoPhase, "BEGIN")
	mustExecConn(t, twoPhase, "UPDATE payroll SET amount = amount + 1 WHERE id = 1")
	mustExecConn(t, twoPhase, "PREPARE TRANSACTION 'transfer-42'")
	t.Cleanup(func() { mustExec(t, admin, "ROLLBACK PREPARED 'transfer-42'") })

	var (
		out  tools.VacuumHealthOutput
		jobs tools.VacuumTable
	)
	eventually(t, 10*time.Second, "VACUUM to report the dead rows it could not remove", func() bool {
		out = callTool[tools.VacuumHealthOutput](t, session, "vacuum_health", nil)
		i := slices.IndexFunc(out.Tables, func(tb tools.VacuumTable) bool { return tb.Table == "jobs" })
		if i >= 0 {
			jobs = out.Tables[i]
		}
		return i >= 0 && jobs.LastVacuum != ""
	})

	t.Run("names the idle transaction that keeps VACUUM from removing rows", func(t *testing.T) {
		if len(out.HorizonHolders) == 0 {
			t.Fatal("want the exporter listed")
		}
		h := out.HorizonHolders[0]
		if h.Kind != "session" || h.PID != exporterPID || h.Application != "nightly-export" || h.State != "idle in transaction" {
			t.Errorf("want the nightly-export session first, got %+v", h)
		}
		if h.XminAge < 5 || h.TransactionSeconds <= 0 {
			t.Errorf("its snapshot predates five updates, got xmin_age %d after %gs", h.XminAge, h.TransactionSeconds)
		}
	})

	t.Run("lists a prepared transaction by its gid", func(t *testing.T) {
		i := slices.IndexFunc(out.HorizonHolders, func(h tools.HorizonHolder) bool { return h.Kind == "prepared_transaction" })
		if i < 1 || out.HorizonHolders[i].Name != "transfer-42" || out.HorizonHolders[i].User != "app" {
			t.Errorf("want transfer-42 after the older exporter snapshot, got %+v", out.HorizonHolders)
		}
	})

	t.Run("does not report a session without an open transaction", func(t *testing.T) {
		for _, h := range out.HorizonHolders {
			if h.PID == bystanderPID {
				t.Errorf("idle session %d holds nothing, got %+v", bystanderPID, h)
			}
		}
	})

	t.Run("shows dead rows a vacuum just left behind, above the autovacuum threshold", func(t *testing.T) {
		if jobs.DeadRows < 9000 || jobs.LiveRows != 2000 || jobs.AutovacuumThreshold != 450 || !jobs.AutovacuumEnabled {
			t.Errorf("want about 10000 dead rows over a threshold of 50 + 20%% of 2000, got %+v", jobs)
		}
	})

	t.Run("leaves out tables without dead rows unless ordered by xid age", func(t *testing.T) {
		if slices.ContainsFunc(out.Tables, func(tb tools.VacuumTable) bool { return tb.DeadRows == 0 }) {
			t.Errorf("tables without dead rows are noise here, got %+v", out.Tables)
		}
		byAge := callTool[tools.VacuumHealthOutput](t, session, "vacuum_health", map[string]any{"order_tables_by": "xid_age", "limit": 100})
		i := slices.IndexFunc(byAge.Tables, func(tb tools.VacuumTable) bool { return tb.Table == "payroll" })
		if i < 0 || byAge.Tables[i].AutovacuumEnabled {
			t.Errorf("want payroll listed with autovacuum turned off, got %+v", byAge.Tables)
		}
	})

	t.Run("rejects an unknown ordering", func(t *testing.T) {
		msg := callToolExpectError(t, session, "vacuum_health", map[string]any{"order_tables_by": "size; DROP TABLE jobs"})
		if !strings.Contains(msg, "dead_rows or xid_age") {
			t.Errorf("want the valid orderings named, got %q", msg)
		}
	})

	t.Run("never returns query text", func(t *testing.T) {
		raw, _ := json.Marshal(out)
		if strings.Contains(string(raw), "secret-state-7") || strings.Contains(string(raw), "count(*)") {
			t.Fatalf("output leaks statement text: %s", raw)
		}
	})
}

func connectAs(t *testing.T, application string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["application_name"] = application
	conn, err := pgx.ConnectConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect as %s: %v", application, err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}
