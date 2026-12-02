package harness

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/alaev-dev/pg-doctor/evals/internal/scenario"
	"github.com/alaev-dev/pg-doctor/internal/testpg"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func NewEnv(ctx context.Context, cluster *testpg.Cluster, s *scenario.Scenario, dbName string) (*scenario.Env, error) {
	server, err := pgxpool.New(ctx, cluster.DSN)
	if err != nil {
		return nil, fmt.Errorf("connect to cluster: %w", err)
	}
	defer server.Close()
	ident := pgx.Identifier{dbName}.Sanitize()
	if _, err := server.Exec(ctx, "DROP DATABASE IF EXISTS "+ident+" WITH (FORCE)"); err != nil {
		return nil, fmt.Errorf("drop old trial database: %w", err)
	}
	if _, err := server.Exec(ctx, "CREATE DATABASE "+ident); err != nil {
		return nil, fmt.Errorf("create trial database: %w", err)
	}

	dsn, err := withDatabase(cluster.DSN, dbName)
	if err != nil {
		return nil, err
	}
	adminCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse trial dsn: %w", err)
	}
	adminCfg.MaxConns = 1
	admin, err := pgxpool.NewWithConfig(ctx, adminCfg)
	if err != nil {
		return nil, fmt.Errorf("connect to trial database: %w", err)
	}
	env := &scenario.Env{Cluster: cluster, DSN: dsn, PgDoctorDSN: dsn, Admin: admin, Facts: map[string]string{}}
	env.OnCleanup(func() {
		admin.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if p, err := pgxpool.New(ctx, cluster.DSN); err == nil {
			_, _ = p.Exec(ctx, "DROP DATABASE IF EXISTS "+ident+" WITH (FORCE)")
			p.Close()
		}
	})

	setupCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := s.Setup(setupCtx, env); err != nil {
		env.Cleanup()
		return nil, fmt.Errorf("set up scenario %s: %w", s.Name, err)
	}
	if _, err := admin.Exec(ctx, "SELECT pg_stat_force_next_flush()"); err != nil {
		env.Cleanup()
		return nil, fmt.Errorf("flush setup statistics: %w", err)
	}
	return env, nil
}

func withDatabase(dsn, db string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parse cluster dsn: %w", err)
	}
	u.Path = "/" + db
	return u.String(), nil
}
