package main

import (
	"runtime/debug"
	"strings"
	"testing"
)

func TestRequireHTTPS(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://pg-doctor.example.com/mcp": true,
		"http://localhost:8080/mcp":         true,
		"http://127.0.0.1:8080/mcp":         true,
		"http://[::1]:8080/mcp":             true,
		"http://pg-doctor.example.com/mcp":  false,
		"http://10.0.0.5/mcp":               false,
		"pg-doctor.example.com/mcp":         false,
	} {
		if err := requireHTTPS("-resource-url", raw); (err == nil) != ok {
			t.Errorf("requireHTTPS(%q) = %v, want ok=%v", raw, err, ok)
		}
	}
}

func TestBuildVerifierRefusesUnsafeSetups(t *testing.T) {
	cases := map[string]struct {
		cfg  config
		want string
	}{
		"no auth at all": {
			cfg:  config{},
			want: "needs -tokens-file or -introspection-url",
		},
		"introspection without audience": {
			cfg:  config{introspectionURL: "https://auth.example.com/introspect", resourceURL: "https://pg.example.com/mcp"},
			want: "-audience is required",
		},
		"introspection over http": {
			cfg:  config{introspectionURL: "http://auth.example.com/introspect", resourceURL: "https://pg.example.com/mcp", audience: "pg-doctor"},
			want: "must use https",
		},
		"public resource over http": {
			cfg:  config{tokensFile: "tokens.json", resourceURL: "http://pg.example.com/mcp"},
			want: "must use https",
		},
		"two verifiers": {
			cfg:  config{tokensFile: "tokens.json", introspectionURL: "https://auth.example.com/introspect", resourceURL: "https://pg.example.com/mcp"},
			want: "not both",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := buildVerifier(c.cfg, nil)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("want an error containing %q, got %v", c.want, err)
			}
		})
	}
}

func TestBuildVerifierAllowsExplicitlyUnauthenticatedHTTP(t *testing.T) {
	v, err := buildVerifier(config{allowNoAuth: true}, nil)
	if err != nil || v != nil {
		t.Errorf("want no verifier and no error, got %v, %v", v, err)
	}
}

func TestTokenRejectsNegativeTTL(t *testing.T) {
	if err := runToken([]string{"-name", "ci", "-ttl", "-1h"}); err == nil {
		t.Error("a negative ttl must be rejected, not turned into a token that never expires")
	}
}

func TestResolveVersion(t *testing.T) {
	module := func(v string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Path: "github.com/alaev-dev/pg-doctor", Version: v}}
	}
	cases := map[string]struct {
		linked string
		info   *debug.BuildInfo
		want   string
	}{
		"release builds report the version linked in by goreleaser or docker": {linked: "0.2.0", info: module("(devel)"), want: "0.2.0"},
		"go install reports the module version without the v prefix":          {info: module("v0.2.0"), want: "0.2.0"},
		"a source build without a module version reports dev":                 {info: module("(devel)"), want: "dev"},
		"a binary without build info reports dev":                             {want: "dev"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got := resolveVersion(c.linked, c.info); got != c.want {
				t.Errorf("resolveVersion = %q, want %q", got, c.want)
			}
		})
	}
}
