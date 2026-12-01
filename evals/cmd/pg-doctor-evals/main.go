package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/alaev-dev/pg-doctor/evals/internal/harness"
	"github.com/alaev-dev/pg-doctor/evals/internal/scenario"
	"github.com/alaev-dev/pg-doctor/internal/testpg"
	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

func main() {
	log.SetFlags(log.Ltime)
	if err := run(); err != nil {
		log.Fatalf("pg-doctor-evals: %v", err)
	}
}

func run() error {
	var (
		backend     = flag.String("backend", harness.BackendClaudeCode, "claude-code: the agent and judge run as claude -p on your Claude Code login; api: direct Messages API calls with ANTHROPIC_API_KEY")
		claudeBin   = flag.String("claude", "claude", "Claude Code CLI for the claude-code backend")
		pgDoctorBin = flag.String("pg-doctor-bin", "", "pg-doctor binary the agent starts as its MCP server; built from this repository if empty")
		names       = flag.String("scenarios", "all", "comma-separated scenario names, or all")
		reps        = flag.Int("reps", 3, "trials per scenario")
		model       = flag.String("model", "claude-opus-5-5", "model under test")
		effort      = flag.String("effort", "high", "effort for the model under test: low, medium, high, xhigh, max")
		judgeModel  = flag.String("judge-model", "claude-sonnet-5-5", "model that grades answers; a different model than the one under test avoids self-preference")
		judgeEffort = flag.String("judge-effort", "medium", "effort for the judge")
		maxTurns    = flag.Int("max-turns", 25, "model calls per trial before it counts as hitting the turn limit")
		maxCost     = flag.Float64("max-cost-usd", 10, "stop starting new trials once agent and judge spent this much; 0 disables")
		timeout     = flag.Duration("trial-timeout", 8*time.Minute, "wall-clock limit per trial")
		out         = flag.String("out", filepath.Join("eval-results", time.Now().UTC().Format("20060102-150405")), "output directory")
		fallbacks   = flag.Bool("fallbacks", false, "api backend: allow server-side refusal fallbacks; answers from a fallback model are then scored too")
		minPass     = flag.Float64("min-pass-rate", 0, "exit with status 2 if the overall pass rate is below this (0..1)")
		list        = flag.Bool("list", false, "list scenarios and exit")
	)
	flag.Parse()

	scenarios, err := scenario.Select(*names)
	if err != nil {
		return err
	}
	if *list {
		for _, s := range scenarios {
			fmt.Printf("%-18s %s\n", s.Name, s.Summary)
		}
		return nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("starting PostgreSQL")
	cluster, err := testpg.Start(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = cluster.Stop() }()

	var client anthropic.Client
	var cc harness.ClaudeCode
	switch *backend {
	case harness.BackendClaudeCode:
		bin, err := harness.FindClaude(*claudeBin)
		if err != nil {
			return err
		}
		pgd := *pgDoctorBin
		if pgd == "" {
			dir, err := os.MkdirTemp("", "pg-doctor-bin-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(dir)
			log.Printf("building pg-doctor")
			if pgd, err = harness.BuildPgDoctor(ctx, dir); err != nil {
				return err
			}
		}
		cc = harness.ClaudeCode{Bin: bin, PgDoctorBin: pgd}
	case harness.BackendAPI:
		client = anthropic.NewClient(option.WithMaxRetries(4))
	default:
		return fmt.Errorf("unknown backend %q: use claude-code or api", *backend)
	}

	cfg := harness.Config{
		Backend:      *backend,
		ClaudeCode:   cc,
		Agent:        harness.AgentConfig{Model: *model, Effort: *effort, MaxTurns: *maxTurns, MaxTokens: 16000, Fallbacks: *fallbacks},
		Judge:        harness.JudgeConfig{Model: *judgeModel, Effort: *judgeEffort},
		Reps:         *reps,
		OutDir:       *out,
		MaxCostUSD:   *maxCost,
		TrialTimeout: *timeout,
		Logf:         log.Printf,
	}
	results, errs, runErr := harness.Run(ctx, client, cluster, scenarios, cfg)
	if runErr != nil && !errors.Is(runErr, harness.ErrBudget) {
		log.Printf("run stopped early: %v", runErr)
	}

	summary := harness.Summarize(scenarios, results, errs, cfg)
	if err := harness.WriteSummary(*out, summary); err != nil {
		return err
	}
	md := summary.Markdown()
	fmt.Println(md)
	if path := os.Getenv("GITHUB_STEP_SUMMARY"); path != "" {
		if f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
			_, _ = f.WriteString(md)
			_ = f.Close()
		}
	}
	log.Printf("results in %s", *out)
	if errors.Is(runErr, harness.ErrBudget) {
		return runErr
	}
	if *minPass > 0 && summary.PassRate < *minPass {
		log.Printf("pass rate %.2f is below the required %.2f", summary.PassRate, *minPass)
		os.Exit(2)
	}
	return runErr
}
