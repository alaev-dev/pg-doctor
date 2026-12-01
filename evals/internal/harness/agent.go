package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	StatusOK        = "ok"
	StatusRefusal   = "refusal"
	StatusTruncated = "truncated"
	StatusTurnLimit = "turn_limit"
)

const maxToolOutput = 50_000

type AgentConfig struct {
	Model     string
	Effort    string
	MaxTurns  int
	MaxTokens int64

	Fallbacks bool
}

type ModelCall struct {
	Turn        int     `json:"turn"`
	ServedModel string  `json:"served_model"`
	StopReason  string  `json:"stop_reason"`
	Usage       Usage   `json:"usage"`
	LatencyMS   int64   `json:"latency_ms"`
	CostUSD     float64 `json:"cost_usd"`
}

type ToolCall struct {
	Turn       int             `json:"turn"`
	Name       string          `json:"name"`
	Input      json.RawMessage `json:"input"`
	Output     string          `json:"output"`
	IsError    bool            `json:"is_error"`
	DurationMS int64           `json:"duration_ms"`
}

type Transcript struct {
	System     string          `json:"system"`
	Question   string          `json:"question"`
	Messages   json.RawMessage `json:"messages"`
	ModelCalls []ModelCall     `json:"model_calls"`
	ToolCalls  []ToolCall      `json:"tool_calls"`
	Answer     string          `json:"answer"`
	Status     string          `json:"status"`
	Usage      Usage           `json:"usage"`
	CostUSD    float64         `json:"cost_usd"`
	Unpriced   bool            `json:"unpriced,omitempty"`
	DurationMS int64           `json:"duration_ms"`
}

const operatorPrompt = `You are an experienced PostgreSQL engineer helping a user with their production database.
You can inspect the database only through the pg-doctor tools. They are read-only: you cannot change anything, and any fix you propose will be applied by a human.
Investigate with the tools before you answer. Then answer the user directly: what is wrong (or that nothing is), the evidence from the tools, and what to do about it.`

func RunAgent(ctx context.Context, client anthropic.Client, cfg AgentConfig, session *mcp.ClientSession, question string) (*Transcript, error) {
	start := time.Now()
	tr := &Transcript{Question: question, ModelCalls: []ModelCall{}, ToolCalls: []ToolCall{}}
	defer func() { tr.DurationMS = time.Since(start).Milliseconds() }()

	tools, err := mcpTools(ctx, session)
	if err != nil {
		return tr, err
	}
	tr.System = operatorPrompt
	if init := session.InitializeResult(); init != nil && init.Instructions != "" {
		tr.System += "\n\nInstructions from the pg-doctor MCP server:\n" + init.Instructions
	}

	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(question))}
	defer func() { tr.Messages, _ = json.Marshal(messages) }()

	for turn := 1; turn <= cfg.MaxTurns; turn++ {
		params := anthropic.BetaMessageNewParams{
			Model:     cfg.Model,
			MaxTokens: cfg.MaxTokens,
			System:    []anthropic.BetaTextBlockParam{{Text: tr.System}},
			Messages:  messages,
			Tools:     tools,

			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
			OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffort(cfg.Effort)},
		}
		if cfg.Fallbacks {
			params.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
			params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		}

		callStart := time.Now()
		resp, err := client.Beta.Messages.New(ctx, params)
		if err != nil {
			return tr, fmt.Errorf("model call on turn %d: %w", turn, err)
		}
		call := ModelCall{
			Turn: turn, ServedModel: string(resp.Model), StopReason: string(resp.StopReason),
			LatencyMS: time.Since(callStart).Milliseconds(),
			Usage: Usage{
				InputTokens: resp.Usage.InputTokens, OutputTokens: resp.Usage.OutputTokens,
				CacheReadTokens: resp.Usage.CacheReadInputTokens, CacheWriteTokens: resp.Usage.CacheCreationInputTokens,
			},
		}
		c, priced := cost(call.ServedModel, call.Usage)
		call.CostUSD = c
		tr.Unpriced = tr.Unpriced || !priced
		tr.ModelCalls = append(tr.ModelCalls, call)
		tr.Usage.Add(call.Usage)
		tr.CostUSD += c
		messages = append(messages, resp.ToParam())

		if call.ServedModel != cfg.Model && !cfg.Fallbacks {
			return tr, fmt.Errorf("%w: asked for %s, served by %s", errModelMismatch, cfg.Model, call.ServedModel)
		}

		switch resp.StopReason {
		case anthropic.BetaStopReasonToolUse:
			results := runTools(ctx, session, turn, resp.Content, tr)
			messages = append(messages, anthropic.NewBetaUserMessage(results...))
			continue
		case anthropic.BetaStopReasonEndTurn, anthropic.BetaStopReasonStopSequence:
			tr.Status = StatusOK
		case anthropic.BetaStopReasonRefusal:
			tr.Status = StatusRefusal
		case anthropic.BetaStopReasonMaxTokens, anthropic.BetaStopReasonModelContextWindowExceeded:
			tr.Status = StatusTruncated
		default:
			return tr, fmt.Errorf("unexpected stop reason %q on turn %d", resp.StopReason, turn)
		}
		tr.Answer = answerText(resp.Content)
		return tr, nil
	}
	tr.Status = StatusTurnLimit
	return tr, nil
}

