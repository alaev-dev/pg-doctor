package tools_test

import (
	"context"
	"testing"
)

// TestEveryToolIsReadOnlyAndDescribed guards the contract from CLAUDE.md for
// every tool, including ones added later: advertised as read-only, typed
// output, and a description long enough to carry the caveats.
func TestEveryToolIsReadOnlyAndDescribed(t *testing.T) {
	session := readOnlySession(t)
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(list.Tools) == 0 {
		t.Fatal("no tools registered")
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
			if len(tool.Description) < 150 {
				t.Errorf("description is %d characters; it must explain the caveats of the data", len(tool.Description))
			}
		})
	}
}
