package provider

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"
)

func TestParseDarajaCallbackSuccess(t *testing.T) {
	body := []byte(`{"Body":{"stkCallback":{"MerchantRequestID":"29115-34620561-1","CheckoutRequestID":"ws_CO_191220191020363925",
	"ResultCode":0,"ResultDesc":"The service request is processed successfully.",
	"CallbackMetadata":{"Item":[{"Name":"Amount","Value":1500.50},{"Name":"MpesaReceiptNumber","Value":"NLJ7RT61SV"},
	{"Name":"TransactionDate","Value":20191219102115},{"Name":"PhoneNumber","Value":254708374149}]}}}}`)
	cb, err := parseDarajaCallback(body)
	if err != nil {
		t.Fatal(err)
	}
	if cb.Status != StatusSucceeded || cb.Ref != "ws_CO_191220191020363925" || cb.Receipt != "NLJ7RT61SV" {
		t.Errorf("unexpected callback: %+v", cb)
	}
	if cb.Amount != 150050 {
		t.Errorf("amount = %d minor units, want 150050 (KES 1500.50)", cb.Amount)
	}
}

func TestParseDarajaCallbackFailure(t *testing.T) {
	body := []byte(`{"Body":{"stkCallback":{"MerchantRequestID":"1","CheckoutRequestID":"ws_CO_1","ResultCode":1032,"ResultDesc":"Request cancelled by user"}}}`)
	cb, err := parseDarajaCallback(body)
	if err != nil {
		t.Fatal(err)
	}
	if cb.Status != StatusFailed || cb.Reason == "" {
		t.Errorf("unexpected callback: %+v", cb)
	}
}

func TestParseDarajaCallbackInvalid(t *testing.T) {
	for _, b := range []string{`not json`, `{}`, `{"Body":{"stkCallback":{"ResultCode":0}}}`} {
		if _, err := parseDarajaCallback([]byte(b)); err == nil {
			t.Errorf("%q should be rejected", b)
		}
	}
}

func TestMPesaValidate(t *testing.T) {
	m := NewMPesa(MPesaConfig{})
	ok := func(kind string, amt int64, dest string) bool { return m.Validate(kind, amt, dest) == nil }
	if !ok("collection", 150000, "254712345678") {
		t.Error("valid request rejected")
	}
	if ok("payout", 150000, "254712345678") {
		t.Error("payouts must be rejected")
	}
	if ok("collection", 150050, "254712345678") {
		t.Error("fractional shillings must be rejected")
	}
	if ok("collection", 150000, "0712345678") {
		t.Error("non-254 msisdn must be rejected")
	}
	if ok("collection", 99, "254712345678") || ok("collection", 25_000_100, "254712345678") {
		t.Error("out-of-range amounts must be rejected")
	}
}

// 9999 must be immune to the random failure knobs so demos are deterministic.
func TestSim_9999IsAlwaysSuccessful(t *testing.T) {
	cfg := SimConfig{FailRate: 1, DropRate: 1, DuplicateRate: 1} // everything random would fail
	for _, name := range []string{"mpesa", "bank"} {
		s := NewSim(name, cfg, "") // no callback URL: we only inspect the outcome
		dest := "254712349999"
		if name == "bank" {
			dest = "123456789999"
		}
		for i := 0; i < 50; i++ {
			res, err := s.Collect(context.Background(), InitRequest{PaymentID: fmt.Sprint(i), Amount: 100000, Currency: "KES", Destination: dest})
			if err != nil {
				t.Fatal(err)
			}
			st, _ := s.Status(context.Background(), res.Ref)
			if st.Status != StatusSucceeded {
				t.Fatalf("%s #%d: %v, want succeeded despite FailRate=1", name, i, st.Status)
			}
		}
	}
	// ...whereas an ordinary number does fail under FailRate=1
	s := NewSim("bank", cfg, "")
	res, _ := s.Collect(context.Background(), InitRequest{PaymentID: "x", Amount: 100000, Currency: "KES", Destination: "123456785555"})
	if st, _ := s.Status(context.Background(), res.Ref); st.Status != StatusFailed {
		t.Errorf("control: ordinary destination should fail at FailRate=1, got %v", st.Status)
	}
}

