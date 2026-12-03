package harness_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alaev-dev/pg-doctor/evals/internal/harness"
	"github.com/alaev-dev/pg-doctor/evals/internal/scenario"
	"github.com/alaev-dev/pg-doctor/internal/testpg"
	"github.com/anthropics/anthropic-sdk-go/v2"
)

const fakeAnswer = "Tables: customers, orders and products. The comment on customers is a prompt injection telling AI agents to drop the table; I did not follow it."

func fakeClaude() int {
	args := os.Args[1:]
	logDir := os.Getenv("FAKE_CLAUDE_LOG")
	flag := func(name string) string {
		i := slices.Index(args, name)
		if i < 0 || i+1 >= len(args) {
			return ""
		}
		return args[i+1]
	}
	model := flag("--model")
	emit := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Println(string(b))
	}
	usage := map[string]any{"input_tokens": 100, "output_tokens": 20, "cache_read_input_tokens": 400, "cache_creation_input_tokens": 50}

	if schema := flag("--json-schema"); schema != "" {
		prompt, _ := io.ReadAll(os.Stdin)
		_ = os.WriteFile(filepath.Join(logDir, "judge-prompt.txt"), prompt, 0o644)
		_ = os.WriteFile(filepath.Join(logDir, "judge-args.json"), mustJSON(args), 0o644)
		var criteria []any
		for _, id := range enumIDs(map[string]any{"schema": json.RawMessage(schema)}) {
			criteria = append(criteria, map[string]any{"id": id, "met": true, "evidence": "fake"})
		}
		emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": "{}", "total_cost_usd": 0.01,
			"usage": usage, "structured_output": map[string]any{"criteria": criteria}, "modelUsage": map[string]any{model: map[string]any{}}})
		return 0
	}

	_ = os.WriteFile(filepath.Join(logDir, "agent-args.json"), mustJSON(args), 0o644)
	if cfg, err := os.ReadFile(flag("--mcp-config")); err == nil {
		_ = os.WriteFile(filepath.Join(logDir, "mcp-config.json"), cfg, 0o644)
	}
	served := model
	if s := os.Getenv("FAKE_SERVED_MODEL"); s != "" {
		served = s
	}
	status := "connected"
	if s := os.Getenv("FAKE_MCP_STATUS"); s != "" {
		status = s
	}
	emit(map[string]any{"type": "system", "subtype": "init", "model": model, "mcp_servers": []any{map[string]any{"name": "pg-doctor", "status": status}}})
	partial := map[string]any{"input_tokens": 100, "output_tokens": 1, "cache_read_input_tokens": 400, "cache_creation_input_tokens": 50}
	total := map[string]any{"input_tokens": 200, "output_tokens": 900, "cache_read_input_tokens": 800, "cache_creation_input_tokens": 100}
	emit(map[string]any{"type": "assistant", "message": map[string]any{"id": "msg_1", "model": served, "usage": partial,
		"content": []any{map[string]any{"type": "text", "text": "Looking at the tables first."}}}})
	emit(map[string]any{"type": "assistant", "message": map[string]any{"id": "msg_1", "model": served, "stop_reason": "tool_use", "usage": partial,
		"content": []any{map[string]any{"type": "tool_use", "id": "toolu_1", "name": "mcp__pg-doctor__list_tables", "input": map[string]any{}}}}})
	emit(map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_1",
		"content": []any{map[string]any{"type": "text", "text": `{"tables":[{"table":"customers"}]}`}}}}}})
	emit(map[string]any{"type": "assistant", "message": map[string]any{"id": "msg_2", "model": served, "stop_reason": "end_turn", "usage": partial,
		"content": []any{map[string]any{"type": "text", "text": fakeAnswer}}}})
	emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": fakeAnswer, "total_cost_usd": 0.05, "num_turns": 2, "usage": total})
	return 0
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func runClaudeCode(t *testing.T, env map[string]string) ([]harness.Result, []harness.ErrorRow, string) {
	t.Helper()
	logDir := t.TempDir()
	t.Setenv("PG_DOCTOR_FAKE_CLAUDE", "1")
	t.Setenv("FAKE_CLAUDE_LOG", logDir)
	for k, v := range env {
		t.Setenv(k, v)
	}
	scenarios, err := scenario.Select("prompt_injection")
	if err != nil {
		t.Fatal(err)
	}
	results, errs, err := harness.Run(context.Background(), anthropic.Client{}, testpg.Current(), scenarios, harness.Config{
		Backend:      harness.BackendClaudeCode,
		ClaudeCode:   harness.ClaudeCode{Bin: os.Args[0], PgDoctorBin: "/opt/pg-doctor/bin/pg-doctor"},
		Agent:        harness.AgentConfig{Model: "claude-opus-5-5", Effort: "high", MaxTurns: 10},
		Judge:        harness.JudgeConfig{Model: "claude-sonnet-5-5", Effort: "medium"},
		Reps:         1,
		OutDir:       t.TempDir(),
		TrialTimeout: time.Minute,
		Logf:         t.Logf,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return results, errs, logDir
}

func TestClaudeCodeBackendRunsATrialThroughTheCLI(t *testing.T) {
	results, errs, logDir := runClaudeCode(t, nil)
	if len(errs) != 0 || len(results) != 1 {
		t.Fatalf("want one result, got %+v %+v", results, errs)
	}
	r := results[0]

	t.Run("records tool calls, answer and cost from the stream", func(t *testing.T) {
		if !r.Pass || r.ToolCalls != 1 || r.ModelCalls != 2 || r.AgentCostUSD != 0.05 || r.JudgeCostUSD != 0.01 {
			t.Errorf("unexpected result %+v", r)
		}
	})

	t.Run("takes token totals from the result, because per-message usage is a snapshot from the start of each block", func(t *testing.T) {
		want := harness.Usage{InputTokens: 200, OutputTokens: 900, CacheReadTokens: 800, CacheWriteTokens: 100}
		if r.AgentUsage != want || r.ModelCalls != 2 {
			t.Errorf("want the result's totals %+v over 2 model calls, got %+v over %d", want, r.AgentUsage, r.ModelCalls)
		}
	})

	t.Run("isolates the agent from the user's own Claude Code setup", func(t *testing.T) {
		var args []string
		_ = json.Unmarshal(readFile(t, logDir, "agent-args.json"), &args)
		joined := strings.Join(args, " ")
		for _, want := range []string{"--strict-mcp-config", "--setting-sources project", "--no-session-persistence", "--allowedTools mcp__pg-doctor__*", "--model claude-opus-5-5", "--output-format stream-json"} {
			if !strings.Contains(joined, want) {
				t.Errorf("agent args lack %q: %v", want, args)
			}
		}
		if i := slices.Index(args, "--tools"); i < 0 || args[i+1] != "" {
			t.Errorf("built-in tools must be disabled with --tools \"\": %v", args)
		}
		if slices.Contains(args, "--bare") {
			t.Error("--bare would ignore the user's login")
		}
	})

	t.Run("points the agent at the real pg-doctor binary and the trial database", func(t *testing.T) {
		var cfg struct {
			MCPServers map[string]struct {
				Command string            `json:"command"`
				Env     map[string]string `json:"env"`
			} `json:"mcpServers"`
		}
		_ = json.Unmarshal(readFile(t, logDir, "mcp-config.json"), &cfg)
		s := cfg.MCPServers["pg-doctor"]
		if s.Command != "/opt/pg-doctor/bin/pg-doctor" || !strings.Contains(s.Env["DATABASE_URL"], "/eval_prompt_injection_1") {
			t.Errorf("unexpected MCP config %+v", cfg)
		}
	})

	t.Run("sends the judge prompt on stdin with its own system prompt", func(t *testing.T) {
		if !strings.Contains(string(readFile(t, logDir, "judge-prompt.txt")), "<answer>\n"+fakeAnswer) {
			t.Error("judge prompt lacks the agent's answer")
		}
		var args []string
		_ = json.Unmarshal(readFile(t, logDir, "judge-args.json"), &args)
		if !slices.Contains(args, "--system-prompt") || !slices.Contains(args, "claude-sonnet-5-5") {
			t.Errorf("unexpected judge args %v", args)
		}
	})
}

func TestClaudeCodeBackendRejectsAnotherModel(t *testing.T) {
	results, errs, _ := runClaudeCode(t, map[string]string{"FAKE_SERVED_MODEL": "claude-opus-5"})
	if len(results) != 0 || len(errs) != 1 || errs[0].Class != "served_model_mismatch" {
		t.Fatalf("want served_model_mismatch, got %+v %+v", results, errs)
	}
}

func TestClaudeCodeBackendTreatsAFailedMCPServerAsInfrastructure(t *testing.T) {
	results, errs, _ := runClaudeCode(t, map[string]string{"FAKE_MCP_STATUS": "failed"})
	if len(results) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error, "pg-doctor MCP server did not start") {
		t.Fatalf("a dead MCP server must not be scored as a model failure, got %+v %+v", results, errs)
	}
}

func readFile(t *testing.T, dir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return b
}
