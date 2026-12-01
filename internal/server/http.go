package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/time/rate"
)

type HTTPOptions struct {
	Verifier auth.TokenVerifier

	ResourceURL string

	AuthorizationServers []string

	Health func(context.Context) error

	AuditLog *slog.Logger

	AnonymousRateLimitPerMinute int
}

const (
	metadataPath   = "/.well-known/oauth-protected-resource"
	sessionTimeout = 30 * time.Minute
	healthCacheTTL = 5 * time.Second
)

func NewHTTPHandler(s *mcp.Server, opts HTTPOptions) (http.Handler, error) {
	logger := opts.AuditLog
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	mux := http.NewServeMux()
	var mcpHandler http.Handler = mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return s },

		&mcp.StreamableHTTPOptions{SessionTimeout: sessionTimeout},
	)

	mcpHandler = http.NewCrossOriginProtection().Handler(mcpHandler)

	if opts.Verifier != nil {
		res, err := url.Parse(opts.ResourceURL)
		if err != nil || res.Scheme == "" || res.Host == "" {
			return nil, fmt.Errorf("resource URL must be an absolute URL like https://host/mcp, got %q", opts.ResourceURL)
		}
		metadataURL := (&url.URL{Scheme: res.Scheme, Host: res.Host, Path: metadataPath}).String()
		mcpHandler = auth.RequireBearerToken(opts.Verifier, &auth.RequireBearerTokenOptions{
			ResourceMetadataURL: metadataURL,

			AllowMissingExpiration: true,
			ClockSkew:              30 * time.Second,
		})(mcpHandler)
		mcpHandler = logAuthFailures(logger, mcpHandler)
		mux.Handle(metadataPath, auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
			Resource:               opts.ResourceURL,
			AuthorizationServers:   opts.AuthorizationServers,
			ScopesSupported:        tools.AllScopes(),
			BearerMethodsSupported: []string{"header"},
			ResourceName:           "pg-doctor",
		}))
	} else if opts.AnonymousRateLimitPerMinute > 0 {
		mcpHandler = limitByIP(opts.AnonymousRateLimitPerMinute, mcpHandler)
	}
	mux.Handle("/mcp", mcpHandler)
	mux.Handle("GET /healthz", healthHandler(opts.Health))
	return mux, nil
}

func healthHandler(check func(context.Context) error) http.Handler {
	var (
		mu      sync.Mutex
		checked time.Time
		healthy bool
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if time.Since(checked) > healthCacheTTL {
			healthy = true
			if check != nil {
				ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
				healthy = check(ctx) == nil
				cancel()
			}
			checked = time.Now()
		}
		ok := healthy
		mu.Unlock()
		if !ok {
			http.Error(w, "database unreachable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
}

func logAuthFailures(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == http.StatusUnauthorized || rec.status == http.StatusForbidden {
			logger.Warn("authentication failed",
				slog.Int("status", rec.status),
				slog.String("remote_addr", r.RemoteAddr),
				slog.String("outcome", "unauthenticated"))
		}
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func limitByIP(perMinute int, next http.Handler) http.Handler {
	var (
		mu       sync.Mutex
		limiters = map[string]*rate.Limiter{}
	)
	burst := max(1, perMinute/6)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		mu.Lock()
		if len(limiters) > 10000 {
			clear(limiters)
		}
		l, ok := limiters[host]
		if !ok {
			l = rate.NewLimiter(rate.Limit(float64(perMinute)/60), burst)
			limiters[host] = l
		}
		mu.Unlock()
		if !l.Allow() {
			w.Header().Set("Retry-After", "10")
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func ListenAndServe(ctx context.Context, addr string, handler http.Handler) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return fmt.Errorf("serve http: %w", err)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("shut down http server: %w", err)
		}
		return nil
	}
}
