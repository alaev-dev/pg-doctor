package oauth_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/oauth"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// fakeAuthServer answers RFC 7662 introspection requests from a fixed table
// and counts how often it was asked.
func fakeAuthServer(t *testing.T, answers map[string]map[string]any) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if id, secret, ok := r.BasicAuth(); !ok || id != "pg-doctor" || secret != "s3cret" {
			http.Error(w, "client authentication failed", http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil || r.PostForm.Get("token_type_hint") != "access_token" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		answer, ok := answers[r.PostForm.Get("token")]
		if !ok {
			answer = map[string]any{"active": false}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestIntrospection(t *testing.T) {
	exp := time.Now().Add(time.Hour).Unix()
	srv, calls := fakeAuthServer(t, map[string]map[string]any{
		"good":       {"active": true, "scope": "pgdoctor:activity pgdoctor:queries", "sub": "ci-bot", "exp": exp, "aud": []string{"pg-doctor"}},
		"service":    {"active": true, "scope": "pgdoctor:read", "client_id": "nightly-evals", "exp": exp, "aud": "pg-doctor"},
		"other-aud":  {"active": true, "scope": "pgdoctor:read", "sub": "x", "exp": exp, "aud": "billing-api"},
		"bad-answer": {"active": "maybe"},
		"anonymous":  {"active": true, "scope": "pgdoctor:read", "exp": exp, "aud": "pg-doctor"},
	})
	verify := oauth.Introspection(oauth.IntrospectionConfig{
		URL: srv.URL, ClientID: "pg-doctor", ClientSecret: "s3cret", Audience: "pg-doctor",
	})
	ctx := context.Background()

	t.Run("accepts an active token and reads its scopes", func(t *testing.T) {
		info, err := verify(ctx, "good", nil)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		if info.UserID != "ci-bot" || !slices.Equal(info.Scopes, []string{"pgdoctor:activity", "pgdoctor:queries"}) || info.Expiration.Unix() != exp {
			t.Errorf("unexpected token info: %+v", info)
		}
	})

	t.Run("uses client_id when there is no subject", func(t *testing.T) {
		info, err := verify(ctx, "service", nil)
		if err != nil || info.UserID != "nightly-evals" {
			t.Fatalf("want subject nightly-evals, got %+v, %v", info, err)
		}
	})

	t.Run("caches answers so agents do not hammer the authorization server", func(t *testing.T) {
		before := calls.Load()
		for range 5 {
			if _, err := verify(ctx, "good", nil); err != nil {
				t.Fatalf("verify: %v", err)
			}
		}
		if calls.Load() != before {
			t.Errorf("want cached answers, authorization server was asked %d more times", calls.Load()-before)
		}
	})

	t.Run("rejects inactive and unknown tokens as invalid", func(t *testing.T) {
		_, err := verify(ctx, "revoked", nil)
		if !errors.Is(err, auth.ErrInvalidToken) {
			t.Errorf("want ErrInvalidToken, got %v", err)
		}
	})

	t.Run("rejects a token issued for another service", func(t *testing.T) {
		_, err := verify(ctx, "other-aud", nil)
		if !errors.Is(err, auth.ErrInvalidToken) {
			t.Errorf("want ErrInvalidToken for a foreign audience, got %v", err)
		}
	})

	t.Run("caches rejections so garbage tokens do not reach the authorization server", func(t *testing.T) {
		before := calls.Load()
		for range 5 {
			if _, err := verify(ctx, "garbage", nil); !errors.Is(err, auth.ErrInvalidToken) {
				t.Fatalf("want ErrInvalidToken, got %v", err)
			}
		}
		if got := calls.Load() - before; got != 1 {
			t.Errorf("want one introspection request for a repeated bad token, got %d", got)
		}
	})

	t.Run("rejects a token without a subject", func(t *testing.T) {
		if _, err := verify(ctx, "anonymous", nil); !errors.Is(err, auth.ErrInvalidToken) {
			t.Errorf("want ErrInvalidToken for a token without sub or client_id, got %v", err)
		}
	})

	t.Run("hides authorization server details from the caller", func(t *testing.T) {
		_, err := verify(ctx, "bad-answer", nil)
		if err == nil || errors.Is(err, auth.ErrInvalidToken) {
			t.Errorf("want a non-token error, got %v", err)
		}
		if strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), "decode") {
			t.Errorf("error leaks server details to an unauthenticated caller: %v", err)
		}
		wrongClient := oauth.Introspection(oauth.IntrospectionConfig{URL: srv.URL, ClientID: "pg-doctor", ClientSecret: "wrong"})
		_, err = wrongClient(ctx, "good", nil)
		if err == nil || errors.Is(err, auth.ErrInvalidToken) {
			t.Errorf("want a non-token error for bad client credentials, got %v", err)
		}
	})
}

func TestStaticTokens(t *testing.T) {
	expires := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	token, entry, err := oauth.NewToken("ci-bot", []string{"pgdoctor:activity"}, &expires)
	if err != nil {
		t.Fatalf("new token: %v", err)
	}
	if !strings.HasPrefix(token, "pgd_") || strings.Contains(entry.SHA256, token) {
		t.Fatalf("token must be prefixed and the entry must hold only its hash: %q %+v", token, entry)
	}

	path := writeTokensFile(t, []oauth.StaticToken{entry})
	entries, err := oauth.LoadStaticTokens(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	verify := oauth.StaticVerifier(entries)

	info, err := verify(context.Background(), token, nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if info.UserID != "ci-bot" || !info.Expiration.Equal(expires) || !slices.Equal(info.Scopes, []string{"pgdoctor:activity"}) {
		t.Errorf("unexpected token info: %+v", info)
	}
	if _, err := verify(context.Background(), token+"x", nil); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("want ErrInvalidToken for a wrong token, got %v", err)
	}
}

func TestLoadStaticTokensRejectsBadFiles(t *testing.T) {
	_, good, _ := oauth.NewToken("a", []string{"pgdoctor:read"}, nil)
	cases := map[string][]oauth.StaticToken{
		"unknown scope": {{Name: "a", SHA256: good.SHA256, Scopes: []string{"pgdoctor:write"}}},
		"no scopes":     {{Name: "a", SHA256: good.SHA256}},
		"short hash":    {{Name: "a", SHA256: "abc", Scopes: []string{"pgdoctor:read"}}},
		"no name":       {{SHA256: good.SHA256, Scopes: []string{"pgdoctor:read"}}},
		"duplicate":     {good, {Name: "b", SHA256: good.SHA256, Scopes: []string{"pgdoctor:read"}}},
		"same name":     {good, {Name: "a", SHA256: strings.Repeat("0", 64), Scopes: []string{"pgdoctor:read"}}},
		"zero expiry":   {{Name: "a", SHA256: good.SHA256, Scopes: []string{"pgdoctor:read"}, Expires: &time.Time{}}},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := oauth.LoadStaticTokens(writeTokensFile(t, entries)); err == nil {
				t.Error("want an error")
			}
		})
	}
}

func writeTokensFile(t *testing.T, entries []oauth.StaticToken) string {
	t.Helper()
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}
