package tools

import (
	"maps"
	"slices"
)

// OAuth scopes group the tools. In remote mode a token sees and calls only
// the tools of its scopes, so a CI bot that checks locks cannot read query
// statistics. Over stdio there is no token and every tool is available.
const (
	ScopeAll      = "pgdoctor:read"     // every tool
	ScopeQueries  = "pgdoctor:queries"  // statement statistics and plans
	ScopeStorage  = "pgdoctor:storage"  // tables and indexes
	ScopeActivity = "pgdoctor:activity" // sessions, locks and replication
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
}

// AllScopes lists every scope pg-doctor understands, for OAuth metadata.
func AllScopes() []string {
	return []string{ScopeAll, ScopeQueries, ScopeStorage, ScopeActivity}
}

// AllToolNames lists every tool that has a scope, sorted.
func AllToolNames() []string { return slices.Sorted(maps.Keys(toolScopes)) }

// ScopeFor returns the scope that grants a tool, or "" for an unknown tool.
func ScopeFor(tool string) string { return toolScopes[tool] }

// Allowed reports whether a token with the given scopes may use a tool.
func Allowed(scopes []string, tool string) bool {
	scope := ScopeFor(tool)
	if scope == "" {
		return false
	}
	return slices.Contains(scopes, ScopeAll) || slices.Contains(scopes, scope)
}
