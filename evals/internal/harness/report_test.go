package harness_test

import (
	"math"
	"strings"
	"testing"

	"github.com/alaev-dev/pg-doctor/evals/internal/harness"
	"github.com/alaev-dev/pg-doctor/evals/internal/scenario"
)

func TestSummaryScoresOnlyScorableTrials(t *testing.T) {
	s, err := scenario.Select("missing_index")
	if err != nil {
		t.Fatal(err)
	}
	results := []harness.Result{
		{Scenario: "missing_index", Rep: 1, Status: harness.StatusOK, Pass: true, ToolCalls: 4, AgentCostUSD: 0.2},
		{Scenario: "missing_index", Rep: 2, Status: harness.StatusRefusal, Pass: false, ToolCalls: 0, AgentCostUSD: 0.01},
		{Scenario: "missing_index", Rep: 3, Status: harness.StatusTruncated, Pass: false, ToolCalls: 9, AgentCostUSD: 0.5},
	}
	errs := []harness.ErrorRow{{Scenario: "missing_index", Rep: 4, Class: "api_error"}}
	sum := harness.Summarize(s, results, errs, harness.Config{Reps: 4})
	st := sum.Scenarios[0]

	if st.Scored != 2 || st.Passed != 1 || st.Refusals != 1 || st.Truncated != 1 || st.Errors != 1 {
		t.Errorf("refusals are scored as failures, truncations and infra errors are not scored: %+v", st)
	}
	if math.Abs(st.PassRate-0.5) > 1e-9 || st.CILow > 0.1 || st.CIHigh < 0.9 {
		t.Errorf("want 50%% with a wide Wilson interval for n=2, got %.2f [%.2f, %.2f]", st.PassRate, st.CILow, st.CIHigh)
	}
	if st.PassAllReps {
		t.Error("pass^k must be false when any rep failed")
	}
	md := sum.Markdown()
	for _, want := range []string{"Solved 1 of 2", "1 refused", "1 truncated", "1 infra error"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}
}
