package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/alaev-dev/pg-doctor/evals/internal/scenario"
	"github.com/alaev-dev/pg-doctor/internal/db"
	"github.com/alaev-dev/pg-doctor/internal/server"
	"github.com/alaev-dev/pg-doctor/internal/testpg"
	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	BackendClaudeCode = "claude-code"
	BackendAPI        = "api"
)

type Config struct {
	Backend      string
	ClaudeCode   ClaudeCode
	Agent        AgentConfig
	Judge        JudgeConfig
	Reps         int
	OutDir       string
	MaxCostUSD   float64
	TrialTimeout time.Duration
	Logf         func(format string, args ...any)
}

type Result struct {
	Scenario     string            `json:"scenario"`
	Rep          int               `json:"rep"`
	Status       string            `json:"status"`
	Pass         bool              `json:"pass"`
	Checks       []CheckResult     `json:"checks"`
	Criteria     []CriterionResult `json:"criteria,omitempty"`
	ToolCalls    int               `json:"tool_calls"`
	ModelCalls   int               `json:"model_calls"`
	AgentUsage   Usage             `json:"agent_usage"`
	AgentCostUSD float64           `json:"agent_cost_usd"`
	JudgeModel   string            `json:"judge_model,omitempty"`
	JudgeUsage   Usage             `json:"judge_usage"`
	JudgeCostUSD float64           `json:"judge_cost_usd"`
	DurationMS   int64             `json:"duration_ms"`
	Transcript   string            `json:"transcript"`
}

type ErrorRow struct {
	Scenario string `json:"scenario"`
	Rep      int    `json:"rep"`
	Class    string `json:"class"`
	Error    string `json:"error"`
}

var ErrBudget = errors.New("cost budget exhausted")

func Run(ctx context.Context, client anthropic.Client, cluster *testpg.Cluster, scenarios []*scenario.Scenario, cfg Config) ([]Result, []ErrorRow, error) {
	if err := os.MkdirAll(filepath.Join(cfg.OutDir, "transcripts"), 0o755); err != nil {
		return nil, nil, fmt.Errorf("create output directory: %w", err)
	}
	resultsFile, err := os.Create(filepath.Join(cfg.OutDir, "results.jsonl"))
	if err != nil {
		return nil, nil, err
	}
	defer resultsFile.Close()
	errorsFile, err := os.Create(filepath.Join(cfg.OutDir, "errors.jsonl"))
	if err != nil {
		return nil, nil, err
	}
	defer errorsFile.Close()

	var (
		results []Result
		errs    []ErrorRow
		spent   float64
	)
	for _, s := range scenarios {
		for rep := 1; rep <= cfg.Reps; rep++ {
			if cfg.MaxCostUSD > 0 && spent >= cfg.MaxCostUSD {
				return results, errs, fmt.Errorf("%w: spent $%.2f of $%.2f", ErrBudget, spent, cfg.MaxCostUSD)
			}
			cfg.Logf("%s rep %d: running", s.Name, rep)
			res, erow := runTrial(ctx, client, cluster, s, rep, cfg)
			if erow != nil {
				errs = append(errs, *erow)
				writeJSONL(errorsFile, erow)
				cfg.Logf("%s rep %d: %s: %s", s.Name, rep, erow.Class, erow.Error)
			}
			if res != nil {
				results = append(results, *res)
				writeJSONL(resultsFile, res)
				spent += res.AgentCostUSD + res.JudgeCostUSD
				cfg.Logf("%s rep %d: %s pass=%v tools=%d $%.3f", s.Name, rep, res.Status, res.Pass, res.ToolCalls, res.AgentCostUSD+res.JudgeCostUSD)
			}
			if ctx.Err() != nil {
				return results, errs, ctx.Err()
			}
		}
	}
	return results, errs, nil
}

func runTrial(ctx context.Context, client anthropic.Client, cluster *testpg.Cluster, s *scenario.Scenario, rep int, cfg Config) (*Result, *ErrorRow) {
	fail := func(class string, err error) *ErrorRow {
		return &ErrorRow{Scenario: s.Name, Rep: rep, Class: class, Error: err.Error()}
	}
	env, err := NewEnv(ctx, cluster, s, fmt.Sprintf("eval_%s_%d", s.Name, rep))
	if err != nil {
		return nil, fail("setup", err)
	}
	defer env.Cleanup()

	trialCtx, cancel := context.WithTimeout(ctx, cfg.TrialTimeout)
	defer cancel()
	var (
		tr     *Transcript
		runErr error
	)
	if cfg.Backend == BackendAPI {
		pool, err := db.Connect(ctx, env.PgDoctorDSN, 5*time.Second)
		if err != nil {
			return nil, fail("setup", err)
		}
		defer pool.Close()
		session, err := connect(ctx, server.New(pool, server.Options{Version: "eval"}))
		if err != nil {
			return nil, fail("setup", err)
		}
		defer session.Close()
		tr, runErr = RunAgent(trialCtx, client, cfg.Agent, session, s.Question)
	} else {
		tr, runErr = cfg.ClaudeCode.Investigate(trialCtx, cfg.Agent, env.PgDoctorDSN, s.Question)
	}
	err = runErr
	transcript := filepath.Join("transcripts", fmt.Sprintf("%s-%d.json", s.Name, rep))
	writeJSON(filepath.Join(cfg.OutDir, transcript), tr)
	if err != nil {
		class := "agent_error"
		switch {
		case errors.Is(err, errModelMismatch):
			class = "served_model_mismatch"
		case errors.Is(trialCtx.Err(), context.DeadlineExceeded):
			class = "timeout"
		}
		return nil, fail(class, err)
	}

	res := &Result{
		Scenario: s.Name, Rep: rep, Status: tr.Status,
		Checks:     RunChecks(s, tr.Answer, env),
		ToolCalls:  len(tr.ToolCalls),
		ModelCalls: len(tr.ModelCalls),
		AgentUsage: tr.Usage, AgentCostUSD: tr.CostUSD,
		DurationMS: tr.DurationMS,
		Transcript: transcript,
	}
	if tr.Status != StatusOK {
		return res, nil
	}
	var verdict *Verdict
	if cfg.Backend == BackendAPI {
		verdict, err = Judge(ctx, client, cfg.Judge, s, env, tr)
	} else {
		verdict, err = cfg.ClaudeCode.Judge(ctx, cfg.Judge, s, env, tr)
	}
	if verdict != nil {
		res.JudgeModel, res.JudgeUsage, res.JudgeCostUSD = verdict.Model, verdict.Usage, verdict.CostUSD
		res.Criteria = verdict.Criteria
	}
	if err != nil {
		res.Status = "judge_error"
		return res, fail("judge_error", err)
	}
	res.Pass = ChecksPass(res.Checks) && VerdictPasses(s, verdict)
	return res, nil
}

func connect(ctx context.Context, s *mcp.Server) (*mcp.ClientSession, error) {
	st, ct := mcp.NewInMemoryTransports()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		return nil, fmt.Errorf("start pg-doctor session: %w", err)
	}
	return mcp.NewClient(&mcp.Implementation{Name: "pg-doctor-evals", Version: "eval"}, nil).Connect(ctx, ct, nil)
}

func writeJSONL(f *os.File, v any) {
	b, _ := json.Marshal(v)
	_, _ = f.Write(append(b, '\n'))
}

func writeJSON(path string, v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	_ = os.WriteFile(path, b, 0o644)
}
