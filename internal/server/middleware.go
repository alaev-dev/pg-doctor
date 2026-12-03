package server

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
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
)

const (
	outcomeOK          = "ok"
	outcomeToolError   = "tool_error"
	outcomeError       = "error"
	outcomeDenied      = "denied"
	outcomeRateLimited = "rate_limited"
)

const codeRateLimited = -32000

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

func audit(logger *slog.Logger) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			opening := opensSession(req)
			if method != "tools/call" && method != "tools/list" && !opening {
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
			var (
				msg   string
				attrs []any
			)
			switch {
			case method == "tools/call":
				msg = "tool call"
				if p := callParams(req); p != nil {
					attrs = append(attrs,
						slog.String("tool", toolName(p)),
						slog.String("arguments", truncate(string(p.Arguments), 512)))
				}
			case method == "tools/list":
				msg = "tool list"
				if lr, ok := res.(*mcp.ListToolsResult); ok && lr != nil {
					attrs = append(attrs, slog.Int("tools", len(lr.Tools)))
				}
			default:
				if opensSession(req) && rec.outcome != outcomeRateLimited {
					return res, err
				}
				msg = "session start"
				attrs = append(attrs, slog.String("method", truncate(method, 64)))
			}
			attrs = append(attrs,
				slog.String("outcome", rec.outcome),
				slog.Int64("duration_ms", time.Since(start).Milliseconds()),
				slog.String("subject", subject(req)),
			)
			if s, ok := req.GetSession().(*mcp.ServerSession); ok {
				attrs = append(attrs, slog.String("session", s.ID()))
			}
			if c := clientName(req); c != "" {
				attrs = append(attrs, slog.String("client", c))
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
			logger.Log(ctx, level, msg, attrs...)
			return res, err
		}
	}
}

func opensSession(req mcp.Request) bool {
	s, ok := req.GetSession().(*mcp.ServerSession)
	return ok && s.InitializeParams() == nil
}

func clientName(req mcp.Request) string {
	if s, ok := req.GetSession().(*mcp.ServerSession); ok {
		if ip := s.InitializeParams(); ip != nil && ip.ClientInfo != nil {
			return truncate(ip.ClientInfo.Name, 128)
		}
	}
	if mcp.HasParams(req) {
		if ip, ok := req.GetParams().(*mcp.InitializeParams); ok && ip != nil && ip.ClientInfo != nil {
			return truncate(ip.ClientInfo.Name, 128)
		}
	}
	return ""
}

func subject(req mcp.Request) string {
	if ti := tokenInfo(req); ti != nil && ti.UserID != "" {
		return ti.UserID
	}
	return "local"
}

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

func rateLimit(perMinute, burst int) mcp.Middleware {
	if perMinute <= 0 {
		return func(next mcp.MethodHandler) mcp.MethodHandler { return next }
	}
	if burst <= 0 {
		burst = max(1, perMinute/6)
	}
	limiters := newKeyedLimiter(perMinute, burst)
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			ti := tokenInfo(req)
			if method != "tools/call" || ti == nil {
				return next(ctx, method, req)
			}
			r := limiters.get(ti.UserID).Reserve()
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

func limitNewSessions(perMinute int) mcp.Middleware {
	if perMinute <= 0 {
		return func(next mcp.MethodHandler) mcp.MethodHandler { return next }
	}
	limiters := newKeyedLimiter(perMinute, max(1, perMinute/3))
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			ti := tokenInfo(req)
			if ti == nil || !opensSession(req) {
				return next(ctx, method, req)
			}
			l := limiters.get(ti.UserID)
			if tokens := l.Tokens(); tokens < 1 {
				recordOutcome(ctx, outcomeRateLimited)
				return nil, &jsonrpc.Error{
					Code: codeRateLimited,
					Message: fmt.Sprintf("rate limit exceeded: this token may open %d new MCP sessions per minute. Reuse an open session, or retry in %.0f seconds.",
						perMinute, math.Ceil((1-tokens)/float64(l.Limit()))),
				}
			}
			res, err := next(ctx, method, req)
			if !opensSession(req) {
				l.Reserve()
			}
			return res, err
		}
	}
}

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
