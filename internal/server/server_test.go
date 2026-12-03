package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/db"
	"github.com/alaev-dev/pg-doctor/internal/oauth"
	"github.com/alaev-dev/pg-doctor/internal/server"
	"github.com/alaev-dev/pg-doctor/internal/telemetry"
	"github.com/alaev-dev/pg-doctor/internal/testpg"
	"github.com/alaev-dev/pg-doctor/internal/tools"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

var dsn string

func TestMain(m *testing.M) { os.Exit(testpg.Main(m, &dsn)) }

type remote struct {
	url    string
	tokens map[string]string
	audit  *syncBuffer
}

func startRemote(t *testing.T, rateLimitPerMinute, burst int) *remote {
	t.Helper()
	return startRemoteWithSessionLimit(t, rateLimitPerMinute, burst, 0)
}

func startRemoteWithSessionLimit(t *testing.T, rateLimitPerMinute, burst, sessionsPerMinute int) *remote {
	t.Helper()
	pool := readOnlyPool(t)
	r := &remote{tokens: map[string]string{}, audit: &syncBuffer{}}

	var entries []oauth.StaticToken
	for name, scopes := range map[string][]string{
		"activity-bot": {tools.ScopeActivity},
		"full-access":  {tools.ScopeAll},
	} {
		token, entry, err := oauth.NewToken(name, scopes, nil)
		if err != nil {
			t.Fatalf("new token: %v", err)
		}
		r.tokens[name] = token
		entries = append(entries, entry)
	}

	s := server.New(pool, server.Options{
		Version:            "test",
		AuditLog:           slog.New(slog.NewJSONHandler(r.audit, nil)),
		RateLimitPerMinute: rateLimitPerMinute,
		RateLimitBurst:     burst,

		SessionRateLimitPerMinute: sessionsPerMinute,
	})
	var handler http.Handler
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { handler.ServeHTTP(w, req) }))
	t.Cleanup(ts.Close)
	r.url = ts.URL

	var err error
	handler, err = server.NewHTTPHandler(s, server.HTTPOptions{
		Verifier:             oauth.StaticVerifier(entries),
		ResourceURL:          ts.URL + "/mcp",
		AuthorizationServers: []string{"https://auth.example.com"},
		Health:               pool.Ping,
		AuditLog:             slog.New(slog.NewJSONHandler(r.audit, nil)),
	})
	if err != nil {
		t.Fatalf("http handler: %v", err)
	}
	return r
}

