package ast_eval

import "sort"

// FeatureFunctions lists the canonical function names a feature expression
// may use (featureAllowedFunctions), sorted. Clients such as the read-only
// adaptation contract publish it; validation remains authoritative.
func FeatureFunctions() []string {
	out := make([]string, 0, len(featureAllowedFunctions))
	for name := range featureAllowedFunctions {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
