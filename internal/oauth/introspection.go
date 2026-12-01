package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"golang.org/x/sync/singleflight"
)

// IntrospectionConfig points pg-doctor at an authorization server's RFC 7662
// introspection endpoint.
type IntrospectionConfig struct {
	URL          string
	ClientID     string
	ClientSecret string
	// Audience must appear in the token's aud claim, so a token the same
	// authorization server issued for another service is rejected.
	Audience string
	// CacheTTL bounds how long an answer about a valid token is reused.
	// Agents make hundreds of calls a minute; asking the authorization server
	// every time would make it the bottleneck. Default 30s. A revoked token
	// stays usable for at most this long.
	CacheTTL time.Duration
	// NegativeTTL is how long a rejected token stays rejected without asking
	// again, so a flood of garbage tokens does not reach the authorization
	// server. Default 10s.
	NegativeTTL time.Duration
	// MaxInFlight caps concurrent introspection requests. Default 16.
	MaxInFlight int
	HTTPClient  *http.Client
	// Logger receives details of failures that are not the client's fault.
	// Clients only see a generic message. Nil discards them.
	Logger *slog.Logger
}

// errUnavailable is what a client sees when the authorization server cannot
// answer. Details go to the log, never to the unauthenticated caller.
var errUnavailable = errors.New("token verification is temporarily unavailable")

// introspectionResponse is the subset of RFC 7662 section 2.2 pg-doctor reads.
type introspectionResponse struct {
	Active   bool     `json:"active"`
	Scope    string   `json:"scope"`
	Exp      int64    `json:"exp"`
	Sub      string   `json:"sub"`
	ClientID string   `json:"client_id"`
	Aud      audience `json:"aud"`
}

// audience accepts aud as a string or an array of strings.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return fmt.Errorf("aud must be a string or an array of strings: %w", err)
	}
	*a = many
	return nil
}

type cacheEntry struct {
	info  *auth.TokenInfo // nil for a rejected token
	err   error
	until time.Time
}

// Introspection returns a verifier that asks the authorization server about
// each token and caches the answer.
func Introspection(cfg IntrospectionConfig) auth.TokenVerifier {
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = 30 * time.Second
	}
	if cfg.NegativeTTL <= 0 {
		cfg.NegativeTTL = 10 * time.Second
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = 16
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{
			Timeout: 5 * time.Second,
			// The token is in the request body; never resend it elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	v := &introspector{cfg: cfg, logger: logger, cache: map[string]cacheEntry{}, slots: make(chan struct{}, cfg.MaxInFlight)}
	return v.verify
}

type introspector struct {
	cfg    IntrospectionConfig
	logger *slog.Logger
	group  singleflight.Group // one request per token, however many callers wait
	slots  chan struct{}      // caps concurrent requests to the authorization server

	mu    sync.Mutex
	cache map[string]cacheEntry // keyed by token hash, never the token
}

func (v *introspector) verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	key := hashToken(token)
	if e, ok := v.cached(key); ok {
		return e.info, e.err
	}
	res, err, _ := v.group.Do(key, func() (any, error) {
		if e, ok := v.cached(key); ok {
			return e, nil
		}
		select {
		case v.slots <- struct{}{}:
			defer func() { <-v.slots }()
		default:
			v.logger.Warn("token introspection rejected: too many requests in flight", "max_in_flight", v.cfg.MaxInFlight)
			return nil, errUnavailable
		}
		info, err := introspect(ctx, v.cfg, token)
		now := time.Now()
		switch {
		case err == nil:
			until := now.Add(v.cfg.CacheTTL)
			if !info.Expiration.IsZero() && info.Expiration.Before(until) {
				until = info.Expiration
			}
			return v.store(key, cacheEntry{info: info, until: until}), nil
		case errors.Is(err, auth.ErrInvalidToken):
			return v.store(key, cacheEntry{err: err, until: now.Add(v.cfg.NegativeTTL)}), nil
		default:
			v.logger.Error("token introspection failed", "error", err)
			return nil, errUnavailable
		}
	})
	if err != nil {
		return nil, err
	}
	e := res.(cacheEntry)
	return e.info, e.err
}

func (v *introspector) cached(key string) (cacheEntry, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.cache[key]
	if !ok || time.Now().After(e.until) {
		return cacheEntry{}, false
	}
	return e, true
}

func (v *introspector) store(key string, e cacheEntry) cacheEntry {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.cache) >= 10000 {
		now := time.Now()
		for k, old := range v.cache {
			if now.After(old.until) {
				delete(v.cache, k)
			}
		}
		if len(v.cache) >= 10000 { // still full of live entries: drop them all
			clear(v.cache)
		}
	}
	v.cache[key] = e
	return e
}

func introspect(ctx context.Context, cfg IntrospectionConfig, token string) (*auth.TokenInfo, error) {
	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build introspection request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if cfg.ClientID != "" {
		req.SetBasicAuth(url.QueryEscape(cfg.ClientID), url.QueryEscape(cfg.ClientSecret))
	}
	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call introspection endpoint: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("introspection endpoint returned %s", resp.Status)
	}
	var ir introspectionResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&ir); err != nil {
		return nil, fmt.Errorf("decode introspection response: %w", err)
	}
	if !ir.Active {
		return nil, fmt.Errorf("%w: token is not active", auth.ErrInvalidToken)
	}
	if cfg.Audience != "" && !slices.Contains(ir.Aud, cfg.Audience) {
		return nil, fmt.Errorf("%w: token is not issued for this resource", auth.ErrInvalidToken)
	}
	subject := ir.Sub
	if subject == "" {
		subject = ir.ClientID
	}
	// The subject binds MCP sessions and rate limits to a caller; without one
	// every such token would share both.
	if subject == "" {
		return nil, fmt.Errorf("%w: token has neither sub nor client_id", auth.ErrInvalidToken)
	}
	info := &auth.TokenInfo{UserID: subject, Scopes: strings.Fields(ir.Scope)}
	if ir.Exp > 0 {
		info.Expiration = time.Unix(ir.Exp, 0)
	}
	return info, nil
}
