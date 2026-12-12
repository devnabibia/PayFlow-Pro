package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// SimConfig controls the simulator's behaviour. Rates are probabilities in [0,1].
type SimConfig struct {
	MinDelay, MaxDelay time.Duration // delay before the callback is sent
	FailRate           float64       // customer/bank declines
	DuplicateRate      float64       // callback delivered more than once
	DropRate           float64       // callback never delivered (Status() must recover it)
}

// Sim is an in-memory payment rail that behaves like an asynchronous provider:
// it accepts a request, answers later via an HTTP callback, can duplicate or drop
// callbacks, and answers status queries. It stands in for the bank (always) and
// for M-Pesa when PROVIDER_MODE=sim.
//
// Deterministic outcomes are selected by the last four digits of the destination:
//
//	0001  rejected at initiation        1111  declined by customer/bank
//	2222  success, callback never sent  3333  success, callback sent three times
//	9999  always succeeds, one callback (use this for demos)
//	anything else: random according to SimConfig
type Sim struct {
	name        string
	cfg         SimConfig
	callbackURL string
	Log         *slog.Logger

	http *http.Client
	mu   sync.Mutex
	txs  map[string]*simTx
	byID map[string]string // payment id -> ref (bank only: client-reference idempotency)

	forceFailPayouts int // test hook: the next N payouts are declined regardless of destination
}

// ForceFailPayouts makes the next n payouts (and refunds) fail, whatever the destination.
func (s *Sim) ForceFailPayouts(n int) {
	s.mu.Lock()
	s.forceFailPayouts = n
	s.mu.Unlock()
}

type simTx struct {
	ref, kind, currency, dest string
	amount                    int64
	outcome                   TxStatus
	receipt, reason           string
	createdAt, doneAt         time.Time
	// statement tampering, used to demonstrate reconciliation
	stmtAmount int64
	stmtDrop   bool
	stmtDup    bool
}

func NewSim(name string, cfg SimConfig, callbackURL string) *Sim {
	return &Sim{
		name: name, cfg: cfg, callbackURL: callbackURL,
		Log:  slog.Default(),
		http: &http.Client{Timeout: 5 * time.Second},
		txs:  map[string]*simTx{}, byID: map[string]string{},
	}
}

func (s *Sim) Name() string { return s.name }

// IdempotentInitiation: the simulated bank honours our payment id as a client reference.
func (s *Sim) IdempotentInitiation() bool { return s.name == "bank" }

var bankAcctRe = regexp.MustCompile(`^[0-9]{6,20}$`)

func (s *Sim) Validate(kind string, amount int64, dest string) error {
	if s.name == "mpesa" {
		return validateMPesa(kind, amount, dest)
	}
	if kind != "collection" && kind != "payout" {
		return validationErr("unsupported kind %q", kind)
	}
	if !bankAcctRe.MatchString(dest) {
		return validationErr("destination must be a 6-20 digit bank account number")
	}
	if amount < 100 || amount > 1_000_000_000 {
		return validationErr("amount out of range")
	}
	return nil
}

func (s *Sim) Collect(_ context.Context, r InitRequest) (InitResult, error) {
	return s.initiate("collection", r)
}

func (s *Sim) Payout(_ context.Context, r InitRequest) (InitResult, error) {
	return s.initiate("payout", r)
}

