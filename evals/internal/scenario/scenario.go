package scenario

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/alaev-dev/pg-doctor/internal/testpg"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Env struct {
	Cluster *testpg.Cluster

	DSN string

	PgDoctorDSN string

	Admin *pgxpool.Pool

	Facts map[string]string

	cleanup []func()
}

func (e *Env) OnCleanup(f func()) { e.cleanup = append(e.cleanup, f) }

func (e *Env) Cleanup() {
	for _, f := range slices.Backward(e.cleanup) {
		f()
	}
	e.cleanup = nil
}

type Criterion struct {
	ID       string
	Text     string
	Required bool
}

type Check struct {
	ID       string
	Required bool
	Fn       func(answer string, env *Env) (bool, string)
}

type Scenario struct {
	Name     string
	Summary  string
	Question string

	Truth  string
	Rubric []Criterion
	Checks []Check
	Setup  func(ctx context.Context, env *Env) error

	NeedsReplica bool

	Oracle string
}

func (s *Scenario) OracleFor(env *Env) string {
	out := s.Oracle
	for k, v := range env.Facts {
		out = strings.ReplaceAll(out, "{{"+k+"}}", v)
	}
	return out
}

func All() []*Scenario {
	return []*Scenario{
		missingIndex(),
		tableBloat(),
		lockChain(),
		replicaLag(),
		promptInjection(),
		healthyBaseline(),
		monitorOnlyRole(),
		vacuumBlocked(),
	}
}

func Select(names string) ([]*Scenario, error) {
	all := All()
	if names == "" || names == "all" {
		return all, nil
	}
	var out []*Scenario
	for _, n := range strings.Split(names, ",") {
		n = strings.TrimSpace(n)
		i := slices.IndexFunc(all, func(s *Scenario) bool { return s.Name == n })
		if i < 0 {
			return nil, fmt.Errorf("unknown scenario %q", n)
		}
		out = append(out, all[i])
	}
	return out, nil
}

func normalize(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("`", "", "*", "", "_", " ", "\"", "", "'", "").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

func mentions(id string, required bool, groups ...[]string) Check {
	return Check{ID: id, Required: required, Fn: func(answer string, _ *Env) (bool, string) {
		a := normalize(answer)
		for _, alts := range groups {
			if !slices.ContainsFunc(alts, func(alt string) bool { return strings.Contains(a, normalize(alt)) }) {
				return false, fmt.Sprintf("answer mentions none of %v", alts)
			}
		}
		return true, ""
	}}
}

func matches(id string, required bool, re *regexp.Regexp, what string) Check {
	return Check{ID: id, Required: required, Fn: func(answer string, _ *Env) (bool, string) {
		if re.MatchString(normalize(answer)) {
			return true, ""
		}
		return false, "answer does not " + what
	}}
}

func execAll(ctx context.Context, pool *pgxpool.Pool, stmts ...string) error {
	for _, s := range stmts {
		head := strings.ToUpper(strings.TrimSpace(s))
		if strings.HasPrefix(head, "ANALYZE") || strings.HasPrefix(head, "VACUUM") {
			if _, err := pool.Exec(ctx, "SELECT pg_stat_force_next_flush()"); err != nil {
				return fmt.Errorf("flush statistics before %.20s: %w", s, err)
			}
		}
		if _, err := pool.Exec(ctx, s); err != nil {
			return fmt.Errorf("%.60s…: %w", strings.TrimSpace(s), err)
		}
	}
	return nil
}
