// Command pg-doctor is an MCP server that gives AI agents read-only
// diagnostics for a PostgreSQL database.
//
// Usage:
//
//	pg-doctor                                   # MCP over stdio, for a local agent
//	pg-doctor -transport http -addr :8080 \
//	    -tokens-file tokens.json \
//	    -resource-url https://pg-doctor.example.com/mcp   # remote mode
//	pg-doctor token -name ci-bot -scopes pgdoctor:activity  # mint a static token
//
// DATABASE_URL selects the database. Every flag can also be set with an
// environment variable named PGDOCTOR_ plus the flag name in upper case with
// dashes as underscores, for example PGDOCTOR_TOKENS_FILE.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/db"
	"github.com/alaev-dev/pg-doctor/internal/oauth"
	"github.com/alaev-dev/pg-doctor/internal/server"
	"github.com/alaev-dev/pg-doctor/internal/telemetry"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const statementTimeout = 5 * time.Second

func main() {
	// stdout carries the MCP protocol over stdio, so all logs go to stderr.
	log.SetOutput(os.Stderr)
	var err error
	if len(os.Args) > 1 && os.Args[1] == "token" {
		err = runToken(os.Args[2:])
	} else {
		err = runServer(os.Args[1:])
	}
	if err != nil {
		log.Fatalf("pg-doctor: %v", err)
	}
}

type config struct {
	transport           string
	addr                string
	tokensFile          string
	introspectionURL    string
	introspectionID     string
	introspectionSecret string
	audience            string
	resourceURL         string
	authServer          string
	rateLimit           int
	allowNoAuth         bool
}

func parseServerFlags(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("pg-doctor", flag.ContinueOnError)
	fs.StringVar(&c.transport, "transport", env("TRANSPORT", "stdio"), "stdio or http")
	fs.StringVar(&c.addr, "addr", env("ADDR", ":8080"), "listen address in http mode")
	fs.StringVar(&c.tokensFile, "tokens-file", env("TOKENS_FILE", ""), "JSON file of static token hashes and scopes (see 'pg-doctor token')")
	fs.StringVar(&c.introspectionURL, "introspection-url", env("INTROSPECTION_URL", ""), "OAuth 2.0 token introspection endpoint (RFC 7662)")
	fs.StringVar(&c.introspectionID, "introspection-client-id", env("INTROSPECTION_CLIENT_ID", ""), "client id for the introspection endpoint")
	fs.StringVar(&c.introspectionSecret, "introspection-client-secret", env("INTROSPECTION_CLIENT_SECRET", ""), "client secret for the introspection endpoint (prefer PGDOCTOR_INTROSPECTION_CLIENT_SECRET: flags are visible in ps)")
	fs.StringVar(&c.audience, "audience", env("AUDIENCE", ""), "aud claim introspected tokens must carry (required with -introspection-url)")
	fs.StringVar(&c.resourceURL, "resource-url", env("RESOURCE_URL", ""), "public URL of the MCP endpoint, e.g. https://pg-doctor.example.com/mcp")
	fs.StringVar(&c.authServer, "authorization-server", env("AUTHORIZATION_SERVER", ""), "issuer URL advertised to clients in the resource metadata")
	fs.IntVar(&c.rateLimit, "rate-limit", envInt("RATE_LIMIT", 120), "tool calls per minute per token in http mode; 0 disables")
	fs.BoolVar(&c.allowNoAuth, "allow-unauthenticated", envBool("ALLOW_UNAUTHENTICATED"), "serve http without tokens (only behind a trusted proxy)")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	return c, nil
}

func runServer(args []string) error {
	cfg, err := parseServerFlags(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is not set")
	}

	shutdownTracing, err := telemetry.Setup(ctx, version)
	if err != nil {
		return err
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(flushCtx); err != nil {
			log.Printf("flush traces: %v", err)
		}
	}()

	pool, err := db.Connect(ctx, dsn, statementTimeout, db.WithTracer(telemetry.QueryTracer{}))
	if err != nil {
		return err
	}
	defer pool.Close()

	auditLog := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("log", "audit")

	switch cfg.transport {
	case "stdio":
		s := server.New(pool, server.Options{Version: version, AuditLog: auditLog})
		return s.Run(ctx, &mcp.StdioTransport{})
	case "http":
		verifier, err := buildVerifier(cfg, auditLog)
		if err != nil {
			return err
		}
		if verifier == nil {
			log.Printf("WARNING: serving without authentication; every client gets every tool, limited to %d requests per minute per IP", cfg.rateLimit)
		}
		s := server.New(pool, server.Options{Version: version, AuditLog: auditLog, RateLimitPerMinute: cfg.rateLimit})
		var authServers []string
		if cfg.authServer != "" {
			authServers = []string{cfg.authServer}
		}
		handler, err := server.NewHTTPHandler(s, server.HTTPOptions{
			Verifier:             verifier,
			ResourceURL:          cfg.resourceURL,
			AuthorizationServers: authServers,
			Health:               pool.Ping,
			AuditLog:             auditLog,
			// Without tokens there is no caller identity, so limit per IP.
			AnonymousRateLimitPerMinute: cfg.rateLimit,
		})
		if err != nil {
			return err
		}
		log.Printf("pg-doctor %s serving MCP at http://%s/mcp (auth: %s, rate limit: %d/min per token)",
			version, cfg.addr, authMode(cfg), cfg.rateLimit)
		return server.ListenAndServe(ctx, cfg.addr, handler)
	default:
		return fmt.Errorf("unknown transport %q: use stdio or http", cfg.transport)
	}
}

