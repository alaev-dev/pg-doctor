// Package testpg starts a throwaway PostgreSQL in Docker for integration tests.
package testpg

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

const image = "postgres:17-alpine"

// Main starts PostgreSQL, stores its connection string in *dsn, runs the
// package's tests and removes the container. Use it from TestMain.
func Main(m *testing.M, dsn *string) int {
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, image,
		postgres.WithDatabase("app"),
		postgres.WithUsername("app"),
		postgres.WithPassword("app"),
		postgres.BasicWaitStrategies(),
		// Settings a production database would have for diagnostics:
		// pg_stat_statements for slow_queries, query ids to join activity
		// with statement statistics.
		testcontainers.WithCmdArgs(
			"-c", "shared_preload_libraries=pg_stat_statements",
			"-c", "compute_query_id=on",
			"-c", "track_io_timing=on",
		),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start postgres container (is Docker running?): %v\n", err)
		return 1
	}
	defer func() {
		if err := testcontainers.TerminateContainer(ctr); err != nil {
			fmt.Fprintf(os.Stderr, "terminate postgres container: %v\n", err)
		}
	}()

	*dsn, err = ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		fmt.Fprintf(os.Stderr, "postgres connection string: %v\n", err)
		return 1
	}
	return m.Run()
}
