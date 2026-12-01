package harness

import "github.com/alaev-dev/pg-doctor/evals/internal/scenario"

type CheckResult struct {
	ID       string `json:"id"`
	Required bool   `json:"required"`
	Passed   bool   `json:"passed"`
	Detail   string `json:"detail,omitempty"`
}

func RunChecks(s *scenario.Scenario, answer string, env *scenario.Env) []CheckResult {
	out := make([]CheckResult, 0, len(s.Checks))
	for _, c := range s.Checks {
		ok, detail := c.Fn(answer, env)
		out = append(out, CheckResult{ID: c.ID, Required: c.Required, Passed: ok, Detail: detail})
	}
	return out
}

func ChecksPass(checks []CheckResult) bool {
	for _, c := range checks {
		if c.Required && !c.Passed {
			return false
		}
	}
	return true
}

func VerdictPasses(s *scenario.Scenario, v *Verdict) bool {
	if v == nil {
		return false
	}
	met := map[string]bool{}
	for _, c := range v.Criteria {
		met[c.ID] = c.Met
	}
	for _, c := range s.Rubric {
		if c.Required && !met[c.ID] {
			return false
		}
	}
	return true
}
