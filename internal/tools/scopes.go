package tools

import (
	"maps"
	"slices"
)

const (
	ScopeAll      = "pgdoctor:read"
	ScopeQueries  = "pgdoctor:queries"
	ScopeStorage  = "pgdoctor:storage"
	ScopeActivity = "pgdoctor:activity"
)

var toolScopes = map[string]string{
	"slow_queries":       ScopeQueries,
	"explain_statement":  ScopeQueries,
	"table_bloat":        ScopeStorage,
	"unused_indexes":     ScopeStorage,
	"list_tables":        ScopeStorage,
	"describe_table":     ScopeStorage,
	"blocking_locks":     ScopeActivity,
	"replication_status": ScopeActivity,
	"vacuum_health":      ScopeActivity,
}

func AllScopes() []string {
	return []string{ScopeAll, ScopeQueries, ScopeStorage, ScopeActivity}
}

func AllToolNames() []string { return slices.Sorted(maps.Keys(toolScopes)) }

func ScopeFor(tool string) string { return toolScopes[tool] }

func Allowed(scopes []string, tool string) bool {
	scope := ScopeFor(tool)
	if scope == "" {
		return false
	}
	return slices.Contains(scopes, ScopeAll) || slices.Contains(scopes, scope)
}
