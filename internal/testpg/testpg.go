// Package testpg starts throwaway PostgreSQL servers in Docker for tests and
// evals: a primary configured like a production database, and on demand a
// streaming replica of it.
package testpg

import (
	"context"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

const image = "postgres:17-alpine"

// Cluster is a running primary.
type Cluster struct {
	ctr *postgres.PostgresContainer
	DSN string
}

// Start runs a primary with the settings a production database would have
// for diagnostics: pg_stat_statements for slow_queries, query ids to join
// activity with statement statistics, and replication enabled.
func Start(ctx context.Context) (*Cluster, error) {
	ctr, err := postgres.Run(ctx, image,
		postgres.WithDatabase("app"),
		postgres.WithUsername("app"),
		postgres.WithPassword("app"),
		postgres.BasicWaitStrategies(),
		testcontainers.WithCmdArgs(
			"-c", "shared_preload_libraries=pg_stat_statements",
			"-c", "compute_query_id=on",
			"-c", "track_io_timing=on",
		),
	)
	if err != nil {
		return nil, fmt.Errorf("start postgres container (is Docker running?): %w", err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		_ = testcontainers.TerminateContainer(ctr)
		return nil, fmt.Errorf("postgres connection string: %w", err)
	}
	return &Cluster{ctr: ctr, DSN: dsn}, nil
}

// Stop removes the container.
func (c *Cluster) Stop() error { return testcontainers.TerminateContainer(c.ctr) }

// Replica is a running streaming replica of a Cluster.
type Replica struct {
	ctr testcontainers.Container
	DSN string
	// Slot is the physical replication slot the replica streams from.
	Slot string
}

// Stop removes the replica container. Its slot stays on the primary, inactive.
func (r *Replica) Stop() error { return testcontainers.TerminateContainer(r.ctr) }

// StartReplica clones the primary with pg_basebackup into a new container
// and starts it as a hot standby streaming through a physical slot.
func (c *Cluster) StartReplica(ctx context.Context, slot string) (*Replica, error) {
	// Allow replication connections from other containers, then reload.
	for _, cmd := range [][]string{
		{"sh", "-c", `grep -q '^host replication' "$PGDATA/pg_hba.conf" || echo 'host replication all all trust' >> "$PGDATA/pg_hba.conf"`},
		{"psql", "-U", "app", "-d", "app", "-c", "SELECT pg_reload_conf()"},
	} {
		if err := c.exec(ctx, cmd); err != nil {
			return nil, err
		}
	}
	primaryIP, err := c.ctr.ContainerIP(ctx)
	if err != nil {
		return nil, fmt.Errorf("primary container ip: %w", err)
	}

	script := fmt.Sprintf(`set -e
pg_basebackup -h %s -U app -D /tmp/replica -R -X stream -C -S %s --checkpoint=fast -v
chmod 700 /tmp/replica
exec postgres -D /tmp/replica -c hot_standby=on -c hot_standby_feedback=on`, primaryIP, slot)
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			User:         "postgres",
			Entrypoint:   []string{"sh", "-c", script},
			ExposedPorts: []string{"5432/tcp"},
			WaitingFor: wait.ForAll(
				wait.ForLog("database system is ready to accept read-only connections"),
				wait.ForListeningPort("5432/tcp"),
			).WithDeadline(90 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		return nil, fmt.Errorf("start replica container: %w%s", err, containerLogs(ctx, ctr))
	}
	host, err := ctr.Host(ctx)
	if err != nil {
		_ = testcontainers.TerminateContainer(ctr)
		return nil, fmt.Errorf("replica host: %w", err)
	}
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		_ = testcontainers.TerminateContainer(ctr)
		return nil, fmt.Errorf("replica port: %w", err)
	}
	dsn := fmt.Sprintf("postgres://app:app@%s:%s/app?sslmode=disable", host, port.Port())
	return &Replica{ctr: ctr, DSN: dsn, Slot: slot}, nil
}

// containerLogs returns the tail of a failed container's output, so a broken
// replica explains itself in the test failure.
func containerLogs(ctx context.Context, ctr testcontainers.Container) string {
	if ctr == nil {
		return ""
	}
	defer func() { _ = testcontainers.TerminateContainer(ctr) }()
	rc, err := ctr.Logs(ctx)
	if err != nil {
		return ""
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	if len(b) > 2000 {
		b = b[len(b)-2000:]
	}
	return "\ncontainer output:\n" + string(b)
}

func (c *Cluster) exec(ctx context.Context, cmd []string) error {
	code, out, err := c.ctr.Exec(ctx, cmd)
	if err != nil {
		return fmt.Errorf("exec %v: %w", cmd, err)
	}
	if code != 0 {
		msg, _ := io.ReadAll(out)
		return fmt.Errorf("exec %v: exit %d: %s", cmd, code, msg)
	}
	return nil
}

var current *Cluster

// Current is the cluster started by Main, for tests that need a replica.
func Current() *Cluster { return current }

// Main starts PostgreSQL, stores its connection string in *dsn, runs the
// package's tests and removes the container. Use it from TestMain.
func Main(m *testing.M, dsn *string) int {
	c, err := Start(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := c.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "terminate postgres container: %v\n", err)
		}
	}()
	current = c
	*dsn = c.DSN
	return m.Run()
}
