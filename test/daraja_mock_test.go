package test

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	b2cKeyOnce sync.Once
	b2cKey     *rsa.PrivateKey
	b2cCert    []byte
)

// testCert returns one RSA key and a self-signed certificate for it, standing in for
// Safaricom's public certificate (generated once: 2048-bit keygen is slow).
func testCert() (*rsa.PrivateKey, []byte) {
	b2cKeyOnce.Do(func() {
		b2cKey, _ = rsa.GenerateKey(rand.Reader, 2048)
		tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "mock-safaricom"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
		der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &b2cKey.PublicKey, b2cKey)
		b2cCert = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	})
	return b2cKey, b2cCert
}

// mockDaraja imitates the parts of Safaricom's Daraja API that PayFlow uses, following
// the documented request/response shapes and error behaviour:
//
//   - OAuth: GET /oauth/v1/generate (HTTP Basic), token with a string "expires_in"
//   - STK push: field validation (400 + errorCode), password = base64(shortcode+passkey+timestamp)
//   - STK query: HTTP 500 "The transaction is being processed" until the customer acts
//   - async callback in the Body.stkCallback shape, with CallbackMetadata items on success
//
// It is NOT Safaricom. It exists so the adapter's HTTP behaviour is exercised end to end.
// The destination's last four digits choose the customer's behaviour:
//
//	1111 insufficient funds (ResultCode 1)   4444 customer cancels (1032)
//	2222 success, callback never sent        3333 success, callback sent twice
//	6666 success, callback carries a wrong amount        anything else: success
type mockDaraja struct {
	srv                               *httptest.Server
	key, secret, shortcode, passkey   string
	tokenTTL                          time.Duration
	callbackDelay                     time.Duration
	mu                                sync.Mutex
	tokens                            map[string]time.Time
	nTok                              int
	oauthCalls, pushCalls, queryCalls int
	failNextPushes                    []int // HTTP statuses to return for the next push calls
	hangNext                          int   // next N pushes are ACCEPTED but answered only after hangFor
	hangFor                           time.Duration
	pushes                            []map[string]any
	queryPasswordsOK                  int
	txs                               map[string]*darajaTx
	initiator, initiatorPass          string
	certPEM                           []byte
	b2cKey                            *rsa.PrivateKey
	b2c                               []map[string]any
	b2cCalls                          int
	failB2CResults                    int
}

type darajaTx struct {
	id, phone, callbackURL string
	amount                 int
	code                   int
	desc, receipt          string
	doneAt                 time.Time
}

var daraja = struct{ phoneRe *regexp.Regexp }{regexp.MustCompile(`^254[17]\d{8}$`)}

