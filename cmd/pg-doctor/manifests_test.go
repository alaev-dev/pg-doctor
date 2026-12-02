package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseManifestsNameTheSameVersion(t *testing.T) {
	var server struct {
		Version  string `json:"version"`
		Packages []struct {
			Identifier string `json:"identifier"`
		} `json:"packages"`
	}
	var plugin struct {
		Version string `json:"version"`
	}
	var marketplace struct {
		Plugins []struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"plugins"`
	}
	readJSON(t, "server.json", &server)
	readJSON(t, "plugin/.claude-plugin/plugin.json", &plugin)
	readJSON(t, ".claude-plugin/marketplace.json", &marketplace)

	want := server.Version
	if want == "" || strings.HasPrefix(want, "v") {
		t.Fatalf("server.json version must be a bare semver, got %q", want)
	}
	if len(server.Packages) != 1 || !strings.HasSuffix(server.Packages[0].Identifier, ":"+want) {
		t.Errorf("server.json must point at the image tagged %s, got %+v", want, server.Packages)
	}
	if plugin.Version != want {
		t.Errorf("plugin.json says %q, server.json %q", plugin.Version, want)
	}
	for _, p := range marketplace.Plugins {
		if p.Name == "pg-doctor" && p.Version != want {
			t.Errorf("marketplace.json says %q, server.json %q", p.Version, want)
		}
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
}