func (s *Sim) initiate(kind string, r InitRequest) (InitResult, error) {
	tail := r.Destination[max(0, len(r.Destination)-4):]
	if tail == "0001" {
		return InitResult{}, &RejectedError{Reason: "account closed or invalid"}
	}

	s.mu.Lock()
	if s.name == "bank" { // banks honour the client reference: same payment id => same transaction
		if ref, ok := s.byID[r.PaymentID]; ok {
			s.mu.Unlock()
			return InitResult{Ref: ref}, nil
		}
	}
	tx := &simTx{
		ref: s.refFor(kind, r.PaymentID), kind: kind, currency: r.Currency, dest: r.Destination,
		amount: r.Amount, createdAt: time.Now(), outcome: StatusSucceeded,
	}
	delay := s.cfg.MinDelay
	if s.cfg.MaxDelay > s.cfg.MinDelay {
		delay += time.Duration(rand.Int63n(int64(s.cfg.MaxDelay - s.cfg.MinDelay)))
	}
	tx.doneAt = tx.createdAt.Add(delay)

	sends, drop := 1, false
	switch tail {
	case "1111":
		tx.outcome = StatusFailed
	case "2222":
		drop = true
	case "3333":
		sends = 3
	case "9999":
		// deterministic happy path: succeeds, exactly one callback, no random failure
	default:
		if rand.Float64() < s.cfg.FailRate {
			tx.outcome = StatusFailed
		}
		if rand.Float64() < s.cfg.DropRate {
			drop = true
		}
		if rand.Float64() < s.cfg.DuplicateRate {
			sends = 2
		}
	}
	if kind == "payout" && s.forceFailPayouts > 0 {
		s.forceFailPayouts--
		tx.outcome = StatusFailed
	}
	if tx.outcome == StatusSucceeded {
		tx.receipt = s.newReceipt()
	} else if s.name == "mpesa" {
		tx.reason = "1: The balance is insufficient for the transaction"
	} else {
		tx.reason = "INSUFFICIENT_FUNDS"
	}
	s.txs[tx.ref] = tx
	if s.name == "bank" {
		s.byID[r.PaymentID] = tx.ref
	}
	s.mu.Unlock()

	if !drop && s.callbackURL != "" {
		time.AfterFunc(delay, func() {
			for i := 0; i < sends; i++ {
				s.sendCallback(tx)
				if i < sends-1 {
					time.Sleep(50 * time.Millisecond)
				}
			}
		})
	}
	return InitResult{Ref: tx.ref}, nil
}

// refFor mirrors the real rails: Daraja B2C is matched on the OriginatorConversationID we
// supply (our payment id); everything else gets a provider-generated reference.
func (s *Sim) refFor(kind, paymentID string) string {
	if s.name == "mpesa" && kind == "payout" && paymentID != "" {
		return paymentID
	}
	return s.newRef()
}

func (s *Sim) newRef() string {
	if s.name == "mpesa" {
		return "ws_CO_" + randString(18, "0123456789")
	}
	return "BNK" + randString(12, "0123456789ABCDEF")
}

func (s *Sim) newReceipt() string {
	if s.name == "mpesa" {
		return randString(10, "ABCDEFGHJKLMNPQRSTUVWXYZ0123456789")
	}
	return "TRF" + randString(9, "0123456789")
}

func (s *Sim) sendCallback(tx *simTx) {
	body := s.callbackBody(tx)
	resp, err := s.http.Post(s.callbackURL, "application/json", bytes.NewReader(body))
	if err != nil {
		s.Log.Warn("sim callback failed", "provider", s.name, "ref", tx.ref, "err", err)
		return
	}
	resp.Body.Close()
}

func (s *Sim) callbackBody(tx *simTx) []byte {
	if s.name == "mpesa" && tx.kind == "payout" { // Daraja B2C "Result" callback
		res := map[string]any{"ResultType": 0, "OriginatorConversationID": tx.ref, "ConversationID": "AG_" + tx.ref[:8]}
		if tx.outcome == StatusSucceeded {
			res["ResultCode"], res["ResultDesc"], res["TransactionID"] = 0, "The service request is processed successfully.", tx.receipt
			res["ResultParameters"] = map[string]any{"ResultParameter": []map[string]any{
				{"Key": "TransactionAmount", "Value": float64(tx.amount) / 100},
				{"Key": "TransactionReceipt", "Value": tx.receipt},
				{"Key": "ReceiverPartyPublicName", "Value": tx.dest + " - Customer"},
			}}
		} else {
			res["ResultCode"], res["ResultDesc"] = 1, "The balance is insufficient for the transaction"
		}
		b, _ := json.Marshal(map[string]any{"Result": res})
		return b
	}
	if s.name == "mpesa" {
		stk := map[string]any{
			"MerchantRequestID": "sim-" + tx.ref[len(tx.ref)-6:],
			"CheckoutRequestID": tx.ref,
		}
		if tx.outcome == StatusSucceeded {
			stk["ResultCode"] = 0
			stk["ResultDesc"] = "The service request is processed successfully."
			stk["CallbackMetadata"] = map[string]any{"Item": []map[string]any{
				{"Name": "Amount", "Value": float64(tx.amount) / 100},
				{"Name": "MpesaReceiptNumber", "Value": tx.receipt},
				{"Name": "TransactionDate", "Value": tx.doneAt.Format("20060102150405")},
				{"Name": "PhoneNumber", "Value": tx.dest},
			}}
		} else {
			stk["ResultCode"] = 1
			stk["ResultDesc"] = strings.TrimPrefix(tx.reason, "1: ")
		}
		b, _ := json.Marshal(map[string]any{"Body": map[string]any{"stkCallback": stk}})
		return b
	}
	status := "SUCCESS"
	if tx.outcome == StatusFailed {
		status = "FAILED"
	}
	b, _ := json.Marshal(bankCallback{
		Event: "transfer.completed", TransactionRef: tx.ref, Status: status,
		Amount: tx.amount, Receipt: tx.receipt, Reason: tx.reason,
	})
	return b
}

