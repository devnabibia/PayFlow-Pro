// Package provider defines the adapter interface every payment rail implements.
// Adding a new rail (a real bank, Airtel Money, cards...) means writing one adapter.
package provider

import (
	"context"
	"errors"
	"fmt"
	"time"
)

type TxStatus string

const (
	StatusPending   TxStatus = "pending"   // provider has it, no final result yet
	StatusSucceeded TxStatus = "succeeded" // final
	StatusFailed    TxStatus = "failed"    // final
	StatusUnknown   TxStatus = "unknown"   // provider has no record (or can't tell)
)

// InitRequest is what we hand a provider to start a collection or payout.
// Amount is in minor units; adapters convert to whatever the rail expects.
type InitRequest struct {
	PaymentID   string // our id; use it as the provider-side reference where supported
	Amount      int64
	Currency    string
	Destination string // msisdn or bank account number
	Reference   string
	Description string
}

type InitResult struct {
	Ref string // provider's id for the transaction (e.g. Daraja CheckoutRequestID)
}

type StatusResult struct {
	Status  TxStatus
	Receipt string
	Amount  int64 // minor units; 0 if the provider's query API doesn't return it
	Reason  string
}

// Callback is a provider's asynchronous final result, parsed into a common shape.
type Callback struct {
	Ref     string
	Status  TxStatus
	Receipt string
	Amount  int64 // minor units; 0 if absent
	Reason  string
}

// RejectedError is a definitive refusal at initiation time: retrying cannot help.
type RejectedError struct{ Reason string }

func (e *RejectedError) Error() string { return "provider rejected request: " + e.Reason }

// AmbiguousError means the request may or may not have reached the provider (client
// timeout after the request was written, connection reset, a gateway 502/504...).
// Rails without client-side idempotency must NOT blindly retry these: a second STK
// push would prompt the customer twice.
type AmbiguousError struct{ Err error }

func (e *AmbiguousError) Error() string { return "outcome unknown: " + e.Err.Error() }
func (e *AmbiguousError) Unwrap() error { return e.Err }

// IdempotentInitiator is implemented by rails that de-duplicate on our payment id,
// making a retry after an ambiguous failure safe.
type IdempotentInitiator interface{ IdempotentInitiation() bool }

// ErrUnsupported is returned for operations a rail doesn't offer.
var ErrUnsupported = errors.New("operation not supported by provider")

// Provider is one payment rail.
type Provider interface {
	Name() string
	// Validate checks kind-specific rules (destination format, amount granularity).
	Validate(kind string, amount int64, destination string) error
	Collect(ctx context.Context, r InitRequest) (InitResult, error)
	Payout(ctx context.Context, r InitRequest) (InitResult, error)
	// Status asks the provider for the current state. Used as the fallback when a
	// callback never arrives.
	Status(ctx context.Context, ref string) (StatusResult, error)
	ParseCallback(body []byte) (Callback, error)
}

type StatementLine struct {
	Ref        string
	Receipt    string
	Amount     int64
	Currency   string
	OccurredAt time.Time
}

// StatementFetcher is implemented by rails that can export a statement via API.
// Others (e.g. M-Pesa) have statements uploaded through the admin API instead.
type StatementFetcher interface {
	FetchStatement(ctx context.Context, from, to time.Time) ([]StatementLine, error)
}

func validationErr(format string, a ...any) error { return fmt.Errorf(format, a...) }
