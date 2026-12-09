package adaptation

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Filter struct {
	Kind, RunID, ProposalID, ObservationID, EvidenceID string
	Limit                                              int
	After                                              int64
	Values                                             url.Values
	Cursor                                             *Cursor
}
type Cursor struct {
	At             time.Time `json:"at"`
	ID             string    `json:"id"`
	Observation    string    `json:"observation,omitempty"`
	Scope          string    `json:"scope"`
	ConfidenceRank *int      `json:"confidence_rank,omitempty"`
}

func ConfidenceRank(confidence string) int {
	switch confidence {
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

type Page struct {
	Items      []json.RawMessage `json:"items"`
	Pagination Pagination        `json:"pagination"`
}
type Pagination struct {
	NextCursor string `json:"next_cursor,omitempty"`
	HasMore    bool   `json:"has_more"`
}
type Error struct {
	Status        int
	Code, Message string
	// Details, when set, is a JSON-serializable structured explanation
	// (for example per-feature validation findings); safe for the caller.
	Details any
}

func (e *Error) Error() string { return e.Message }
func Invalid(message string) error {
	return &Error{Status: 400, Code: "invalid_request", Message: message}
}
func Conflict(message string) error {
	return &Error{Status: 409, Code: "review_conflict", Message: message}
}
func NotFound() error {
	return &Error{Status: 404, Code: "not_found", Message: "AI Assist resource not found."}
}
func Scope(tenant, kind string, v url.Values) string {
	c := url.Values{}
	for k, values := range v {
		if k != "cursor" {
			c[k] = values
		}
	}
	h := sha256.Sum256([]byte(tenant + "|" + kind + "|" + c.Encode()))
	return hex.EncodeToString(h[:])
}
func ParseFilter(tenant, kind string, v url.Values) (Filter, error) {
	f := Filter{Kind: kind, Values: v, Limit: 25}
	if kind == "observations" && v.Get("order") != "" && v.Get("order") != "confidence_desc" {
		return f, Invalid("Invalid observation order.")
	}
	if (v.Get("entity_id") == "") != (v.Get("entity_type") == "") {
		return f, Invalid("Entity type and ID must be provided together.")
	}
	if value := v.Get("limit"); value != "" {
		n, e := strconv.Atoi(value)
		if e != nil || n < 1 || n > 100 {
			return f, Invalid("Limit must be between 1 and 100.")
		}
		f.Limit = n
	}
	if value := v.Get("after_sequence"); value != "" {
		n, e := strconv.ParseInt(value, 10, 64)
		if e != nil || n < 0 {
			return f, Invalid("Invalid event sequence.")
		}
		f.After = n
	}
	for _, key := range []string{"from", "to"} {
		if value := v.Get(key); value != "" {
			if _, e := time.Parse(time.RFC3339, value); e != nil {
				return f, Invalid("Dates must be RFC3339 timestamps.")
			}
		}
	}
	if v.Get("from") != "" && v.Get("to") != "" {
		a, _ := time.Parse(time.RFC3339, v.Get("from"))
		b, _ := time.Parse(time.RFC3339, v.Get("to"))
		if !a.Before(b) {
			return f, Invalid("From must precede to.")
		}
	}
	if raw := v.Get("cursor"); raw != "" {
		if len(raw) > 3000 {
			return f, Invalid("Invalid cursor.")
		}
		data, e := base64.RawURLEncoding.DecodeString(raw)
		if e != nil {
			return f, Invalid("Invalid cursor.")
		}
		var c Cursor
		if json.Unmarshal(data, &c) != nil || c.Scope != Scope(tenant, kind, v) || c.At.IsZero() || c.ID == "" {
			return f, Invalid("Cursor does not match these filters.")
		}
		if _, e := uuid.Parse(c.ID); e != nil {
			return f, Invalid("Invalid cursor identity.")
		}
		if kind == "observations" && v.Get("order") == "confidence_desc" &&
			(c.ConfidenceRank == nil || *c.ConfidenceRank < 0 || *c.ConfidenceRank > 3 || c.Observation == "") {
			return f, Invalid("Invalid observation confidence cursor.")
		}
		f.Cursor = &c
	}
	return f, nil
}
func EncodeCursor(c Cursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

type Reader interface {
	List(context.Context, string, Filter) (Page, error)
	Detail(context.Context, string, Filter) (json.RawMessage, error)
}
type Command struct {
	Revision              int    `json:"revision"`
	ExpectedReviewVersion int    `json:"expected_review_version"`
	Action                string `json:"action,omitempty"`
	ReasonCode            string `json:"reason_code,omitempty"`
	Explanation           string `json:"explanation,omitempty"`
}

func (c Command) Validate(approve bool) error {
	if c.Revision < 1 || c.ExpectedReviewVersion < 0 {
		return Invalid("Revision and review version are required.")
	}
	if approve {
		if c.Action != "" || c.ReasonCode != "" || c.Explanation != "" {
			return Invalid("Approval accepts only revision and review version.")
		}
	} else {
		if c.Action != "reject" && c.Action != "request_revision" {
			return Invalid("Unsupported feedback action.")
		}
		if len(strings.TrimSpace(c.ReasonCode)) == 0 || len(c.ReasonCode) > 100 || len(strings.TrimSpace(c.Explanation)) == 0 || len(c.Explanation) > 10000 {
			return Invalid("A reason and explanation (up to 10000 bytes) are required.")
		}
	}
	return nil
}
func HashCommand(proposal string, c Command, approve bool) string {
	b, _ := json.Marshal(struct {
		Proposal string
		Command  Command
		Approve  bool
	}{proposal, c, approve})
	h := sha256.Sum256(b)
	return fmt.Sprintf("%x", h)
}