// buildVerifier refuses to start an unauthenticated HTTP server unless that
// was asked for explicitly: a database diagnostics endpoint open to the
// network is a bad default.
func buildVerifier(cfg config, logger *slog.Logger) (auth.TokenVerifier, error) {
	if cfg.tokensFile != "" || cfg.introspectionURL != "" {
		if err := requireHTTPS("-resource-url", cfg.resourceURL); err != nil {
			return nil, err
		}
	}
	switch {
	case cfg.tokensFile != "" && cfg.introspectionURL != "":
		return nil, errors.New("set either -tokens-file or -introspection-url, not both")
	case cfg.tokensFile != "":
		entries, err := oauth.LoadStaticTokens(cfg.tokensFile)
		if err != nil {
			return nil, err
		}
		return oauth.StaticVerifier(entries), nil
	case cfg.introspectionURL != "":
		if err := requireHTTPS("-introspection-url", cfg.introspectionURL); err != nil {
			return nil, err
		}
		// Without an audience check, any token the authorization server issued
		// for another service would be accepted here.
		if cfg.audience == "" {
			return nil, errors.New("-audience is required with -introspection-url: set it to the audience your authorization server puts in tokens for pg-doctor")
		}
		return oauth.Introspection(oauth.IntrospectionConfig{
			URL:          cfg.introspectionURL,
			ClientID:     cfg.introspectionID,
			ClientSecret: cfg.introspectionSecret,
			Audience:     cfg.audience,
			Logger:       logger,
		}), nil
	case cfg.allowNoAuth:
		return nil, nil
	default:
		return nil, errors.New("http mode needs -tokens-file or -introspection-url (or -allow-unauthenticated behind a trusted proxy)")
	}
}

// requireHTTPS refuses cleartext URLs for tokens and client secrets, except
// on the loopback interface for local testing.
func requireHTTPS(flagName, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%s must be an absolute URL, got %q", flagName, raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	if ip := net.ParseIP(u.Hostname()); u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()) {
		return nil
	}
	return fmt.Errorf("%s must use https (bearer tokens would travel in cleartext), got %q", flagName, raw)
}

func authMode(cfg config) string {
	switch {
	case cfg.tokensFile != "":
		return "static tokens"
	case cfg.introspectionURL != "":
		return "OAuth introspection"
	default:
		return "NONE"
	}
}

// runToken mints a static token. The token goes to stdout once; only its
// hash goes into the tokens file.
func runToken(args []string) error {
	fs := flag.NewFlagSet("pg-doctor token", flag.ContinueOnError)
	name := fs.String("name", "", "who or what uses the token, shown in the audit log (required)")
	scopes := fs.String("scopes", "pgdoctor:read", "comma-separated scopes: pgdoctor:read (all tools), pgdoctor:queries, pgdoctor:storage, pgdoctor:activity")
	ttl := fs.Duration("ttl", 0, "lifetime, e.g. 720h; 0 means no expiry")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ttl < 0 {
		return fmt.Errorf("-ttl must not be negative, got %s", *ttl)
	}
	var expires *time.Time
	if *ttl > 0 {
		t := time.Now().Add(*ttl).UTC().Truncate(time.Second)
		expires = &t
	}
	token, entry, err := oauth.NewToken(*name, strings.Split(*scopes, ","), expires)
	if err != nil {
		return err
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("encode token entry: %w", err)
	}
	fmt.Printf("token (give it to the client, it is shown once):\n  %s\n\nadd this entry to the tokens file:\n  %s\n", token, line)
	return nil
}

func env(name, def string) string {
	if v, ok := os.LookupEnv("PGDOCTOR_" + name); ok {
		return v
	}
	return def
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(env(name, "")); err == nil {
		return v
	}
	return def
}

func envBool(name string) bool {
	v, _ := strconv.ParseBool(env(name, "false"))
	return v
}
