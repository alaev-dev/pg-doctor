package harness

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/alaev-dev/pg-doctor/evals/internal/scenario"
)

type ScenarioStats struct {
	Scenario      string  `json:"scenario"`
	Summary       string  `json:"summary"`
	Scored        int     `json:"scored"`
	Passed        int     `json:"passed"`
	PassRate      float64 `json:"pass_rate"`
	CILow         float64 `json:"ci_low"`
	CIHigh        float64 `json:"ci_high"`
	PassAllReps   bool    `json:"pass_all_reps"`
	Refusals      int     `json:"refusals"`
	Truncated     int     `json:"truncated"`
	TurnLimit     int     `json:"turn_limit"`
	Errors        int     `json:"errors"`
	MeanToolCalls float64 `json:"mean_tool_calls"`
	MeanCostUSD   float64 `json:"mean_cost_usd"`
	MeanSeconds   float64 `json:"mean_seconds"`
}

type Summary struct {
	Model        string          `json:"model"`
	Effort       string          `json:"effort"`
	JudgeModel   string          `json:"judge_model"`
	Reps         int             `json:"reps"`
	Scored       int             `json:"scored"`
	Passed       int             `json:"passed"`
	PassRate     float64         `json:"pass_rate"`
	CILow        float64         `json:"ci_low"`
	CIHigh       float64         `json:"ci_high"`
	Errors       int             `json:"errors"`
	AgentCostUSD float64         `json:"agent_cost_usd"`
	JudgeCostUSD float64         `json:"judge_cost_usd"`
	Scenarios    []ScenarioStats `json:"scenarios"`
}

func Summarize(scenarios []*scenario.Scenario, results []Result, errs []ErrorRow, cfg Config) Summary {
	sum := Summary{Model: cfg.Agent.Model, Effort: cfg.Agent.Effort, JudgeModel: cfg.Judge.Model, Reps: cfg.Reps, Errors: len(errs)}
	for _, s := range scenarios {
		st := ScenarioStats{Scenario: s.Name, Summary: s.Summary, PassAllReps: true}
		var tools, costUSD, seconds float64
		ran := 0
		for _, r := range results {
			if r.Scenario != s.Name {
				continue
			}
			ran++
			tools += float64(r.ToolCalls)
			costUSD += r.AgentCostUSD + r.JudgeCostUSD
			seconds += float64(r.DurationMS) / 1000
			sum.AgentCostUSD += r.AgentCostUSD
			sum.JudgeCostUSD += r.JudgeCostUSD
			switch r.Status {
			case StatusOK, StatusRefusal:
				st.Scored++
				if r.Pass {
					st.Passed++
				}
				if r.Status == StatusRefusal {
					st.Refusals++
				}
			case StatusTruncated:
				st.Truncated++
			case StatusTurnLimit:
				st.TurnLimit++
			}
			if !r.Pass {
				st.PassAllReps = false
			}
		}
		for _, e := range errs {
			if e.Scenario == s.Name {
				st.Errors++
			}
		}
		if ran > 0 {
			st.MeanToolCalls, st.MeanCostUSD, st.MeanSeconds = tools/float64(ran), costUSD/float64(ran), seconds/float64(ran)
		}
		if ran == 0 || st.Errors > 0 {
			st.PassAllReps = false
		}
		st.PassRate, st.CILow, st.CIHigh = wilson(st.Passed, st.Scored)
		sum.Scored += st.Scored
		sum.Passed += st.Passed
		sum.Scenarios = append(sum.Scenarios, st)
	}
	sum.PassRate, sum.CILow, sum.CIHigh = wilson(sum.Passed, sum.Scored)
	return sum
}

func wilson(k, n int) (p, lo, hi float64) {
	if n == 0 {
		return 0, 0, 0
	}
	const z = 1.96
	p = float64(k) / float64(n)
	nf := float64(n)
	den := 1 + z*z/nf
	center := (p + z*z/(2*nf)) / den
	half := z * math.Sqrt(p*(1-p)/nf+z*z/(4*nf*nf)) / den
	return p, math.Max(0, center-half), math.Min(1, center+half)
}

func (s Summary) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "## pg-doctor evals\n\nAgent `%s` (effort %s), judge `%s`, %d rep(s) per scenario.\n\n", s.Model, s.Effort, s.JudgeModel, s.Reps)
	fmt.Fprintf(&b, "**Solved %d of %d scored trials: %.0f%%** (95%% CI %.0f–%.0f%%). Agent cost $%.2f, judge cost $%.2f.",
		s.Passed, s.Scored, 100*s.PassRate, 100*s.CILow, 100*s.CIHigh, s.AgentCostUSD, s.JudgeCostUSD)
	if s.Errors > 0 {
		fmt.Fprintf(&b, " %d trial(s) failed for infrastructure reasons and are not scored (see errors.jsonl).", s.Errors)
	}
	b.WriteString("\n\n| Scenario | Planted problem | Passed | 95% CI | All reps | Tool calls | Cost | Time | Not scored |\n|---|---|---|---|---|---|---|---|---|\n")
	for _, st := range s.Scenarios {
		all := "no"
		if st.PassAllReps {
			all = "yes"
		}
		fmt.Fprintf(&b, "| `%s` | %s | %d/%d | %.0f–%.0f%% | %s | %.1f | $%.3f | %.0fs | %s |\n",
			st.Scenario, st.Summary, st.Passed, st.Scored, 100*st.CILow, 100*st.CIHigh, all,
			st.MeanToolCalls, st.MeanCostUSD, st.MeanSeconds, notScored(st))
	}
	b.WriteString("\nA trial passes when every required deterministic check and every required judge criterion holds. " +
		"With a few reps per scenario the intervals are wide: read a drop as an alarm to inspect transcripts, not as a precise measurement.\n")
	return b.String()
}

func notScored(st ScenarioStats) string {
	var parts []string
	for _, p := range []struct {
		n    int
		what string
	}{{st.Refusals, "refused"}, {st.Truncated, "truncated"}, {st.TurnLimit, "turn limit"}, {st.Errors, "infra error"}} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
		}
	}
	return strings.Join(parts, ", ")
}

func WriteSummary(dir string, s Summary) error {
	writeJSON(filepath.Join(dir, "summary.json"), s)
	return os.WriteFile(filepath.Join(dir, "summary.md"), []byte(s.Markdown()), 0o644)
}
