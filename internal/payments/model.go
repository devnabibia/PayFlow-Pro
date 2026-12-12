// Package payments is the heart of PayFlow: the payment state machine, creation
// with idempotency, provider callbacks, and the background workers.
package payments

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type Status string

const (
	StatusPending    Status = "pending"    // accepted, not yet sent to the provider
	StatusProcessing Status = "processing" // provider has it; waiting for the result
	StatusSucceeded  Status = "succeeded"
	StatusFailed     Status = "failed"
	StatusReversed   Status = "reversed"
)

type Kind string

const (
	KindCollection Kind = "collection" // customer pays the merchant (M-Pesa STK push, bank)
	KindPayout     Kind = "payout"     // merchant pays out to a bank account / phone
	KindRefund     Kind = "refund"     // money returned to the original payer (a payout linked to its parent)
)

// Origin says who created a payment.
const (
	OriginAPI           = "api"
	OriginAutoDuplicate = "auto_duplicate" // automatic refund of a duplicate customer payment
	OriginSettlement    = "settlement"     // scheduled payout of the merchant's balance
)

var (
	ErrValidation        = errors.New("validation failed")
	ErrNotFound          = errors.New("payment not found")
	ErrUnknownPayment    = errors.New("no payment matches provider reference")
	ErrInvalidTransition = errors.New("invalid state transition")
	ErrConflict          = errors.New("payment changed concurrently")
	ErrNotReversible     = errors.New("payment cannot be reversed")
	ErrMerchantNotActive = errors.New("merchant is not active")
	ErrNotRefundable     = errors.New("payment cannot be refunded")
	ErrRefundExceeds     = errors.New("refund exceeds the refundable amount")
	ErrRiskBlocked       = errors.New("blocked by transaction monitoring")
	ErrUnknownProvider   = errors.New("unknown provider")
)

// ValidationError is a client-correctable problem with a request.
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }
func (e *ValidationError) Unwrap() error { return ErrValidation }

func invalid(format string, a ...any) error { return &ValidationError{Msg: fmt.Sprintf(format, a...)} }

type Payment struct {
	ID              string     `json:"id"`
	MerchantID      string     `json:"merchant_id"`
	Kind            Kind       `json:"kind"`
	Provider        string     `json:"provider"`
	Amount          int64      `json:"amount"` // minor units
	Fee             int64      `json:"fee"`
	Currency        string     `json:"currency"`
	Destination     string     `json:"destination"`
	Reference       string     `json:"reference"`
	Description     string     `json:"description"`
	Status          Status     `json:"status"`
	ProviderRef     *string    `json:"provider_ref,omitempty"`
	ProviderReceipt *string    `json:"provider_receipt,omitempty"`
	FailureReason   *string    `json:"failure_reason,omitempty"`
	Attempts        int        `json:"-"`
	SettledAt       *time.Time `json:"settled_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	ParentPaymentID *string    `json:"parent_payment_id,omitempty"` // refunds: the payment being refunded
	RefundedAmount  int64      `json:"refunded_amount"`             // collections: refunded or being refunded
	PlanID          *string    `json:"plan_id,omitempty"`           // plan whose rule priced this payment
	Origin          string     `json:"origin"`
}

const paymentCols = `id, merchant_id, kind, provider, amount, fee, currency, destination, reference,
	description, status, provider_ref, provider_receipt, failure_reason, attempts, settled_at, created_at, updated_at,
	parent_payment_id, refunded_amount, plan_id, origin`

type scanner interface{ Scan(dest ...any) error }

func scanPayment(r scanner) (*Payment, error) {
	var p Payment
	var ref, receipt, reason, parent, plan sql.NullString
	var settled sql.NullTime
	if err := r.Scan(&p.ID, &p.MerchantID, &p.Kind, &p.Provider, &p.Amount, &p.Fee, &p.Currency,
		&p.Destination, &p.Reference, &p.Description, &p.Status, &ref, &receipt, &reason,
		&p.Attempts, &settled, &p.CreatedAt, &p.UpdatedAt, &parent, &p.RefundedAmount, &plan, &p.Origin); err != nil {
		return nil, err
	}
	if ref.Valid {
		p.ProviderRef = &ref.String
	}
	if receipt.Valid {
		p.ProviderReceipt = &receipt.String
	}
	if reason.Valid {
		p.FailureReason = &reason.String
	}
	if settled.Valid {
		p.SettledAt = &settled.Time
	}
	if parent.Valid {
		p.ParentPaymentID = &parent.String
	}
	if plan.Valid {
		p.PlanID = &plan.String
	}
	return &p, nil
}

// Event is one entry in a payment's audit trail.
type Event struct {
	From      *string   `json:"from,omitempty"`
	To        string    `json:"to"`
	Reason    string    `json:"reason,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}
