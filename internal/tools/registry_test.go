package tools_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/alaev-dev/pg-doctor/internal/tools"
)

// TestEveryToolIsReadOnlyAndDescribed guards the contract from CLAUDE.md for
// every tool, including ones added later: advertised as read-only, typed
// output, a description long enough to carry the caveats, and an OAuth scope
// so remote mode can decide who may call it.
func TestEveryToolIsReadOnlyAndDescribed(t *testing.T) {
	session := readOnlySession(t)
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(list.Tools) != len(tools.AllToolNames()) {
		t.Fatalf("%d tools registered, %d have a scope: every tool needs exactly one", len(list.Tools), len(tools.AllToolNames()))
	}
	for _, tool := range list.Tools {
		t.Run(tool.Name, func(t *testing.T) {
			a := tool.Annotations
			if a == nil || !a.ReadOnlyHint {
				t.Error("must carry readOnlyHint")
			}
			if a != nil && (a.OpenWorldHint == nil || *a.OpenWorldHint) {
				t.Error("must declare openWorldHint=false: it only talks to one database")
			}
			if tool.OutputSchema == nil {
				t.Error("must declare an output schema so clients get structured results")
			}
			if tools.ScopeFor(tool.Name) == "" {
				t.Error("must belong to an OAuth scope in scopes.go")
			}
			if name, ok := sqlLikeInput(tool.InputSchema); ok {
				t.Errorf("input %q looks like it accepts SQL: pg-doctor never runs SQL from the caller", name)
			}
			if len(tool.Description) < 150 {
				t.Errorf("description is %d characters; it must explain the caveats of the data", len(tool.Description))
			}
		})
	}
}

// sqlLikeInput finds input properties whose name suggests free-form SQL. A
// tool that refers to a statement does it by id (explain_statement's
// "queryid"), never by text.
func sqlLikeInput(schema any) (string, bool) {
	raw, err := json.Marshal(schema)
	if err != nil {
		return "", false
	}
	var s struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	for name := range s.Properties {
		n := strings.ToLower(name)
		if n == "queryid" {
			continue
		}
		if slices.ContainsFunc([]string{"sql", "query", "statement", "command", "expression", "where"}, func(w string) bool {
			return strings.Contains(n, w)
		}) {
			return name, true
		}
	}
	return "", false
}