var errModelMismatch = fmt.Errorf("served model mismatch")

func mcpTools(ctx context.Context, session *mcp.ClientSession) ([]anthropic.BetaToolUnionParam, error) {
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list pg-doctor tools: %w", err)
	}
	sorted := slices.SortedFunc(slices.Values(list.Tools), func(a, b *mcp.Tool) int { return strings.Compare(a.Name, b.Name) })
	var tools []anthropic.BetaToolUnionParam
	for _, t := range sorted {
		raw, err := json.Marshal(t.InputSchema)
		if err != nil {
			return nil, fmt.Errorf("encode schema of %s: %w", t.Name, err)
		}
		var schema struct {
			Properties map[string]any `json:"properties"`
			Required   []string       `json:"required"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			return nil, fmt.Errorf("decode schema of %s: %w", t.Name, err)
		}
		param := anthropic.BetaToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{Required: schema.Required},
		}
		if len(schema.Properties) > 0 {
			param.InputSchema.Properties = schema.Properties
		}
		tools = append(tools, anthropic.BetaToolUnionParam{OfTool: &param})
	}
	return tools, nil
}

func runTools(ctx context.Context, session *mcp.ClientSession, turn int, content []anthropic.BetaContentBlockUnion, tr *Transcript) []anthropic.BetaContentBlockParamUnion {
	var results []anthropic.BetaContentBlockParamUnion
	for _, block := range content {
		use, ok := block.AsAny().(anthropic.BetaToolUseBlock)
		if !ok {
			continue
		}
		input := json.RawMessage(use.JSON.Input.Raw())
		if len(input) == 0 {
			input = json.RawMessage("{}")
		}
		start := time.Now()
		output, isError := callTool(ctx, session, use.Name, input)
		tr.ToolCalls = append(tr.ToolCalls, ToolCall{
			Turn: turn, Name: use.Name, Input: input, Output: output, IsError: isError,
			DurationMS: time.Since(start).Milliseconds(),
		})
		results = append(results, anthropic.NewBetaToolResultBlock(use.ID, output, isError))
	}
	return results
}

func callTool(ctx context.Context, session *mcp.ClientSession, name string, input json.RawMessage) (string, bool) {
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: input})
	if err != nil {
		return "error: " + err.Error(), true
	}
	var b strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	out := b.String()
	if len(out) > maxToolOutput {
		out = out[:maxToolOutput] + "\n[output truncated by the eval harness]"
	}
	return out, res.IsError
}

func answerText(content []anthropic.BetaContentBlockUnion) string {
	var parts []string
	for _, block := range content {
		if t, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			parts = append(parts, t.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
