package ast

// EvaluationNode is the persisted evidence tree for one rule evaluation.
//
// Details is optional structured evidence attached by functions that read
// carried state, reference data or statistics (for example the subject and
// active-signal breakdown behind risk_signal_score, or the network and
// database build behind IPASN). It is omitted from JSON when empty, so
// evidence stored before the field existed decodes unchanged and evidence
// without details serializes byte-for-byte as before.
type EvaluationNode struct {
	Function      string                    `json:"function,omitempty"`
	Constant      any                       `json:"constant,omitempty"`
	ReturnValue   any                       `json:"return_value,omitempty"`
	Children      []EvaluationNode          `json:"children,omitempty"`
	NamedChildren map[string]EvaluationNode `json:"named_children,omitempty"`
	Skipped       bool                      `json:"skipped,omitempty"`
	Details       map[string]any            `json:"details,omitempty"`
}
