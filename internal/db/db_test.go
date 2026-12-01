package db_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/db"
	"github.com/alaev-dev/pg-doctor/internal/testpg"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var dsn string

func TestMain(m *testing.M) { os.Exit(testpg.Main(m, &dsn)) }

func TestConnectRejectsWrites(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Connect(ctx, dsn, 5*time.Second)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	_, err = pool.Exec(ctx, "CREATE TABLE must_not_exist (id int)")
	assertPgCode(t, err, "25006") // read_only_sql_transaction
}

func TestTracedConnectionStaysReadOnly(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Connect(ctx, dsn, 5*time.Second, db.WithTracer(noopTracer{}))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	_, err = pool.Exec(ctx, "CREATE TABLE must_not_exist_either (id int)")
	assertPgCode(t, err, "25006") // read_only_sql_transaction
}

type noopTracer struct{}

func (noopTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (noopTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestConnectCancelsSlowStatements(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Connect(ctx, dsn, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	_, err = pool.Exec(ctx, "SELECT pg_sleep(2)")
	assertPgCode(t, err, "57014") // query_canceled
}

func TestConnectFailsWhenDatabaseIsUnreachable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := db.Connect(ctx, "postgres://app:app@127.0.0.1:1/app?connect_timeout=1", time.Second)
	if err == nil {
		t.Fatal("expected an error for an unreachable database, got nil")
	}
}

func assertPgCode(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("want PostgreSQL error %s, got %v", code, err)
	}
	if pgErr.Code != code {
		t.Fatalf("want PostgreSQL error %s, got %s: %s", code, pgErr.Code, pgErr.Message)
	}
}
