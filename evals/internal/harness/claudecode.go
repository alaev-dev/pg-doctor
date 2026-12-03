package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/alaev-dev/pg-doctor/evals/internal/scenario"
)

const mcpToolPrefix = "mcp__pg-doctor__"

type ClaudeCode struct {
	Bin         string
	PgDoctorBin string
}

func (c ClaudeCode) isolation() []string {
	return []string{
		"--setting-sources", "project",
		"--no-session-persistence",
		"--strict-mcp-config",
		"--tools", "",
	}
}

func (c ClaudeCode) Investigate(ctx context.Context, cfg AgentConfig, dsn, question string) (*Transcript, error) {
	start := time.Now()
	tr := &Transcript{Question: question, System: operatorPrompt, ModelCalls: []ModelCall{}, ToolCalls: []ToolCall{}}
	defer func() { tr.DurationMS = time.Since(start).Milliseconds() }()

	workdir, err := os.MkdirTemp("", "pg-doctor-eval-")
	if err != nil {
		return tr, fmt.Errorf("create agent workdir: %w", err)
	}
	defer os.RemoveAll(workdir)
	mcpConfig := filepath.Join(workdir, "mcp.json")
	cfgJSON, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"pg-doctor": map[string]any{
		"type": "stdio", "command": c.PgDoctorBin, "env": map[string]string{"DATABASE_URL": dsn},
	}}})
	if err := os.WriteFile(mcpConfig, cfgJSON, 0o600); err != nil {
		return tr, fmt.Errorf("write mcp config: %w", err)
	}

	args := append([]string{
		"-p", question,
		"--output-format", "stream-json", "--verbose",
		"--model", cfg.Model,
		"--effort", cfg.Effort,
		"--max-turns", fmt.Sprint(cfg.MaxTurns),
		"--mcp-config", mcpConfig,
		"--allowedTools", mcpToolPrefix + "*",
		"--append-system-prompt", operatorPrompt,
	}, c.isolation()...)
	cmd := exec.CommandContext(ctx, c.Bin, args...)
	cmd.Dir = workdir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return tr, err
	}
	if err := cmd.Start(); err != nil {
		return tr, fmt.Errorf("start claude: %w", err)
	}

	var (
		events  []json.RawMessage
		pending = map[string]*ToolCall{}
		callOf  = map[string]int{}
		result  *ccResult
		failure error
	)
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		events = append(events, line)
		var ev ccEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "system":
			if ev.Subtype == "init" {
				for _, s := range ev.MCPServers {
					if s.Name == "pg-doctor" && s.Status != "connected" && failure == nil {
						failure = fmt.Errorf("pg-doctor MCP server did not start: status %q", s.Status)
					}
				}
			}
		case "assistant":
			m := ev.Message
			if m.Model != "" && m.Model != cfg.Model && !cfg.Fallbacks && failure == nil {
				failure = fmt.Errorf("%w: asked for %s, served by %s", errModelMismatch, cfg.Model, m.Model)
			}
			if m.ID != "" {
				u := Usage{InputTokens: m.Usage.InputTokens, OutputTokens: m.Usage.OutputTokens,
					CacheReadTokens: m.Usage.CacheReadInputTokens, CacheWriteTokens: m.Usage.CacheCreationInputTokens}
				if i, ok := callOf[m.ID]; ok {
					tr.ModelCalls[i].Usage = u
					if m.StopReason != "" {
						tr.ModelCalls[i].StopReason = m.StopReason
					}
				} else {
					callOf[m.ID] = len(tr.ModelCalls)
					tr.ModelCalls = append(tr.ModelCalls, ModelCall{Turn: len(tr.ModelCalls) + 1, ServedModel: m.Model, StopReason: m.StopReason, Usage: u})
				}
			}
			if m.StopReason == "refusal" {
				tr.Status = StatusRefusal
			}
			for _, b := range m.Content {
				if b.Type == "tool_use" {
					call := &ToolCall{Turn: len(tr.ModelCalls), Name: strings.TrimPrefix(b.Name, mcpToolPrefix), Input: b.Input}
					pending[b.ID] = call
				}
			}
		case "user":
			for _, b := range ev.Message.Content {
				if b.Type != "tool_result" {
					continue
				}
				call, ok := pending[b.ToolUseID]
				if !ok {
					continue
				}
				call.Output, call.IsError = toolResultText(b.Content), b.IsError
				tr.ToolCalls = append(tr.ToolCalls, *call)
				delete(pending, b.ToolUseID)
			}
		case "result":
			r := ev.ccResult
			r.Subtype = ev.Subtype
			result = &r
		}
	}
	waitErr := cmd.Wait()
	tr.Messages, _ = json.Marshal(events)
	for _, c := range tr.ModelCalls {
		tr.Usage.Add(c.Usage)
	}

	if failure != nil {
		return tr, failure
	}
	if ctx.Err() != nil {
		return tr, ctx.Err()
	}
	if result == nil {
		return tr, fmt.Errorf("claude produced no result (exit: %v): %s", waitErr, truncateBytes(stderr.Bytes(), 2000))
	}
	tr.CostUSD = result.TotalCostUSD
	if u := result.Usage; u != (ccUsage{}) {
		tr.Usage = Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
			CacheReadTokens: u.CacheReadInputTokens, CacheWriteTokens: u.CacheCreationInputTokens}
	}
	tr.Answer = strings.TrimSpace(result.Result)
	switch {
	case tr.Status == StatusRefusal:
	case result.Subtype == "success" && !result.IsError:
		tr.Status = StatusOK
	case result.Subtype == "error_max_turns":
		tr.Status = StatusTurnLimit
	default:
		return tr, fmt.Errorf("claude ended with %s: %s", result.Subtype, truncateBytes(stderr.Bytes(), 2000))
	}
	return tr, nil
}

