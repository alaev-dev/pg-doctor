package server

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/telemetry"
	"github.com/alaev-dev/pg-doctor/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/time/rate"
)

// Outcomes recorded in the audit log.
const (
	outcomeOK          = "ok"
	outcomeToolError   = "tool_error"
	outcomeError       = "error"
	outcomeDenied      = "denied"
	outcomeRateLimited = "rate_limited"
)

// callRecord travels down the middleware chain so inner layers can tell the
// audit log why a call ended the way it did.
type callRecord struct{ outcome string }

type callRecordKey struct{}

func recordOutcome(ctx context.Context, outcome string) {
	if rec, ok := ctx.Value(callRecordKey{}).(*callRecord); ok {
		rec.outcome = outcome
	}
}

func tokenInfo(req mcp.Request) *auth.TokenInfo {
	if extra := req.GetExtra(); extra != nil {
		return extra.TokenInfo
	}
	return nil
}

func callParams(req mcp.Request) *mcp.CallToolParamsRaw {
	if !mcp.HasParams(req) {
		return nil
	}
	p, _ := req.GetParams().(*mcp.CallToolParamsRaw)
	return p
}

// tracing starts a server span for every MCP request. The parent comes from
// the W3C traceparent in the request's _meta (the MCP convention) or, over
// HTTP, from the request headers. Span names and attributes follow the
// OpenTelemetry semantic conventions for MCP.
func tracing() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			ctx = extractParent(ctx, req)
			name := method
			attrs := []attribute.KeyValue{attribute.String("mcp.method.name", method)}
			if s, ok := req.GetSession().(*mcp.ServerSession); ok && s.ID() != "" {
				attrs = append(attrs, attribute.String("mcp.session.id", s.ID()))
			}
			if p := callParams(req); p != nil && method == "tools/call" {
				name = method + " " + toolName(p)
				attrs = append(attrs,
					attribute.String("gen_ai.tool.name", toolName(p)),
					attribute.String("gen_ai.operation.name", "execute_tool"))
			}
			ctx, span := telemetry.Tracer().Start(ctx, name, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))
			defer span.End()

			res, err := next(ctx, method, req)
			switch {
			case err != nil:
				span.RecordError(err)
				span.SetStatus(codes.Error, truncate(err.Error(), 512))
				span.SetAttributes(attribute.String("error.type", fmt.Sprintf("%T", err)))
			case isToolError(res):
				span.SetStatus(codes.Error, "tool error")
				span.SetAttributes(attribute.String("error.type", "tool_error"))
			}
			return res, err
		}
	}
}

func extractParent(ctx context.Context, req mcp.Request) context.Context {
	prop := otel.GetTextMapPropagator()
	if mcp.HasParams(req) {
		carrier := propagation.MapCarrier{}
		for k, v := range req.GetParams().GetMeta() {
			if s, ok := v.(string); ok && (k == "traceparent" || k == "tracestate" || k == "baggage") {
				carrier[k] = s
			}
		}
		if carrier["traceparent"] != "" {
			return prop.Extract(ctx, carrier)
		}
	}
	if extra := req.GetExtra(); extra != nil && extra.Header != nil {
		return prop.Extract(ctx, propagation.HeaderCarrier(extra.Header))
	}
	return ctx
}

func isToolError(res mcp.Result) bool {
	r, ok := res.(*mcp.CallToolResult)
	return ok && r != nil && r.IsError
}

// audit writes one structured log line per tool call: who called which tool
// with which arguments, how long it took and how it ended. It goes to stderr
// (stdout is the MCP protocol over stdio).
func audit(logger *slog.Logger) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			p := callParams(req)
			if method != "tools/call" || p == nil {
				return next(ctx, method, req)
			}
			rec := &callRecord{}
			ctx = context.WithValue(ctx, callRecordKey{}, rec)
			start := time.Now()
			res, err := next(ctx, method, req)

			if rec.outcome == "" {
				switch {
				case err != nil:
					rec.outcome = outcomeError
				case isToolError(res):
					rec.outcome = outcomeToolError
				default:
					rec.outcome = outcomeOK
				}
			}
			attrs := []any{
				slog.String("tool", toolName(p)),
				slog.String("arguments", truncate(string(p.Arguments), 512)),
				slog.String("outcome", rec.outcome),
				slog.Int64("duration_ms", time.Since(start).Milliseconds()),
				slog.String("subject", subject(req)),
			}
			if s, ok := req.GetSession().(*mcp.ServerSession); ok {
				attrs = append(attrs, slog.String("session", s.ID()))
				if ip := s.InitializeParams(); ip != nil && ip.ClientInfo != nil {
					attrs = append(attrs, slog.String("client", truncate(ip.ClientInfo.Name, 128)))
				}
			}
			if sc := trace.SpanContextFromContext(ctx); sc.HasTraceID() {
				attrs = append(attrs, slog.String("trace_id", sc.TraceID().String()))
			}
			if err != nil {
				attrs = append(attrs, slog.String("error", truncate(err.Error(), 512)))
			} else if r, ok := res.(*mcp.CallToolResult); ok && r != nil && r.IsError {
				attrs = append(attrs, slog.String("error", truncate(resultText(r), 512)))
			}
			level := slog.LevelInfo
			if rec.outcome != outcomeOK {
				level = slog.LevelWarn
			}
			logger.Log(ctx, level, "tool call", attrs...)
			return res, err
		}
	}
}

