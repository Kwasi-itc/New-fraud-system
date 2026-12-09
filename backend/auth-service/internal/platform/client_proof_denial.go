package platform

import (
	"errors"
	"time"

	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/golang-jwt/jwt/v5"
)

// Reasons a client_credentials exchange is denied. They are logged by the
// token endpoint for operators only; every one of them answers the client
// with the same 401 invalid_client, so the response is no oracle.
const (
	denyTokenEndpointNotConfigured = "token_endpoint_not_configured"
	denyInvalidClientID            = "invalid_client_id"
	denyAudienceMismatch           = "audience_mismatch"
	denyAssertionMalformed         = "assertion_malformed"
	denyAssertionKidInvalid        = "assertion_kid_invalid"
	denyUnknownOrInactiveClient    = "unknown_or_inactive_client"
	denyUnknownOrInactiveKey       = "unknown_or_inactive_key"
	denyAssertionNotYetValid       = "assertion_not_yet_valid"
	denyAssertionExpired           = "assertion_expired"
	denyAssertionInvalid           = "assertion_invalid"
	denyAssertionReplayed          = "assertion_replayed"
)

// clientProofDenied is an ExchangeClientProof denial with its reason. It
// unwraps to ErrDenied, so callers keep matching errors.Is(err, ErrDenied).
type clientProofDenied struct {
	reason string
	// clockOffsetSeconds estimates the client's clock offset (assertion iat
	// minus server time) for the time-window reasons; nil otherwise.
	clockOffsetSeconds *int64
}

func (e *clientProofDenied) Error() string { return "client proof denied: " + e.reason }
func (e *clientProofDenied) Unwrap() error { return ErrDenied }

func denyClientProof(reason string) error { return &clientProofDenied{reason: reason} }

// clientProofDenial returns the denial reason and clock offset of err, if err
// is a client proof denial.
func clientProofDenial(err error) (reason string, clockOffsetSeconds *int64, ok bool) {
	var denied *clientProofDenied
	if !errors.As(err, &denied) {
		return "", nil, false
	}
	return denied.reason, denied.clockOffsetSeconds, true
}

// classifyAssertionFailure labels a client assertion that failed
// verification, using its UNVERIFIED claims. It is only called after
// auth.VerifyClientAssertion rejected the assertion, so the claims decide the
// log label and never whether the assertion is accepted. A time-window failure
// beyond the leeway is the typical symptom of client clock skew; the offset is
// iat minus server time (positive: client clock ahead).
func classifyAssertionFailure(unverified *jwt.RegisteredClaims, now time.Time) error {
	if unverified == nil || unverified.IssuedAt == nil || unverified.ExpiresAt == nil {
		return denyClientProof(denyAssertionInvalid)
	}
	offset := int64(unverified.IssuedAt.Sub(now).Round(time.Second) / time.Second)
	switch {
	case unverified.IssuedAt.After(now.Add(auth.ClockLeeway)):
		return &clientProofDenied{reason: denyAssertionNotYetValid, clockOffsetSeconds: &offset}
	case unverified.ExpiresAt.Before(now.Add(-auth.ClockLeeway)):
		return &clientProofDenied{reason: denyAssertionExpired, clockOffsetSeconds: &offset}
	default:
		return denyClientProof(denyAssertionInvalid)
	}
}
