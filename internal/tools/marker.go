package tools

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const ownStatementMarker = "/* pg-doctor */ "

type marked struct{ q Querier }

func mark(q Querier) Querier {
	if m, ok := q.(marked); ok {
		return m
	}
	return marked{q: q}
}

func (m marked) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return m.q.Query(ctx, ownStatementMarker+sql, args...)
}

func (m marked) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return m.q.QueryRow(ctx, ownStatementMarker+sql, args...)
}

func (m marked) Acquire(ctx context.Context) (*pgxpool.Conn, error) {
	p, ok := m.q.(RawConnPool)
	if !ok {
		return nil, errors.New("explain_statement needs a connection pool")
	}
	return p.Acquire(ctx)
}