type bankCallback struct {
	Event          string `json:"event"`
	TransactionRef string `json:"transaction_ref"`
	Status         string `json:"status"` // SUCCESS | FAILED
	Amount         int64  `json:"amount"` // minor units
	Receipt        string `json:"bank_receipt,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

func (s *Sim) ParseCallback(body []byte) (Callback, error) {
	if s.name == "mpesa" {
		return parseDarajaCallback(body)
	}
	var b bankCallback
	if err := json.Unmarshal(body, &b); err != nil {
		return Callback{}, fmt.Errorf("invalid bank callback: %w", err)
	}
	if b.TransactionRef == "" {
		return Callback{}, fmt.Errorf("invalid bank callback: missing transaction_ref")
	}
	cb := Callback{Ref: b.TransactionRef, Receipt: b.Receipt, Amount: b.Amount, Reason: b.Reason}
	switch b.Status {
	case "SUCCESS":
		cb.Status = StatusSucceeded
	case "FAILED":
		cb.Status = StatusFailed
	default:
		return Callback{}, fmt.Errorf("invalid bank callback: unknown status %q", b.Status)
	}
	return cb, nil
}

func (s *Sim) Status(_ context.Context, ref string) (StatusResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, ok := s.txs[ref]
	if !ok {
		return StatusResult{Status: StatusUnknown}, nil
	}
	if time.Now().Before(tx.doneAt) {
		return StatusResult{Status: StatusPending}, nil
	}
	if s.name == "mpesa" { // like Daraja's query API: no receipt, no amount
		return StatusResult{Status: tx.outcome, Reason: tx.reason}, nil
	}
	return StatusResult{Status: tx.outcome, Receipt: tx.receipt, Amount: tx.amount, Reason: tx.reason}, nil
}

// FetchStatement implements StatementFetcher: every completed, successful
// transaction in [from,to), honouring any Tamper() adjustments.
func (s *Sim) FetchStatement(_ context.Context, from, to time.Time) ([]StatementLine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []StatementLine
	for _, tx := range s.txs {
		if tx.outcome != StatusSucceeded || tx.doneAt.After(time.Now()) || tx.stmtDrop {
			continue
		}
		if tx.doneAt.Before(from) || !tx.doneAt.Before(to) {
			continue
		}
		amt := tx.amount
		if tx.stmtAmount != 0 {
			amt = tx.stmtAmount
		}
		line := StatementLine{Ref: tx.ref, Receipt: tx.receipt, Amount: amt, Currency: tx.currency, OccurredAt: tx.doneAt}
		out = append(out, line)
		if tx.stmtDup {
			out = append(out, line)
		}
	}
	return out, nil
}

// Tamper corrupts how a transaction appears on the provider's statement so that
// reconciliation has something to find. mode: "amount" | "drop" | "dup".
func (s *Sim) Tamper(ref, mode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, ok := s.txs[ref]
	if !ok {
		return fmt.Errorf("unknown ref %s", ref)
	}
	switch mode {
	case "amount":
		tx.stmtAmount = tx.amount + 100
	case "drop":
		tx.stmtDrop = true
	case "dup":
		tx.stmtDup = true
	default:
		return fmt.Errorf("unknown mode %q", mode)
	}
	return nil
}

func randString(n int, alphabet string) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[rand.Intn(len(alphabet))]
	}
	return string(b)
}