func (r *remote) connect(t *testing.T, tokenName string) *mcp.ClientSession {
	t.Helper()
	session, err := r.dial(tokenName)
	if err != nil {
		t.Fatalf("connect as %s: %v", tokenName, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func (r *remote) dial(tokenName string) (*mcp.ClientSession, error) {
	transport := &mcp.StreamableClientTransport{
		Endpoint:   r.url + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{token: r.tokens[tokenName]}},
		MaxRetries: -1,
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "test"}, nil)
	return client.Connect(context.Background(), transport, nil)
}

func (r *remote) post(t *testing.T, tokenName, sessionID, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, r.url+"/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+r.tokens[tokenName])
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
		req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("post as %s: %v", tokenName, err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestHTTPRequiresAToken(t *testing.T) {
	r := startRemote(t, 0, 0)
	resp, err := http.Post(r.url+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401 without a token, got %s", resp.Status)
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	if !strings.Contains(challenge, `resource_metadata="`+r.url+`/.well-known/oauth-protected-resource"`) {
		t.Errorf("401 must point clients at the resource metadata, got %q", challenge)
	}
}

func TestHTTPAuditsRejectedTokens(t *testing.T) {
	r := startRemote(t, 0, 0)
	req, _ := http.NewRequest(http.MethodPost, r.url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer pgd_guessed")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401 for a guessed token, got %s", resp.Status)
	}
	if !slices.ContainsFunc(r.audit.entries(t), func(e map[string]any) bool { return e["msg"] == "authentication failed" }) {
		t.Error("a rejected token must leave a line in the audit log")
	}
}

func TestHTTPRefusesCrossOriginRequests(t *testing.T) {
	r := startRemote(t, 0, 0)
	req, _ := http.NewRequest(http.MethodPost, r.url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+r.tokens["full-access"])
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("want 403 for a cross-site browser request, got %s", resp.Status)
	}
}

func TestHTTPPublishesResourceMetadata(t *testing.T) {
	r := startRemote(t, 0, 0)
	resp, err := http.Get(r.url + "/.well-known/oauth-protected-resource")
	if err != nil {
		t.Fatalf("get metadata: %v", err)
	}
	defer resp.Body.Close()
	var meta struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ScopesSupported      []string `json:"scopes_supported"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if meta.Resource != r.url+"/mcp" || !slices.Contains(meta.ScopesSupported, tools.ScopeActivity) ||
		!slices.Contains(meta.AuthorizationServers, "https://auth.example.com") {
		t.Errorf("unexpected metadata: %+v", meta)
	}
}

func TestHTTPHealthz(t *testing.T) {
	r := startRemote(t, 0, 0)
	resp, err := http.Get(r.url + "/healthz")
	if err != nil {
		t.Fatalf("get healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("want 200 from healthz, got %s", resp.Status)
	}
}

func TestTokenScopesLimitTools(t *testing.T) {
	r := startRemote(t, 0, 0)
	ctx := context.Background()

	t.Run("a scoped token sees only its tools", func(t *testing.T) {
		got := toolNames(t, r.connect(t, "activity-bot"))
		if !slices.Equal(got, []string{"blocking_locks", "replication_status", "vacuum_health"}) {
			t.Errorf("activity-bot must see only the activity tools, got %v", got)
		}
	})

	t.Run("the audit log records how many tools a token listed", func(t *testing.T) {
		toolNames(t, r.connect(t, "activity-bot"))
		if !slices.ContainsFunc(r.audit.entries(t), func(e map[string]any) bool {
			return e["msg"] == "tool list" && e["subject"] == "activity-bot" && e["tools"] == float64(3) && e["outcome"] == "ok"
		}) {
			t.Errorf("want a tool list entry for activity-bot with 3 tools in %v", r.audit.entries(t))
		}
	})

	t.Run("a scoped token cannot call a hidden tool", func(t *testing.T) {
		session := r.connect(t, "activity-bot")
		_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "slow_queries"})
		if err == nil || !strings.Contains(err.Error(), "requires scope pgdoctor:queries") {
			t.Fatalf("want a scope error, got %v", err)
		}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "blocking_locks"})
		if err != nil || res.IsError {
			t.Fatalf("blocking_locks must work for activity-bot: %v %+v", err, res)
		}
	})

	t.Run("an unknown tool is refused without echoing a huge name", func(t *testing.T) {
		_, err := r.connect(t, "full-access").CallTool(ctx, &mcp.CallToolParams{Name: strings.Repeat("x", 10000)})
		if err == nil || len(err.Error()) > 1000 {
			t.Fatalf("want a short error for an unknown tool, got %d bytes", len(fmt.Sprint(err)))
		}
	})

	t.Run("pgdoctor:read sees every tool", func(t *testing.T) {
		got := toolNames(t, r.connect(t, "full-access"))
		if want := allToolNames(t); !slices.Equal(got, want) {
			t.Errorf("want every tool %v, got %v", want, got)
		}
	})

	t.Run("the audit log names the caller and the outcome", func(t *testing.T) {
		entries := r.audit.entries(t)
		if !hasEntry(entries, "activity-bot", "slow_queries", "denied") {
			t.Errorf("want a denied slow_queries call by activity-bot in %v", entries)
		}
		if !hasEntry(entries, "activity-bot", "blocking_locks", "ok") {
			t.Errorf("want an ok blocking_locks call by activity-bot in %v", entries)
		}
		for _, e := range entries {
			if e["client"] != "test-agent" || e["duration_ms"] == nil || e["session"] == "" {
				t.Errorf("audit entry misses client, duration or session: %v", e)
			}
		}
	})
}

func TestRateLimitPerToken(t *testing.T) {
	r := startRemote(t, 60, 2)
	ctx := context.Background()
	bot := r.connect(t, "activity-bot")

	for i := range 2 {
		res, err := bot.CallTool(ctx, &mcp.CallToolParams{Name: "blocking_locks"})
		if err != nil || res.IsError {
			t.Fatalf("call %d within the burst must succeed: %v %+v", i+1, err, res)
		}
	}
	res, err := bot.CallTool(ctx, &mcp.CallToolParams{Name: "blocking_locks"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if !res.IsError || !strings.Contains(text(res), "rate limit exceeded") {
		t.Fatalf("want a rate limit tool error the agent can read, got %+v", res)
	}

	res, err = r.connect(t, "full-access").CallTool(ctx, &mcp.CallToolParams{Name: "blocking_locks"})
	if err != nil || res.IsError {
		t.Fatalf("another token must not be limited: %v %+v", err, res)
	}
	if !hasEntry(r.audit.entries(t), "activity-bot", "blocking_locks", "rate_limited") {
		t.Error("want the rate-limited call in the audit log")
	}
}

func TestNewSessionsAreLimitedPerToken(t *testing.T) {
	r := startRemoteWithSessionLimit(t, 0, 0, 3)
	ctx := context.Background()
	open, err := r.dial("activity-bot")
	if err != nil {
		t.Fatalf("the first session must open within a burst of 1, so a protocol probe that opens no session must not be charged: %v", err)
	}
	t.Cleanup(func() { _ = open.Close() })

	second, err := r.dial("activity-bot")
	if err == nil {
		_ = second.Close()
		t.Fatal("want a second session within the burst refused")
	}
	if !strings.Contains(err.Error(), "Reuse an open session") {
		t.Fatalf("want advice to reuse the open session, got %v", err)
	}

	t.Run("a refused session does not stay open", func(t *testing.T) {
		resp := r.post(t, "activity-bot", "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"flood","version":"0"}}}`)
		if body, _ := io.ReadAll(resp.Body); !strings.Contains(string(body), "rate limit exceeded") {
			t.Fatalf("want the initialize refused, got %s %q", resp.Status, body)
		}
		id := resp.Header.Get("Mcp-Session-Id")
		if id == "" {
			return
		}
		if again := r.post(t, "activity-bot", id, `{"jsonrpc":"2.0","id":2,"method":"ping"}`); again.StatusCode != http.StatusNotFound {
			t.Errorf("the refused session %s must be gone, got %s", id, again.Status)
		}
	})

	t.Run("an open session keeps working", func(t *testing.T) {
		res, err := open.CallTool(ctx, &mcp.CallToolParams{Name: "blocking_locks"})
		if err != nil || res.IsError {
			t.Fatalf("the open session must not be limited: %v %+v", err, res)
		}
	})

	t.Run("another token is not affected", func(t *testing.T) {
		r.connect(t, "full-access")
	})

	t.Run("session starts and refusals are in the audit log", func(t *testing.T) {
		entries := r.audit.entries(t)
		session := func(subject, outcome, client string) bool {
			return slices.ContainsFunc(entries, func(e map[string]any) bool {
				return e["msg"] == "session start" && e["subject"] == subject && e["outcome"] == outcome && e["client"] == client
			})
		}
		if !session("activity-bot", "ok", "test-agent") {
			t.Errorf("want the opened session in %v", entries)
		}
		if !session("activity-bot", "rate_limited", "flood") {
			t.Errorf("want the refused session with its client name in %v", entries)
		}
	})
}

