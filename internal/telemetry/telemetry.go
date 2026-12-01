// Package telemetry wires OpenTelemetry tracing for pg-doctor: one span per
// MCP request and one child span per SQL statement a tool runs.
//
// Tracing is off unless the standard OTEL_EXPORTER_OTLP_ENDPOINT (or
// OTEL_EXPORTER_OTLP_TRACES_ENDPOINT) variable is set; the exporter reads the
// rest of its configuration (headers, protocol details) from the standard
// OTEL_* variables as well.
package telemetry

import (
	"context"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const instrumentation = "github.com/alaev-dev/pg-doctor"

// Tracer returns the tracer pg-doctor uses. It follows whatever provider is
// installed globally, so tests can swap in a recorder.
func Tracer() trace.Tracer { return otel.Tracer(instrumentation) }

// Enabled reports whether the environment asks for traces to be exported.
func Enabled() bool {
	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
}

// Setup installs an OTLP/HTTP tracer provider when Enabled, and the W3C trace
// context propagator in any case. The returned function flushes and stops
// the exporter; call it on shutdown.
func Setup(ctx context.Context, version string) (shutdown func(context.Context) error, err error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	if !Enabled() {
		return func(context.Context) error { return nil }, nil
	}

	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("create OTLP trace exporter: %w", err)
	}
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(
		attribute.String("service.name", "pg-doctor"),
		attribute.String("service.version", version),
	))
	if err != nil {
		return nil, fmt.Errorf("build trace resource: %w", err)
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(res))
	otel.SetTracerProvider(provider)
	return provider.Shutdown, nil
}

// QueryTracer is a pgx.QueryTracer that records each SQL statement as a span.
// pg-doctor only runs its own fixed SQL, so the statement text is safe to
// attach: it never contains values from the caller or from user tables.
type QueryTracer struct{}

var _ pgx.QueryTracer = QueryTracer{}

// TraceQueryStart starts a client span for one statement.
func (QueryTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	cfg := conn.Config()
	ctx, _ = Tracer().Start(ctx, "postgresql",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("db.system.name", "postgresql"),
			attribute.String("db.namespace", cfg.Database),
			attribute.String("db.query.text", data.SQL),
			attribute.String("server.address", cfg.Host),
			attribute.Int("server.port", int(cfg.Port)),
		))
	return ctx
}

// TraceQueryEnd ends the span and records a failed statement as an error.
func (QueryTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	span := trace.SpanFromContext(ctx)
	if data.Err != nil {
		span.RecordError(data.Err)
		span.SetStatus(codes.Error, data.Err.Error())
	}
	span.End()
}
