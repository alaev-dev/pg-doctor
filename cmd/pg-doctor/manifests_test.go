package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/alaev-dev/pg-doctor/internal/tools"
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

func TestPluginSubagentMayCallEveryTool(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "plugin", "agents", "pg-doctor.md"))
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`(?m)^tools: (.*)$`).FindSubmatch(raw)
	if line == nil {
		t.Fatal("the subagent must list its tools in the frontmatter")
	}
	allowed := strings.Split(string(line[1]), ", ")
	for _, name := range tools.AllToolNames() {
		for _, prefix := range []string{"mcp__plugin_pg-doctor_pg-doctor__", "mcp__pg-doctor__"} {
			if !slices.Contains(allowed, prefix+name) {
				t.Errorf("the subagent cannot call %s%s", prefix, name)
			}
		}
	}
	if len(allowed) != 2*len(tools.AllToolNames()) {
		t.Errorf("the subagent may use only pg-doctor's tools, got %v", allowed)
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