// subject names the caller for the audit log: the token's user over HTTP,
// "local" over stdio where whoever started the process is the caller.
func subject(req mcp.Request) string {
	if ti := tokenInfo(req); ti != nil && ti.UserID != "" {
		return ti.UserID
	}
	return "local"
}

// authorize hides and refuses tools the caller's token has no scope for.
// Requests without a token come over stdio and get every tool: whoever can
// start the process already holds the database credentials.
func authorize() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			ti := tokenInfo(req)
			if ti == nil {
				return next(ctx, method, req)
			}
			switch method {
			case "tools/list":
				res, err := next(ctx, method, req)
				if lr, ok := res.(*mcp.ListToolsResult); ok && lr != nil {
					lr.Tools = slices.DeleteFunc(slices.Clone(lr.Tools), func(t *mcp.Tool) bool {
						return !tools.Allowed(ti.Scopes, t.Name)
					})
				}
				return res, err
			case "tools/call":
				p := callParams(req)
				if p == nil {
					recordOutcome(ctx, outcomeDenied)
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "tools/call without parameters"}
				}
				if !tools.Allowed(ti.Scopes, p.Name) {
					recordOutcome(ctx, outcomeDenied)
					if tools.ScopeFor(p.Name) == "" {
						return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("unknown tool %q", toolName(p))}
					}
					return nil, &jsonrpc.Error{
						Code:    jsonrpc.CodeInvalidParams,
						Message: fmt.Sprintf("tool %q requires scope %s or %s; this token has %v", p.Name, tools.ScopeFor(p.Name), tools.ScopeAll, ti.Scopes),
					}
				}
			}
			return next(ctx, method, req)
		}
	}
}

// rateLimit caps tool calls per token. Agents retry in loops and can issue
// hundreds of calls a minute; each call is real load on the database. The
// limit is returned as a tool error, so the agent reads it and slows down.
func rateLimit(perMinute, burst int) mcp.Middleware {
	if perMinute <= 0 {
		return func(next mcp.MethodHandler) mcp.MethodHandler { return next }
	}
	if burst <= 0 {
		burst = max(1, perMinute/6)
	}
	var (
		mu       sync.Mutex
		limiters = map[string]*rate.Limiter{}
	)
	limiterFor := func(key string) *rate.Limiter {
		mu.Lock()
		defer mu.Unlock()
		l, ok := limiters[key]
		if !ok {
			l = rate.NewLimiter(rate.Limit(float64(perMinute)/60), burst)
			limiters[key] = l
		}
		return l
	}
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			ti := tokenInfo(req)
			if method != "tools/call" || ti == nil {
				return next(ctx, method, req)
			}
			r := limiterFor(ti.UserID).Reserve()
			if delay := r.Delay(); delay > 0 {
				r.Cancel()
				recordOutcome(ctx, outcomeRateLimited)
				res := &mcp.CallToolResult{IsError: true}
				res.Content = []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(
					"rate limit exceeded: this token may make %d tool calls per minute. Retry in %.0f seconds, and reuse results you already have instead of repeating the same call.",
					perMinute, math.Ceil(delay.Seconds()))}}
				return res, nil
			}
			return next(ctx, method, req)
		}
	}
}

// toolName bounds the client-supplied tool name before it reaches logs,
// span names and error messages.
func toolName(p *mcp.CallToolParamsRaw) string { return truncate(p.Name, 128) }

func resultText(r *mcp.CallToolResult) string {
	var s string
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			s += t.Text
		}
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
