// ---
// relationships:
//   implements: menagerie
//   references: workspace-api
// ---

// Package grant compares a workspace's policies with those that the grant of its host's
// operator key covers. The controller does so when a manager chooses them, and an agent
// when a job applies them.
package grant

import (
	"slices"
	"strings"
)

// Outside lists the selected policies that allowed lacks, each once and in name order.
func Outside(selected, allowed []string) []string {
	var outside []string
	for _, p := range selected {
		if !slices.Contains(allowed, p) {
			outside = append(outside, p)
		}
	}
	slices.Sort(outside)
	return slices.Compact(outside)
}

// Refusal says that policies are outside the grant.
func Refusal(outside []string) string {
	return "Policies outside the operator key's grant or missing in Wyrwood: " + strings.Join(outside, ", ")
}
