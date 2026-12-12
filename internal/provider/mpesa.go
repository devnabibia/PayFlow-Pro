package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MPesaConfig holds Safaricom Daraja credentials. Defaults target the sandbox
// (shortcode 174379 with the public sandbox passkey from the Daraja portal).
type MPesaConfig struct {
	BaseURL        string
	ConsumerKey    string
	ConsumerSecret string
	ShortCode      string
	PassKey        string
	CallbackURL    string
	Timeout        time.Duration // per-request HTTP timeout (default 15s)

	// B2C (payouts and refunds to a customer's M-Pesa number). All four are needed.
	InitiatorName     string
	InitiatorPassword string
	CertPEM           []byte // Safaricom's public X.509 certificate for the environment (sandbox/production)
	ResultURL         string // defaults to CallbackURL
}

// MPesa implements STK Push (Lipa na M-Pesa Online) collections against Daraja.
// Payouts (B2C) need Safaricom's X.509 certificate to encrypt the initiator
// password, so they're intentionally left to the bank adapter in this project.
type MPesa struct {
	cfg  MPesaConfig
	http *http.Client

	mu    sync.Mutex
	token string
	exp   time.Time
}

func NewMPesa(cfg MPesaConfig) *MPesa {
	if cfg.Timeout == 0 {
		cfg.Timeout = 15 * time.Second
	}
	return &MPesa{cfg: cfg, http: &http.Client{Timeout: cfg.Timeout}}
}

// classifyNetErr separates "never connected" (safe to retry) from everything else
// (the request may have been delivered, so the outcome is unknown).
func classifyNetErr(err error) error {
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Op == "dial" {
		return err
	}
	return &AmbiguousError{Err: err}
}

func (m *MPesa) Name() string { return "mpesa" }

var msisdnRe = regexp.MustCompile(`^254[17]\d{8}$`)

func (m *MPesa) b2cConfigured() bool {
	return m.cfg.InitiatorName != "" && m.cfg.InitiatorPassword != "" && len(m.cfg.CertPEM) > 0
}

func (m *MPesa) Validate(kind string, amount int64, dest string) error {
	if kind == "payout" && !m.b2cConfigured() {
		return validationErr("mpesa payouts and refunds need B2C credentials (MPESA_INITIATOR_NAME, MPESA_INITIATOR_PASSWORD, MPESA_CERT_PATH)")
	}
	return validateMPesa(kind, amount, dest)
}

func validateMPesa(kind string, amount int64, dest string) error {
	if kind != "collection" && kind != "payout" {
		return validationErr("mpesa supports collections and payouts only")
	}
	if !msisdnRe.MatchString(dest) {
		return validationErr("destination must be a Kenyan MSISDN in 2547XXXXXXXX / 2541XXXXXXXX format")
	}
	if amount%100 != 0 {
		return validationErr("mpesa amounts must be whole shillings (multiple of 100 minor units)")
	}
	max := int64(25_000_000) // KES 250,000 per STK push
	if kind == "payout" {
		max = 15_000_000 // KES 150,000 per B2C payment
	}
	if amount < 100 || amount > max {
		return validationErr("mpesa %s amount must be between KES 1 and KES %d", kind, max/100)
	}
	return nil
}

// securityCredential builds Daraja's SecurityCredential: the initiator password encrypted
// with Safaricom's public certificate (RSA, PKCS#1 v1.5) and base64 encoded.
func securityCredential(password string, certPEM []byte) (string, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return "", errors.New("security credential: certificate is not valid PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("security credential: %w", err)
	}
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return "", errors.New("security credential: certificate does not hold an RSA key")
	}
	enc, err := rsa.EncryptPKCS1v15(rand.Reader, pub, []byte(password))
	if err != nil {
		return "", fmt.Errorf("security credential: %w", err)
	}
	return base64.StdEncoding.EncodeToString(enc), nil
}

