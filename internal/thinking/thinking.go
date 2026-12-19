// Package thinking carries the upstream thinking configuration that variants
// resolves and translate writes into a request. It lives in its own package so
// neither module imports the other.
package thinking

import "strings"

// Config is the upstream thinking configuration placed in generationConfig.
// Nil or a zero Level means "send nothing": the gateway never invents a budget.
type Config struct {
	Level   string `json:"level,omitempty"`
	Budgets []int  `json:"budgets,omitempty"`
	Budget  int    `json:"budget,omitempty"`
}

// CanonicalLevels lists all recognized thinking levels in ascending display
// order.
var CanonicalLevels = []string{"minimal", "low", "medium", "high", "xhigh"}

// LevelRank returns the canonical sort rank for a normalized level, or -1 if
// the level is unknown.
func LevelRank(level string) int {
	normalized := strings.ToLower(strings.TrimSpace(level))
	for i, l := range CanonicalLevels {
		if l == normalized {
			return i
		}
	}
	return -1
}

// Levels returns the declared thinking levels the gateway names, in upstream
// order. An unknown suffix never becomes a level.
func Levels(declared []string) []string {
	var out []string
	for _, level := range declared {
		normalized := strings.ToLower(strings.TrimSpace(level))
		if LevelRank(normalized) >= 0 {
			out = append(out, normalized)
		}
	}
	return out
}