func newMockDaraja(t *testing.T) *mockDaraja {
	m := &mockDaraja{
		key: "ck_test", secret: "cs_test", shortcode: "174379", passkey: "bfb279f9aa9bdbcf158e97dd71a467cd2e0c893059b10f78e6b72ada1ed2c919",
		tokenTTL: 3599 * time.Second, callbackDelay: 100 * time.Millisecond,
		tokens: map[string]time.Time{}, txs: map[string]*darajaTx{},
		initiator: "testapi", initiatorPass: "Safaricom999!*!",
	}
	m.b2cKey, m.certPEM = testCert()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oauth/v1/generate", m.oauth)
	mux.HandleFunc("POST /mpesa/stkpush/v1/processrequest", m.push)
	mux.HandleFunc("POST /mpesa/stkpushquery/v1/query", m.query)
	mux.HandleFunc("POST /mpesa/b2c/v3/paymentrequest", m.b2cRequest)
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func jsonOut(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func darajaErr(w http.ResponseWriter, status int, code, msg string) {
	jsonOut(w, status, map[string]string{"requestId": "req-1", "errorCode": code, "errorMessage": msg})
}

func (m *mockDaraja) oauth(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.oauthCalls++
	u, p, ok := r.BasicAuth()
	if !ok || u != m.key || p != m.secret || r.URL.Query().Get("grant_type") != "client_credentials" {
		jsonOut(w, 400, map[string]string{"errorCode": "400.008.01", "errorMessage": "Invalid Authentication passed"})
		return
	}
	m.nTok++
	tok := fmt.Sprintf("tok-%d", m.nTok)
	m.tokens[tok] = time.Now().Add(m.tokenTTL)
	jsonOut(w, 200, map[string]string{"access_token": tok, "expires_in": strconv.Itoa(int(m.tokenTTL.Seconds()))})
}

// authorized checks the bearer token like Daraja's gateway does.
func (m *mockDaraja) authorized(w http.ResponseWriter, r *http.Request) bool {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	m.mu.Lock()
	exp, ok := m.tokens[tok]
	m.mu.Unlock()
	if !ok || time.Now().After(exp) {
		darajaErr(w, 401, "404.001.03", "Invalid Access Token")
		return false
	}
	return true
}

// revokeTokens invalidates every issued token, as Safaricom may do before the stated expiry.
func (m *mockDaraja) revokeTokens() {
	m.mu.Lock()
	m.tokens = map[string]time.Time{}
	m.mu.Unlock()
}

func (m *mockDaraja) password(ts string) string {
	return base64.StdEncoding.EncodeToString([]byte(m.shortcode + m.passkey + ts))
}

func (m *mockDaraja) push(w http.ResponseWriter, r *http.Request) {
	if !m.authorized(w, r) {
		return
	}
	m.mu.Lock()
	m.pushCalls++
	if len(m.failNextPushes) > 0 {
		st := m.failNextPushes[0]
		m.failNextPushes = m.failNextPushes[1:]
		m.mu.Unlock()
		switch st {
		case 429:
			jsonOut(w, 429, map[string]string{"errorCode": "429.001.01", "errorMessage": "Spike arrest violation"})
		default:
			darajaErr(w, st, "500.001.1001", "Internal error")
		}
		return
	}
	hang := m.hangNext > 0
	if hang {
		m.hangNext--
	}
	m.mu.Unlock()

	var b map[string]any
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		darajaErr(w, 400, "400.002.02", "Bad Request - Invalid Body")
		return
	}
	str := func(k string) string { s, _ := b[k].(string); return s }
	bad := func(field string) { darajaErr(w, 400, "400.002.02", "Bad Request - Invalid "+field) }

	ts := str("Timestamp")
	if parsed, err := time.ParseInLocation("20060102150405", ts, time.FixedZone("EAT", 3*3600)); err != nil || time.Since(parsed) > time.Hour || time.Until(parsed) > time.Hour {
		bad("Timestamp")
		return
	}
	switch {
	case str("BusinessShortCode") != m.shortcode:
		bad("BusinessShortCode")
	case str("Password") != m.password(ts):
		bad("Password")
	case str("TransactionType") != "CustomerPayBillOnline":
		bad("TransactionType")
	case !daraja.phoneRe.MatchString(str("PhoneNumber")) || str("PartyA") != str("PhoneNumber"):
		bad("PhoneNumber")
	case str("PartyB") != m.shortcode:
		bad("PartyB")
	case !strings.HasPrefix(str("CallBackURL"), "http"):
		bad("CallBackURL")
	case len(str("AccountReference")) == 0 || len(str("AccountReference")) > 12:
		bad("AccountReference")
	case len(str("TransactionDesc")) == 0 || len(str("TransactionDesc")) > 13:
		bad("TransactionDesc")
	default:
		amt, isNum := b["Amount"].(float64)
		if !isNum || amt != float64(int(amt)) || amt < 1 {
			bad("Amount")
			return
		}
		if hang {
			// The request WAS received and will be processed (and the callback sent) --
			// but the client gives up waiting for the HTTP response first.
			time.Sleep(m.hangFor)
		}
		m.accept(w, b, int(amt))
	}
}

func (m *mockDaraja) accept(w http.ResponseWriter, b map[string]any, amount int) {
	phone := b["PhoneNumber"].(string)
	tx := &darajaTx{
		phone: phone, amount: amount, callbackURL: b["CallBackURL"].(string),
		code: 0, desc: "The service request is processed successfully.", receipt: "SIM" + strconv.FormatInt(time.Now().UnixNano()%1e7, 10),
		doneAt: time.Now().Add(m.callbackDelay),
	}
	tail := phone[len(phone)-4:]
	switch tail {
	case "1111":
		tx.code, tx.desc = 1, "The balance is insufficient for the transaction."
	case "4444":
		tx.code, tx.desc = 1032, "Request cancelled by user"
	}
	m.mu.Lock()
	m.pushes = append(m.pushes, b)
	tx.id = fmt.Sprintf("ws_CO_%d%03d", time.Now().Unix(), len(m.txs))
	m.txs[tx.id] = tx
	m.mu.Unlock()

	jsonOut(w, 200, map[string]string{
		"MerchantRequestID": "mr-" + tx.id, "CheckoutRequestID": tx.id, "ResponseCode": "0",
		"ResponseDescription": "Success. Request accepted for processing", "CustomerMessage": "Success. Request accepted for processing",
	})

	sends := 1
	switch tail {
	case "2222":
		return // customer paid but Safaricom's callback is lost
	case "3333":
		sends = 2
	}
	go func() {
		time.Sleep(m.callbackDelay)
		for i := 0; i < sends; i++ {
			m.sendCallback(tx, tail == "6666")
			time.Sleep(30 * time.Millisecond)
		}
	}()
}

func (m *mockDaraja) sendCallback(tx *darajaTx, wrongAmount bool) {
	stk := map[string]any{"MerchantRequestID": "mr-" + tx.id, "CheckoutRequestID": tx.id, "ResultCode": tx.code, "ResultDesc": tx.desc}
	if tx.code == 0 {
		amt := float64(tx.amount)
		if wrongAmount {
			amt += 50
		}
		phone, _ := strconv.ParseInt(tx.phone, 10, 64)
		date, _ := strconv.ParseInt(tx.doneAt.Format("20060102150405"), 10, 64)
		stk["CallbackMetadata"] = map[string]any{"Item": []map[string]any{
			{"Name": "Amount", "Value": amt},
			{"Name": "MpesaReceiptNumber", "Value": tx.receipt},
			{"Name": "TransactionDate", "Value": date},
			{"Name": "PhoneNumber", "Value": phone},
		}}
	}
	body, _ := json.Marshal(map[string]any{"Body": map[string]any{"stkCallback": stk}})
	if resp, err := http.Post(tx.callbackURL, "application/json", bytes.NewReader(body)); err == nil {
		resp.Body.Close()
	}
}

func (m *mockDaraja) query(w http.ResponseWriter, r *http.Request) {
	if !m.authorized(w, r) {
		return
	}
	var b map[string]string
	json.NewDecoder(r.Body).Decode(&b)
	m.mu.Lock()
	m.queryCalls++
	tx := m.txs[b["CheckoutRequestID"]]
	passwordOK := b["Password"] == m.password(b["Timestamp"]) && b["BusinessShortCode"] == m.shortcode
	if passwordOK {
		m.queryPasswordsOK++
	}
	m.mu.Unlock()
	if !passwordOK {
		darajaErr(w, 400, "400.002.02", "Bad Request - Invalid Password")
		return
	}
	if tx == nil || time.Now().Before(tx.doneAt) {
		darajaErr(w, 500, "500.001.1001", "The transaction is being processed")
		return
	}
	jsonOut(w, 200, map[string]string{
		"ResponseCode": "0", "ResponseDescription": "The service request has been accepted successsfully",
		"MerchantRequestID": "mr-" + tx.id, "CheckoutRequestID": tx.id,
		"ResultCode": strconv.Itoa(tx.code), "ResultDesc": tx.desc,
	})
}

func (m *mockDaraja) stats() (oauth, push, query int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.oauthCalls, m.pushCalls, m.queryCalls
}

// b2cRequest imitates Daraja B2C: the SecurityCredential must decrypt (with Safaricom's
// private key) to the initiator password, and the result is delivered asynchronously.
func (m *mockDaraja) b2cRequest(w http.ResponseWriter, r *http.Request) {
	if !m.authorized(w, r) {
		return
	}
	m.mu.Lock()
	m.b2cCalls++
	if len(m.failNextPushes) > 0 {
		st := m.failNextPushes[0]
		m.failNextPushes = m.failNextPushes[1:]
		m.mu.Unlock()
		darajaErr(w, st, "500.001.1001", "Internal error")
		return
	}
	m.mu.Unlock()
	var b map[string]any
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		darajaErr(w, 400, "400.002.02", "Bad Request - Invalid Body")
		return
	}
	str := func(k string) string { s, _ := b[k].(string); return s }
	bad := func(f string) { darajaErr(w, 400, "400.002.02", "Bad Request - Invalid "+f) }

	raw, err := base64.StdEncoding.DecodeString(str("SecurityCredential"))
	var pass []byte
	if err == nil {
		pass, err = rsa.DecryptPKCS1v15(rand.Reader, m.b2cKey, raw)
	}
	switch {
	case err != nil || string(pass) != m.initiatorPass:
		bad("SecurityCredential")
	case str("InitiatorName") != m.initiator:
		bad("InitiatorName")
	case str("CommandID") != "BusinessPayment":
		bad("CommandID")
	case str("PartyA") != m.shortcode:
		bad("PartyA")
	case !daraja.phoneRe.MatchString(str("PartyB")):
		bad("PartyB")
	case str("OriginatorConversationID") == "" || str("ResultURL") == "" || str("QueueTimeOutURL") == "":
		bad("OriginatorConversationID/ResultURL")
	default:
		amt, ok := b["Amount"].(float64)
		if !ok || amt != float64(int(amt)) || amt < 1 {
			bad("Amount")
			return
		}
		m.mu.Lock()
		m.b2c = append(m.b2c, b)
		m.mu.Unlock()
		jsonOut(w, 200, map[string]string{"ConversationID": "AG_" + str("OriginatorConversationID")[:8],
			"OriginatorConversationID": str("OriginatorConversationID"), "ResponseCode": "0",
			"ResponseDescription": "Accept the service request successfully."})
		tail := str("PartyB")[len(str("PartyB"))-4:]
		if tail == "2222" {
			return // result lost
		}
		go func() {
			time.Sleep(m.callbackDelay)
			res := map[string]any{"ResultType": 0, "OriginatorConversationID": str("OriginatorConversationID"), "ConversationID": "AG_x"}
			m.mu.Lock()
			forced := m.failB2CResults > 0
			if forced {
				m.failB2CResults--
			}
			m.mu.Unlock()
			if tail == "1111" || forced {
				res["ResultCode"], res["ResultDesc"] = 2001, "The initiator information is invalid."
			} else {
				res["ResultCode"], res["ResultDesc"], res["TransactionID"] = 0, "The service request is processed successfully.", "B2C"+strconv.FormatInt(time.Now().UnixNano()%1e7, 10)
				res["ResultParameters"] = map[string]any{"ResultParameter": []map[string]any{
					{"Key": "TransactionAmount", "Value": amt}, {"Key": "TransactionReceipt", "Value": "RCPT" + strconv.Itoa(int(amt))}}}
			}
			body, _ := json.Marshal(map[string]any{"Result": res})
			if resp, err := http.Post(str("ResultURL"), "application/json", bytes.NewReader(body)); err == nil {
				resp.Body.Close()
			}
		}()
	}
}