func TestStdioGetsEveryToolWithoutLimits(t *testing.T) {
	pool := readOnlyPool(t)
	s := server.New(pool, server.Options{Version: "test", RateLimitPerMinute: 1, RateLimitBurst: 1})
	session := inMemorySession(t, s)
	if got := toolNames(t, session); len(got) != len(tools.AllToolNames()) {
		t.Fatalf("stdio must see all tools, got %v", got)
	}
	for range 3 {
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "blocking_locks"})
		if err != nil || res.IsError {
			t.Fatalf("stdio calls must not be rate limited: %v %+v", err, res)
		}
	}
}

func TestTracesToolCallsAndTheirSQL(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	if _, err := telemetry.Setup(context.Background(), "test"); err != nil {
		t.Fatalf("telemetry setup: %v", err)
	}

	pool, err := db.Connect(context.Background(), dsn, 5*time.Second, db.WithTracer(telemetry.QueryTracer{}))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	session := inMemorySession(t, server.New(pool, server.Options{Version: "test"}))

	const parentTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	_, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "table_bloat",
		Meta: mcp.Meta{"traceparent": "00-" + parentTrace + "-00f067aa0ba902b7-01"},
	})
	if err != nil {
		t.Fatalf("call: %v", err)
	}

	spans := recorder.Ended()
	i := slices.IndexFunc(spans, func(s sdktrace.ReadOnlySpan) bool { return s.Name() == "tools/call table_bloat" })
	if i < 0 {
		t.Fatalf("want a span for the tool call, got %v", spanNames(spans))
	}
	toolSpan := spans[i]
	if toolSpan.SpanContext().TraceID().String() != parentTrace {
		t.Errorf("tool span must continue the caller's trace %s, got %s", parentTrace, toolSpan.SpanContext().TraceID())
	}
	if !hasAttr(toolSpan.Attributes(), "gen_ai.tool.name", "table_bloat") || !hasAttr(toolSpan.Attributes(), "mcp.method.name", "tools/call") {
		t.Errorf("tool span misses MCP attributes: %v", toolSpan.Attributes())
	}
	sqlSpans := 0
	for _, s := range spans {
		if s.Name() == "postgresql" && s.Parent().SpanID() == toolSpan.SpanContext().SpanID() {
			sqlSpans++
			if !hasAttr(s.Attributes(), "db.system.name", "postgresql") {
				t.Errorf("SQL span misses db.system.name: %v", s.Attributes())
			}
		}
	}
	if sqlSpans == 0 {
		t.Errorf("want SQL spans under the tool span, got %v", spanNames(spans))
	}
}

