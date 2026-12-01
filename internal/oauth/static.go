// Package oauth verifies bearer tokens for pg-doctor's remote mode.
//
// Two verifiers are provided. StaticVerifier checks tokens against a file of
// SHA-256 hashes, for small setups without an identity provider. Introspection
// asks an OAuth 2.0 authorization server (RFC 7662), so any provider that
// supports token introspection (Keycloak, Ory Hydra, Auth0, Okta...) can
// issue tokens for pg-doctor without code changes.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/alaev-dev/pg-doctor/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// tokenPrefix makes pg-doctor tokens recognizable to secret scanners.
const tokenPrefix = "pgd_"

// StaticToken is one entry of the tokens file. Only the hash of the token is
// stored, so the file itself is not a secret.
type StaticToken struct {
	Name    string     `json:"name"`
	SHA256  string     `json:"sha256"`
	Scopes  []string   `json:"scopes"`
	Expires *time.Time `json:"expires,omitempty"`
}

// NewToken returns a random token and the file entry that grants it.
func NewToken(name string, scopes []string, expires *time.Time) (token string, entry StaticToken, err error) {
	if name == "" {
		return "", StaticToken{}, errors.New("token name must not be empty")
	}
	if err := validateScopes(scopes); err != nil {
		return "", StaticToken{}, err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", StaticToken{}, fmt.Errorf("generate token: %w", err)
	}
	token = tokenPrefix + base64.RawURLEncoding.EncodeToString(buf)
	return token, StaticToken{Name: name, SHA256: hashToken(token), Scopes: scopes, Expires: expires}, nil
}

// LoadStaticTokens reads and validates a tokens file: a JSON array of
// StaticToken.
func LoadStaticTokens(path string) ([]StaticToken, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read tokens file: %w", err)
	}
	var entries []StaticToken
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("parse tokens file %s: %w", path, err)
	}
	seen := map[string]bool{}
	names := map[string]bool{}
	for i, e := range entries {
		if e.Name == "" {
			return nil, fmt.Errorf("tokens file entry %d: name is empty", i)
		}
		// The name is the caller's identity: it binds MCP sessions, the rate
		// limit and the audit log, so two tokens must not share it.
		if names[e.Name] {
			return nil, fmt.Errorf("tokens file entry %q: duplicate name", e.Name)
		}
		names[e.Name] = true
		if e.Expires != nil && e.Expires.IsZero() {
			return nil, fmt.Errorf("tokens file entry %q: expires is the zero time; omit it for a token that does not expire", e.Name)
		}
		if b, err := hex.DecodeString(e.SHA256); err != nil || len(b) != sha256.Size {
			return nil, fmt.Errorf("tokens file entry %q: sha256 must be 64 hex characters", e.Name)
		}
		if err := validateScopes(e.Scopes); err != nil {
			return nil, fmt.Errorf("tokens file entry %q: %w", e.Name, err)
		}
		if seen[e.SHA256] {
			return nil, fmt.Errorf("tokens file entry %q: duplicate token hash", e.Name)
		}
		seen[e.SHA256] = true
	}
	return entries, nil
}

// StaticVerifier accepts tokens whose SHA-256 hash is in entries.
func StaticVerifier(entries []StaticToken) auth.TokenVerifier {
	return func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		got := hashToken(token)
		for _, e := range entries {
			if subtle.ConstantTimeCompare([]byte(got), []byte(e.SHA256)) != 1 {
				continue
			}
			info := &auth.TokenInfo{UserID: e.Name, Scopes: e.Scopes}
			if e.Expires != nil {
				info.Expiration = *e.Expires
			}
			return info, nil
		}
		return nil, fmt.Errorf("%w: unknown token", auth.ErrInvalidToken)
	}
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func validateScopes(scopes []string) error {
	if len(scopes) == 0 {
		return errors.New("at least one scope is required")
	}
	for _, s := range scopes {
		if !slices.Contains(tools.AllScopes(), s) {
			return fmt.Errorf("unknown scope %q; known scopes: %v", s, tools.AllScopes())
		}
	}
	return nil
}