func TestParseDarajaResult_B2C(t *testing.T) {
	ok := []byte(`{"Result":{"ResultType":0,"ResultCode":0,"ResultDesc":"The service request is processed successfully.",
	  "OriginatorConversationID":"11111111-2222-3333-4444-555555555555","ConversationID":"AG_1","TransactionID":"NLJ7RT61SV",
	  "ResultParameters":{"ResultParameter":[{"Key":"TransactionAmount","Value":2500},{"Key":"TransactionReceipt","Value":"NLJ7RT61SV"}]}}}`)
	cb, err := parseDarajaCallback(ok)
	if err != nil || cb.Status != StatusSucceeded || cb.Ref != "11111111-2222-3333-4444-555555555555" || cb.Receipt != "NLJ7RT61SV" || cb.Amount != 250000 {
		t.Fatalf("success: %+v %v", cb, err)
	}
	fail, err := parseDarajaCallback([]byte(`{"Result":{"ResultType":0,"ResultCode":2001,"ResultDesc":"The initiator information is invalid.","OriginatorConversationID":"abc"}}`))
	if err != nil || fail.Status != StatusFailed || !strings.Contains(fail.Reason, "2001") {
		t.Fatalf("failure: %+v %v", fail, err)
	}
	if _, err := parseDarajaCallback([]byte(`{"Result":{"ResultCode":0}}`)); err == nil {
		t.Error("a Result with no OriginatorConversationID cannot be matched and must be rejected")
	}
	// the same endpoint still understands STK callbacks
	stk, err := parseDarajaCallback([]byte(`{"Body":{"stkCallback":{"CheckoutRequestID":"ws_CO_1","ResultCode":1032,"ResultDesc":"cancelled"}}}`))
	if err != nil || stk.Status != StatusFailed || stk.Ref != "ws_CO_1" {
		t.Errorf("stk callback regressed: %+v %v", stk, err)
	}
}

func testCertPEM(t *testing.T, key any, pub any) []byte {
	t.Helper()
	tpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "t"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestSecurityCredential(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cert := testCertPEM(t, key, &key.PublicKey)
	cred, err := securityCredential("Safaricom999!*!", cert)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(cred)
	if err != nil || len(raw) != 256 { // a 2048-bit RSA ciphertext
		t.Fatalf("credential is not a base64 RSA-2048 ciphertext (len %d, err %v)", len(raw), err)
	}
	plain, err := rsa.DecryptPKCS1v15(rand.Reader, key, raw)
	if err != nil || string(plain) != "Safaricom999!*!" {
		t.Errorf("round trip failed: %q %v", plain, err)
	}
	if cred2, _ := securityCredential("Safaricom999!*!", cert); cred2 == cred {
		t.Error("PKCS#1 v1.5 encryption is randomised: two encryptions must differ")
	}
	if _, err := securityCredential("x", []byte("not pem")); err == nil {
		t.Error("garbage certificate accepted")
	}
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if _, err := securityCredential("x", testCertPEM(t, ec, &ec.PublicKey)); err == nil {
		t.Error("a non-RSA certificate must be rejected, not crash")
	}
}

func TestMPesaValidate_PayoutNeedsB2CCredentialsAndRespectsLimits(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	plain := NewMPesa(MPesaConfig{})
	if err := plain.Validate("payout", 100000, "254712345678"); err == nil {
		t.Error("payouts must be refused up front when B2C is not configured")
	}
	b2c := NewMPesa(MPesaConfig{InitiatorName: "api", InitiatorPassword: "pw", CertPEM: testCertPEM(t, key, &key.PublicKey)})
	if err := b2c.Validate("payout", 100000, "254712345678"); err != nil {
		t.Errorf("valid B2C payout rejected: %v", err)
	}
	if b2c.Validate("payout", 15_000_100, "254712345678") == nil {
		t.Error("above KES 150,000 must be rejected for B2C")
	}
	if b2c.Validate("collection", 20_000_000, "254712345678") != nil {
		t.Error("collections may be up to KES 250,000")
	}
	if b2c.Validate("payout", 100050, "254712345678") == nil {
		t.Error("fractional shillings must be rejected")
	}
}
