// Command pg-doctor is an MCP server that gives AI agents read-only
// diagnostics for a PostgreSQL database. It speaks MCP over stdio.
//
// Usage:
//
//	DATABASE_URL=postgres://monitor@localhost:5432/app pg-doctor
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/db"
	"github.com/alaev-dev/pg-doctor/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	version          = "v0.1.0"
	statementTimeout = 5 * time.Second
)

func main() {
	// stdout carries the MCP protocol, so all logs go to stderr.
	log.SetOutput(os.Stderr)
	if err := run(); err != nil {
		log.Fatalf("pg-doctor: %v", err)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is not set")
	}

	pool, err := db.Connect(ctx, dsn, statementTimeout)
	if err != nil {
		return err
	}
	defer pool.Close()

	server := mcp.NewServer(&mcp.Implementation{Name: "pg-doctor", Version: version}, nil)
	tools.Register(server, pool)
	return server.Run(ctx, &mcp.StdioTransport{})
}
