package platform

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

// Risk signal limits. They bound row size, index entry size and the number of
// aggregated groups read per subject at decision time.
const (
	MaxRiskSubjectValueBytes = 512
	MinRiskSignalWeight      = -1000
	MaxRiskSignalWeight      = 1000
	MinRiskSignalTTL         = time.Minute
	MaxRiskSignalTTL         = 90 * 24 * time.Hour
	// MaxActiveRiskSignalNames caps the distinct signal names aggregated for one
	// subject. Exceeding it fails the read instead of returning a partial score.
	MaxActiveRiskSignalNames = 256
)

// RiskSubjectTypeIP is canonicalized as an IP address on write and read.
const RiskSubjectTypeIP = "ip"

var (
	riskSubjectTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	riskSignalNamePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9_.:-]{0,99}$`)
)

// RiskSubjectTypePattern is the pattern ValidateRiskSubjectType enforces,
// published in the rule-function catalogue.
func RiskSubjectTypePattern() string { return riskSubjectTypePattern.String() }

// RiskSignalNamePattern is the pattern ValidateRiskSignalName enforces,
// published in the rule-function catalogue.
func RiskSignalNamePattern() string { return riskSignalNamePattern.String() }

// RiskSignal is carried risk state attached to a subject (an IP address, API
// key, merchant or a tenant-defined subject type) until ExpiresAt. Rows are
// written by the set_risk_signal workflow action inside the decision
// transaction; (TenantID, SourceDecisionID, SourceWorkflowActionID) is the
// idempotency key.
type RiskSignal struct {
	ID                     string
	TenantID               string
	SubjectType            string
	SubjectValue           string
	SignalName             string
	Weight                 int
	SourceDecisionID       string
	SourceWorkflowActionID string
	CreatedAt              time.Time
	ExpiresAt              time.Time
}

func (s RiskSignal) Validate() error {
	if strings.TrimSpace(s.ID) == "" || strings.TrimSpace(s.TenantID) == "" {
		return fmt.Errorf("risk signal id and tenant_id are required")
	}
	if strings.TrimSpace(s.SourceDecisionID) == "" || strings.TrimSpace(s.SourceWorkflowActionID) == "" {
		return fmt.Errorf("risk signal source decision and workflow action are required")
	}
	if err := ValidateRiskSubjectType(s.SubjectType); err != nil {
		return err
	}
	if err := ValidateRiskSignalName(s.SignalName); err != nil {
		return err
	}
	if s.SubjectValue == "" || len(s.SubjectValue) > MaxRiskSubjectValueBytes {
		return fmt.Errorf("risk signal subject value must be 1-%d bytes", MaxRiskSubjectValueBytes)
	}
	if err := ValidateRiskSignalWeight(s.Weight); err != nil {
		return err
	}
	if !s.ExpiresAt.After(s.CreatedAt) {
		return fmt.Errorf("risk signal must expire after it is created")
	}
	return nil
}

func ValidateRiskSubjectType(value string) error {
	if !riskSubjectTypePattern.MatchString(value) {
		return fmt.Errorf("subject_type must match %s", riskSubjectTypePattern.String())
	}
	return nil
}

func ValidateRiskSignalName(value string) error {
	if !riskSignalNamePattern.MatchString(value) {
		return fmt.Errorf("signal must match %s", riskSignalNamePattern.String())
	}
	return nil
}

func ValidateRiskSignalWeight(weight int) error {
	if weight == 0 || weight < MinRiskSignalWeight || weight > MaxRiskSignalWeight {
		return fmt.Errorf("weight must be a non-zero integer between %d and %d", MinRiskSignalWeight, MaxRiskSignalWeight)
	}
	return nil
}

func ValidateRiskSignalTTL(ttl time.Duration) error {
	if ttl < MinRiskSignalTTL || ttl > MaxRiskSignalTTL {
		return fmt.Errorf("ttl_seconds must be between %d and %d", int64(MinRiskSignalTTL/time.Second), int64(MaxRiskSignalTTL/time.Second))
	}
	return nil
}

// NormalizeRiskSubjectValue returns the stored form of a subject value. The
// same normalization is applied on write and on read so that, for example,
// "::ffff:203.0.113.7" and "203.0.113.7" address one IP subject. ok is false
// when the value cannot be a stored subject (empty or too long); readers treat
// that as "no signals" and writers skip the signal.
func NormalizeRiskSubjectValue(subjectType, value string) (string, bool) {
	value = strings.TrimSpace(value)
	if subjectType == RiskSubjectTypeIP {
		if address, err := netip.ParseAddr(value); err == nil {
			value = address.Unmap().String()
		}
	}
	if value == "" || len(value) > MaxRiskSubjectValueBytes {
		return "", false
	}
	return value, true
}

// RiskSignalAggregate is the unexpired total for one signal name on a subject.
type RiskSignalAggregate struct {
	Name        string
	TotalWeight int64
	Count       int64
}

// RiskSignalSummary is every unexpired signal on one subject at one instant,
// grouped by signal name.
type RiskSignalSummary struct {
	Signals []RiskSignalAggregate
}

func (s RiskSignalSummary) TotalWeight() int64 {
	var total int64
	for _, item := range s.Signals {
		total += item.TotalWeight
	}
	return total
}

func (s RiskSignalSummary) Count() int64 {
	var total int64
	for _, item := range s.Signals {
		total += item.Count
	}
	return total
}

func (s RiskSignalSummary) Has(name string) bool {
	for _, item := range s.Signals {
		if item.Name == name && item.Count > 0 {
			return true
		}
	}
	return false
}
