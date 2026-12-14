package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const ownerSessionLifetime = 8 * time.Hour

func (s *Server) ownerLogin(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.OwnerEmail == "" || s.Cfg.OwnerPassword == "" || s.Cfg.AdminToken == "" {
		writeErr(w, http.StatusServiceUnavailable, "owner_login_unconfigured", "platform owner login is not configured")
		return
	}
	var body struct {
		Email string `json:"email"`
		Password string `json:"password"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", "email and password are required")
		return
	}
	if !constantStringEqual(strings.ToLower(strings.TrimSpace(body.Email)), strings.ToLower(strings.TrimSpace(s.Cfg.OwnerEmail))) ||
		!constantStringEqual(body.Password, s.Cfg.OwnerPassword) {
		writeErr(w, http.StatusUnauthorized, "invalid_credentials", "email or password is incorrect")
		return
	}
	expires := time.Now().Add(ownerSessionLifetime).Unix()
	payload := "owner:" + strconv.FormatInt(expires, 10)
	mac := hmac.New(sha256.New, []byte(s.Cfg.AdminToken))
	mac.Write([]byte(payload))
	token := payload + ":" + hex.EncodeToString(mac.Sum(nil))
	writeJSON(w, http.StatusOK, map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": int(ownerSessionLifetime.Seconds())})
}

func (s *Server) validOwnerSession(token string) bool {
	parts := strings.Split(token, ":")
	if len(parts) != 3 || parts[0] != "owner" || s.Cfg.AdminToken == "" {
		return false
	}
	expires, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() >= expires {
		return false
	}
	payload := parts[0] + ":" + parts[1]
	mac := hmac.New(sha256.New, []byte(s.Cfg.AdminToken))
	mac.Write([]byte(payload))
	want := hex.EncodeToString(mac.Sum(nil))
	return constantStringEqual(parts[2], want)
}

func constantStringEqual(a, b string) bool {
	return len(a) == len(b) && hmac.Equal([]byte(a), []byte(b))
}

var _ = json.Valid
