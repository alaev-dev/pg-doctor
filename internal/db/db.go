package db

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Option func(*options)

type options struct {
	tracer pgx.QueryTracer
}

func WithTracer(t pgx.QueryTracer) Option {
	return func(o *options) { o.tracer = t }
}

func Connect(ctx context.Context, dsn string, stmtTimeout time.Duration, opts ...Option) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse connection string: %w", err)
	}
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	cfg.ConnConfig.Tracer = o.tracer

	params := cfg.ConnConfig.RuntimeParams
	params["default_transaction_read_only"] = "on"
	params["statement_timeout"] = strconv.FormatInt(stmtTimeout.Milliseconds(), 10)
	params["application_name"] = "pg-doctor"

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}