func TestPrompts(t *testing.T) {
	session := inMemorySession(t, server.New(readOnlyPool(t), server.Options{Version: "test"}))
	ctx := context.Background()
	list, err := session.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatalf("list prompts: %v", err)
	}
	var names []string
	for _, p := range list.Prompts {
		names = append(names, p.Name)
	}
	if !slices.Contains(names, "diagnose_slow_database") || !slices.Contains(names, "investigate_locks") {
		t.Fatalf("want both prompts, got %v", names)
	}
	res, err := session.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      "diagnose_slow_database",
		Arguments: map[string]string{"symptom": "checkout p99 is 2s"},
	})
	if err != nil {
		t.Fatalf("get prompt: %v", err)
	}
	body := res.Messages[0].Content.(*mcp.TextContent).Text
	for _, want := range []string{"checkout p99 is 2s", "slow_queries", "blocking_locks", "table_bloat", "vacuum_health"} {
		if !strings.Contains(body, want) {
			t.Errorf("prompt should mention %q", want)
		}
	}
}

func TestInstructionsTellTheAgentWhenToUseEveryTool(t *testing.T) {
	session := inMemorySession(t, server.New(readOnlyPool(t), server.Options{Version: "test"}))
	instructions := session.InitializeResult().Instructions
	for _, name := range tools.AllToolNames() {
		if !strings.Contains(instructions, name) {
			t.Errorf("server instructions never mention %s, so an agent has no hint when to call it", name)
		}
	}
}

func readOnlyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := db.Connect(context.Background(), dsn, 5*time.Second)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func inMemorySession(t *testing.T, s *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

type bearer struct {
	token   string
	headers map[string]string
}

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+b.token)
	for k, v := range b.headers {
		req.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(req)
}

func toolNames(t *testing.T, s *mcp.ClientSession) []string {
	t.Helper()
	list, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	var names []string
	for _, tl := range list.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	return names
}

func allToolNames(t *testing.T) []string {
	t.Helper()
	names := tools.AllToolNames()
	slices.Sort(names)
	return names
}

func text(res *mcp.CallToolResult) string {
	var s string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			s += tc.Text
		}
	}
	return s
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) entries(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(b.buf.Bytes()))
	for sc.Scan() {
		var e map[string]any
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("audit line is not JSON: %s", sc.Text())
		}
		out = append(out, e)
	}
	return out
}