func (m *MPesa) accessToken(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.token != "" && time.Now().Before(m.exp) {
		return m.token, nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, m.cfg.BaseURL+"/oauth/v1/generate?grant_type=client_credentials", nil)
	req.SetBasicAuth(m.cfg.ConsumerKey, m.cfg.ConsumerSecret)
	resp, err := m.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("daraja oauth: http %d: %s", resp.StatusCode, truncate(body))
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   string `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("daraja oauth: bad response: %s", truncate(body))
	}
	secs, _ := strconv.Atoi(out.ExpiresIn)
	if secs <= 0 {
		secs = 3500
	}
	m.token = out.AccessToken
	m.exp = time.Now().Add(time.Duration(secs-60) * time.Second)
	return m.token, nil
}

func (m *MPesa) stkPassword() (password, timestamp string) {
	ts := time.Now().In(time.FixedZone("EAT", 3*3600)).Format("20060102150405")
	return base64.StdEncoding.EncodeToString([]byte(m.cfg.ShortCode + m.cfg.PassKey + ts)), ts
}

// post sends a JSON request. If Daraja answers 401 (token revoked or expired before
// its stated lifetime) the cached token is dropped and the call is retried once with
// a fresh one. Classifying the HTTP status is left to the caller.
func (m *MPesa) post(ctx context.Context, path string, payload any, out any) (status int, raw []byte, err error) {
	b, _ := json.Marshal(payload)
	for attempt := 0; ; attempt++ {
		tok, err := m.accessToken(ctx)
		if err != nil {
			return 0, nil, err
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, m.cfg.BaseURL+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := m.http.Do(req)
		if err != nil {
			return 0, nil, classifyNetErr(err)
		}
		raw, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			m.dropToken(tok)
			continue
		}
		if out != nil && resp.StatusCode == 200 {
			if err := json.Unmarshal(raw, out); err != nil {
				return resp.StatusCode, raw, err
			}
		}
		return resp.StatusCode, raw, nil
	}
}

// dropToken forgets tok if it is still the cached token.
func (m *MPesa) dropToken(tok string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.token == tok {
		m.token = ""
	}
}

func (m *MPesa) Collect(ctx context.Context, r InitRequest) (InitResult, error) {
	pw, ts := m.stkPassword()
	ref := r.Reference
	if ref == "" {
		ref = r.PaymentID
	}
	payload := map[string]any{
		"BusinessShortCode": m.cfg.ShortCode,
		"Password":          pw,
		"Timestamp":         ts,
		"TransactionType":   "CustomerPayBillOnline",
		"Amount":            r.Amount / 100,
		"PartyA":            r.Destination,
		"PartyB":            m.cfg.ShortCode,
		"PhoneNumber":       r.Destination,
		"CallBackURL":       m.cfg.CallbackURL,
		"AccountReference":  trunc(ref, 12),
		"TransactionDesc":   trunc(orDefault(r.Description, "Payment"), 13),
	}
	var out struct {
		CheckoutRequestID   string `json:"CheckoutRequestID"`
		ResponseCode        string `json:"ResponseCode"`
		ResponseDescription string `json:"ResponseDescription"`
	}
	status, raw, err := m.post(ctx, "/mpesa/stkpush/v1/processrequest", payload, &out)
	if err != nil {
		return InitResult{}, err // transient: network / parse
	}
	switch {
	case status == 200 && out.ResponseCode == "0" && out.CheckoutRequestID != "":
		return InitResult{Ref: out.CheckoutRequestID}, nil
	case status == 200:
		return InitResult{}, &RejectedError{Reason: out.ResponseDescription}
	case status == http.StatusUnauthorized, status == http.StatusRequestTimeout, status == http.StatusTooManyRequests:
		// Not a verdict on this payment: bad/revoked credentials or Daraja's spike arrest.
		// Retryable, so the payment stays pending instead of being failed for good.
		return InitResult{}, fmt.Errorf("daraja stkpush: http %d (retryable): %s", status, truncate(raw))
	case status >= 400 && status < 500:
		return InitResult{}, &RejectedError{Reason: fmt.Sprintf("http %d: %s", status, truncate(raw))}
	case status >= 500 && status != http.StatusServiceUnavailable:
		// 500/502/504: the gateway may have forwarded the request before failing.
		return InitResult{}, &AmbiguousError{Err: fmt.Errorf("daraja stkpush: http %d: %s", status, truncate(raw))}
	default:
		return InitResult{}, fmt.Errorf("daraja stkpush: http %d: %s", status, truncate(raw))
	}
}

// Payout sends money to a customer's M-Pesa number using Daraja B2C. We supply our payment id
// as the OriginatorConversationID, so the asynchronous Result callback can be matched back
// to the payment without waiting for a provider-generated id.
func (m *MPesa) Payout(ctx context.Context, r InitRequest) (InitResult, error) {
	if !m.b2cConfigured() {
		return InitResult{}, ErrUnsupported
	}
	cred, err := securityCredential(m.cfg.InitiatorPassword, m.cfg.CertPEM)
	if err != nil {
		return InitResult{}, &RejectedError{Reason: err.Error()} // a config problem, not transient
	}
	result := m.cfg.ResultURL
	if result == "" {
		result = m.cfg.CallbackURL
	}
	payload := map[string]any{
		"OriginatorConversationID": r.PaymentID,
		"InitiatorName":            m.cfg.InitiatorName,
		"SecurityCredential":       cred,
		"CommandID":                "BusinessPayment",
		"Amount":                   r.Amount / 100,
		"PartyA":                   m.cfg.ShortCode,
		"PartyB":                   r.Destination,
		"Remarks":                  trunc(orDefault(r.Description, "Payment"), 100),
		"QueueTimeOutURL":          result,
		"ResultURL":                result,
		"Occasion":                 trunc(r.Reference, 100),
	}
	var out struct {
		ConversationID           string `json:"ConversationID"`
		OriginatorConversationID string `json:"OriginatorConversationID"`
		ResponseCode             string `json:"ResponseCode"`
		ResponseDescription      string `json:"ResponseDescription"`
	}
	status, raw, err := m.post(ctx, "/mpesa/b2c/v3/paymentrequest", payload, &out)
	if err != nil {
		return InitResult{}, err
	}
	switch {
	case status == 200 && out.ResponseCode == "0":
		return InitResult{Ref: r.PaymentID}, nil
	case status == 200:
		return InitResult{}, &RejectedError{Reason: out.ResponseDescription}
	case status == http.StatusUnauthorized, status == http.StatusRequestTimeout, status == http.StatusTooManyRequests:
		return InitResult{}, fmt.Errorf("daraja b2c: http %d (retryable): %s", status, truncate(raw))
	case status >= 400 && status < 500:
		return InitResult{}, &RejectedError{Reason: fmt.Sprintf("http %d: %s", status, truncate(raw))}
	case status >= 500 && status != http.StatusServiceUnavailable:
		return InitResult{}, &AmbiguousError{Err: fmt.Errorf("daraja b2c: http %d: %s", status, truncate(raw))}
	default:
		return InitResult{}, fmt.Errorf("daraja b2c: http %d: %s", status, truncate(raw))
	}
}

// Status uses the STK Push Query API. It reports the final result code but, unlike
// the callback, not the receipt number or amount.
func (m *MPesa) Status(ctx context.Context, ref string) (StatusResult, error) {
	if !strings.HasPrefix(ref, "ws_CO_") {
		// B2C results arrive only by callback (Daraja's Transaction Status API is itself
		// asynchronous and is not used here). Stuck payments are flagged by the poller.
		return StatusResult{Status: StatusUnknown}, nil
	}
	pw, ts := m.stkPassword()
	payload := map[string]any{
		"BusinessShortCode": m.cfg.ShortCode, "Password": pw, "Timestamp": ts, "CheckoutRequestID": ref,
	}
	var out struct {
		ResultCode string `json:"ResultCode"`
		ResultDesc string `json:"ResultDesc"`
	}
	status, raw, err := m.post(ctx, "/mpesa/stkpushquery/v1/query", payload, &out)
	if err != nil {
		return StatusResult{}, err
	}
	if status == 200 {
		if out.ResultCode == "0" {
			return StatusResult{Status: StatusSucceeded}, nil
		}
		return StatusResult{Status: StatusFailed, Reason: out.ResultCode + ": " + out.ResultDesc}, nil
	}
	// Daraja answers 500 "The transaction is being processed" while the customer is deciding.
	if strings.Contains(string(raw), "being processed") {
		return StatusResult{Status: StatusPending}, nil
	}
	return StatusResult{}, fmt.Errorf("daraja query: http %d: %s", status, truncate(raw))
}

func (m *MPesa) ParseCallback(body []byte) (Callback, error) { return parseDarajaCallback(body) }

type darajaCallback struct {
	Body struct {
		STK struct {
			MerchantRequestID string `json:"MerchantRequestID"`
			CheckoutRequestID string `json:"CheckoutRequestID"`
			ResultCode        int    `json:"ResultCode"`
			ResultDesc        string `json:"ResultDesc"`
			CallbackMetadata  struct {
				Item []struct {
					Name  string          `json:"Name"`
					Value json.RawMessage `json:"Value"`
				} `json:"Item"`
			} `json:"CallbackMetadata"`
		} `json:"stkCallback"`
	} `json:"Body"`
}

func parseDarajaCallback(body []byte) (Callback, error) {
	var probe struct {
		Result *darajaResult `json:"Result"`
	}
	if err := json.Unmarshal(body, &probe); err == nil && probe.Result != nil {
		return parseDarajaResult(probe.Result)
	}
	var d darajaCallback
	if err := json.Unmarshal(body, &d); err != nil {
		return Callback{}, fmt.Errorf("invalid daraja callback: %w", err)
	}
	stk := d.Body.STK
	if stk.CheckoutRequestID == "" {
		return Callback{}, fmt.Errorf("invalid daraja callback: missing CheckoutRequestID")
	}
	cb := Callback{Ref: stk.CheckoutRequestID}
	if stk.ResultCode != 0 {
		cb.Status = StatusFailed
		cb.Reason = fmt.Sprintf("%d: %s", stk.ResultCode, stk.ResultDesc)
		return cb, nil
	}
	cb.Status = StatusSucceeded
	for _, it := range stk.CallbackMetadata.Item {
		switch it.Name {
		case "MpesaReceiptNumber":
			_ = json.Unmarshal(it.Value, &cb.Receipt)
		case "Amount":
			var f float64
			if json.Unmarshal(it.Value, &f) == nil {
				cb.Amount = int64(math.Round(f * 100))
			}
		}
	}
	return cb, nil
}

// darajaResult is the asynchronous B2C result (also used for the queue-timeout callback).
type darajaResult struct {
	ResultType               int    `json:"ResultType"`
	ResultCode               int    `json:"ResultCode"`
	ResultDesc               string `json:"ResultDesc"`
	OriginatorConversationID string `json:"OriginatorConversationID"`
	ConversationID           string `json:"ConversationID"`
	TransactionID            string `json:"TransactionID"`
	ResultParameters         struct {
		ResultParameter []struct {
			Key   string          `json:"Key"`
			Value json.RawMessage `json:"Value"`
		} `json:"ResultParameter"`
	} `json:"ResultParameters"`
}

func parseDarajaResult(r *darajaResult) (Callback, error) {
	if r.OriginatorConversationID == "" {
		return Callback{}, fmt.Errorf("invalid daraja result: missing OriginatorConversationID")
	}
	cb := Callback{Ref: r.OriginatorConversationID}
	if r.ResultCode != 0 {
		cb.Status = StatusFailed
		cb.Reason = fmt.Sprintf("%d: %s", r.ResultCode, r.ResultDesc)
		return cb, nil
	}
	cb.Status = StatusSucceeded
	cb.Receipt = r.TransactionID
	for _, p := range r.ResultParameters.ResultParameter {
		switch p.Key {
		case "TransactionAmount":
			var f float64
			if json.Unmarshal(p.Value, &f) == nil {
				cb.Amount = int64(math.Round(f * 100))
			}
		case "TransactionReceipt":
			var rc string
			if json.Unmarshal(p.Value, &rc) == nil && rc != "" {
				cb.Receipt = rc
			}
		}
	}
	return cb, nil
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func truncate(b []byte) string {
	if len(b) > 300 {
		b = b[:300]
	}
	return string(b)
}
