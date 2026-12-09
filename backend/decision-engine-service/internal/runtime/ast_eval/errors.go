package ast_eval

import (
	"errors"
	"fmt"
)

// NullReasonNullOperand is the evidence null_reason of an operator whose
// result is null because one of its operands is null. The operands are listed
// in details.null_operands; details.operand_null_reasons carries the
// null_reason an operand reported itself (for example insufficient_history).
const NullReasonNullOperand = "null_operand"

// NullOperandError reports that an operator met a null operand. Rule
// evaluation records the rule as skipped rather than failing the decision.
// Under v1 and v2 it is how null propagates; under v3 null is a value and this
// error is raised only by operators that cannot answer null (it is then
// treated as a null operand by the operators above it).
type NullOperandError struct {
	Function string
	Operand  string
	// Cause optionally names where the null came from (for example
	// "z_score insufficient_history").
	Cause string
}

func (e *NullOperandError) Error() string {
	if e.Cause != "" {
		return fmt.Sprintf("%s %s is null (%s)", e.Function, e.Operand, e.Cause)
	}
	return fmt.Sprintf("%s %s is null", e.Function, e.Operand)
}

func nullOperandError(function, operand string, value any) error {
	if value == nil {
		return &NullOperandError{Function: function, Operand: operand}
	}
	return nil
}

// isNullOperandError reports whether err is or wraps a NullOperandError.
func isNullOperandError(err error) bool {
	var nullErr *NullOperandError
	return errors.As(err, &nullErr)
}