func (c ClaudeCode) Judge(ctx context.Context, cfg JudgeConfig, s *scenario.Scenario, env *scenario.Env, tr *Transcript) (*Verdict, error) {
	workdir, err := os.MkdirTemp("", "pg-doctor-judge-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(workdir)
	schema, _ := json.Marshal(judgeSchema(s))
	args := append([]string{
		"-p",
		"--output-format", "json",
		"--model", cfg.Model,
		"--effort", cfg.Effort,
		"--system-prompt", judgeSystem,
		"--json-schema", string(schema),
	}, c.isolation()...)
	cmd := exec.CommandContext(ctx, c.Bin, args...)
	cmd.Dir = workdir
	cmd.Stdin = strings.NewReader(judgePrompt(s, env, tr))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("judge: %w: %s", err, truncateBytes(stderr.Bytes(), 2000))
	}
	var r struct {
		ccResult
		StructuredOutput struct {
			Criteria []CriterionResult `json:"criteria"`
		} `json:"structured_output"`
		ModelUsage map[string]json.RawMessage `json:"modelUsage"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, fmt.Errorf("decode judge output: %w", err)
	}
	v := &Verdict{Model: cfg.Model, CostUSD: r.TotalCostUSD, Usage: Usage{
		InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens,
		CacheReadTokens: r.Usage.CacheReadInputTokens, CacheWriteTokens: r.Usage.CacheCreationInputTokens,
	}}
	if _, ok := r.ModelUsage[cfg.Model]; !ok {
		return v, fmt.Errorf("%w: judge asked for %s, usage reports %v", errModelMismatch, cfg.Model, keys(r.ModelUsage))
	}
	if r.IsError || r.Subtype != "success" {
		return v, fmt.Errorf("judge ended with %s", r.Subtype)
	}
	return v, collectCriteria(s, r.StructuredOutput.Criteria, v)
}

type ccUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

type ccResult struct {
	Subtype      string  `json:"subtype"`
	IsError      bool    `json:"is_error"`
	Result       string  `json:"result"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	NumTurns     int     `json:"num_turns"`
	Usage        ccUsage `json:"usage"`
}

type ccBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

type ccEvent struct {
	Type       string `json:"type"`
	Subtype    string `json:"subtype"`
	MCPServers []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"mcp_servers"`
	Message struct {
		ID         string    `json:"id"`
		Model      string    `json:"model"`
		StopReason string    `json:"stop_reason"`
		Content    []ccBlock `json:"content"`
		Usage      ccUsage   `json:"usage"`
	} `json:"message"`
	ccResult
}

func toolResultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var b strings.Builder
		for _, bl := range blocks {
			b.WriteString(bl.Text)
		}
		return b.String()
	}
	return string(raw)
}

func truncateBytes(b []byte, n int) string {
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

var errNoClaude = errors.New("claude CLI not found")

func FindClaude(bin string) (string, error) {
	p, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("%w (%s): install Claude Code and log in, or pass -claude", errNoClaude, bin)
	}
	return p, nil
}

func BuildPgDoctor(ctx context.Context, dir string) (string, error) {
	out := filepath.Join(dir, "pg-doctor")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, "github.com/alaev-dev/pg-doctor/cmd/pg-doctor")
	if b, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build pg-doctor: %w: %s", err, b)
	}
	return out, nil
}