func hasEntry(entries []map[string]any, subject, tool, outcome string) bool {
	return slices.ContainsFunc(entries, func(e map[string]any) bool {
		return e["subject"] == subject && e["tool"] == tool && e["outcome"] == outcome
	})
}

func spanNames(spans []sdktrace.ReadOnlySpan) []string {
	var names []string
	for _, s := range spans {
		names = append(names, s.Name())
	}
	return names
}

func hasAttr(attrs []attribute.KeyValue, key, value string) bool {
	return slices.ContainsFunc(attrs, func(a attribute.KeyValue) bool {
		return string(a.Key) == key && a.Value.AsString() == value
	})
}

func TestRefusedCallsDoNotUseTheRateLimit(t *testing.T) {
	r := startRemote(t, 60, 1)
	bot := r.connect(t, "activity-bot")
	ctx := context.Background()
	for range 3 {
		if _, err := bot.CallTool(ctx, &mcp.CallToolParams{Name: "slow_queries"}); err == nil {
			t.Fatal("slow_queries must be refused for activity-bot")
		}
	}
	res, err := bot.CallTool(ctx, &mcp.CallToolParams{Name: "blocking_locks"})
	if err != nil || res.IsError {
		t.Fatalf("refused calls used up the budget: %v %+v", err, res)
	}
}

func TestStdioCallsAreAuditedAsLocal(t *testing.T) {
	audit := &syncBuffer{}
	s := server.New(readOnlyPool(t), server.Options{Version: "test", AuditLog: slog.New(slog.NewJSONHandler(audit, nil))})
	if _, err := inMemorySession(t, s).CallTool(context.Background(), &mcp.CallToolParams{Name: "blocking_locks"}); err != nil {
		t.Fatalf("call: %v", err)
	}
	if !hasEntry(audit.entries(t), "local", "blocking_locks", "ok") {
		t.Errorf("want subject local in %v", audit.entries(t))
	}
}

func TestTraceContextFromHTTPHeaders(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	if _, err := telemetry.Setup(context.Background(), "test"); err != nil {
		t.Fatalf("telemetry setup: %v", err)
	}
	r := startRemote(t, 0, 0)
	const parentTrace = "0af7651916cd43dd8448eb211c80319c"
	transport := &mcp.StreamableClientTransport{
		Endpoint: r.url + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{
			token:   r.tokens["full-access"],
			headers: map[string]string{"traceparent": "00-" + parentTrace + "-b7ad6b7169203331-01"},
		}},
		MaxRetries: -1,
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "test"}, nil).Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if _, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_tables"}); err != nil {
		t.Fatalf("call: %v", err)
	}
	i := slices.IndexFunc(recorder.Ended(), func(s sdktrace.ReadOnlySpan) bool { return s.Name() == "tools/call list_tables" })
	if i < 0 {
		t.Fatalf("no tool span in %v", spanNames(recorder.Ended()))
	}
	if got := recorder.Ended()[i].SpanContext().TraceID().String(); got != parentTrace {
		t.Errorf("want trace %s from the traceparent header, got %s", parentTrace, got)
	}
}

func TestHealthzAnswersFromACache(t *testing.T) {
	var pings atomic.Int32
	h, err := server.NewHTTPHandler(server.New(readOnlyPool(t), server.Options{Version: "test"}), server.HTTPOptions{
		Health: func(context.Context) error { pings.Add(1); return nil },
	})
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	for range 5 {
		resp, err := http.Get(ts.URL + "/healthz")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		resp.Body.Close()
	}
	if pings.Load() != 1 {
		t.Errorf("want one database ping for five probes, got %d", pings.Load())
	}
}

func TestUnauthenticatedModeLimitsRequestsPerIP(t *testing.T) {
	h, err := server.NewHTTPHandler(server.New(readOnlyPool(t), server.Options{Version: "test"}), server.HTTPOptions{AnonymousRateLimitPerMinute: 6})
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	post := func() int {
		resp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(); code == http.StatusTooManyRequests {
		t.Fatal("the first request must pass")
	}
	if code := post(); code != http.StatusTooManyRequests {
		t.Errorf("want 429 for the second request within the burst of 1, got %d", code)
	}
}
