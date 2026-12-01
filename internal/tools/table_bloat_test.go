package tools_test

import (
	"slices"
	"testing"

	"github.com/alaev-dev/pg-doctor/internal/tools"
)

func TestTableBloat(t *testing.T) {
	admin := adminPool(t)

	// bloated: three of every four rows deleted, then vacuumed. Every page
	// keeps some live rows, so VACUUM cannot truncate the file: the table
	// stays four times larger than its data.
	mustExec(t, admin, `
		CREATE TABLE bloated (id int PRIMARY KEY, payload text NOT NULL) WITH (autovacuum_enabled = off);
		INSERT INTO bloated SELECT g, repeat('x', 100) FROM generate_series(1, 40000) g;
		DELETE FROM bloated WHERE id % 4 <> 0;
		CREATE TABLE compact (id int PRIMARY KEY, payload text NOT NULL) WITH (autovacuum_enabled = off);
		INSERT INTO compact SELECT g, repeat('x', 100) FROM generate_series(1, 20000) g;
		CREATE TABLE partly_analyzed (id int);
		INSERT INTO partly_analyzed SELECT generate_series(1, 1000);`)
	// VACUUM and ANALYZE cannot run inside the implicit transaction of a
	// multi-statement string.
	mustExec(t, admin, "VACUUM ANALYZE bloated")
	mustExec(t, admin, "ANALYZE compact")
	mustExec(t, admin, "ANALYZE partly_analyzed")
	mustExec(t, admin, "ALTER TABLE partly_analyzed ADD COLUMN added_later text")

	session := readOnlySession(t)

	t.Run("reports a table with dead space and skips a compact one", func(t *testing.T) {
		out := callTool[tools.TableBloatOutput](t, session, "table_bloat", nil)
		i := slices.IndexFunc(out.Tables, func(b tools.BloatedTable) bool { return b.Table == "bloated" })
		if i < 0 {
			t.Fatalf("want bloated in %v", tableNames(out))
		}
		b := out.Tables[i]
		if b.BloatPct < 50 || b.BloatPct > 90 {
			t.Errorf("want bloat_pct near 75 for bloated, got %.1f (%+v)", b.BloatPct, b)
		}
		if b.EstimatedLiveRows != 10000 {
			t.Errorf("want 10000 estimated live rows, got %d", b.EstimatedLiveRows)
		}
		if b.LastAnalyze == "" {
			t.Error("want last_analyze to be set")
		}
		if slices.Contains(tableNames(out), "compact") {
			t.Errorf("compact must not be reported, got %v", tableNames(out))
		}
	})

	t.Run("counts tables whose statistics are incomplete instead of guessing", func(t *testing.T) {
		out := callTool[tools.TableBloatOutput](t, session, "table_bloat", map[string]any{"min_bloat_bytes": 0, "limit": 100})
		if slices.Contains(tableNames(out), "partly_analyzed") {
			t.Error("partly_analyzed has a column without statistics and must not get an estimate")
		}
		if out.TablesWithoutStats < 1 {
			t.Errorf("want tables_without_stats >= 1, got %d", out.TablesWithoutStats)
		}
	})

	t.Run("filters by minimum bloat", func(t *testing.T) {
		out := callTool[tools.TableBloatOutput](t, session, "table_bloat", map[string]any{"min_bloat_bytes": 1 << 40})
		if len(out.Tables) != 0 {
			t.Errorf("want no tables with 1 TiB of bloat, got %v", tableNames(out))
		}
	})

	t.Run("marks a cut list as truncated", func(t *testing.T) {
		out := callTool[tools.TableBloatOutput](t, session, "table_bloat", map[string]any{"min_bloat_bytes": 0, "limit": 1})
		if len(out.Tables) != 1 || !out.Truncated {
			t.Errorf("want one table and truncated=true, got %d tables, truncated=%v", len(out.Tables), out.Truncated)
		}
	})

	t.Run("rejects negative min_bloat_bytes", func(t *testing.T) {
		callToolExpectError(t, session, "table_bloat", map[string]any{"min_bloat_bytes": -1})
	})
}

func tableNames(out tools.TableBloatOutput) []string {
	names := make([]string, 0, len(out.Tables))
	for _, b := range out.Tables {
		names = append(names, b.Table)
	}
	return names
}
