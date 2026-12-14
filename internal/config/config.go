// Package config loads runtime configuration from environment variables.
package config

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	HTTPAddr       string
	DatabaseURL    string
	RedisURL       string // optional; empty disables Redis (Postgres stays source of truth)
	AdminToken     string
	OwnerEmail     string
	OwnerPassword  string
	CallbackSecret string
	PublicBaseURL  string // where providers can reach us, e.g. https://abc.ngrok.app

	Currency string

	ProviderMode string // "sim" (default) or "daraja" for the real M-Pesa sandbox
	MPesa        MPesa
	Sim          Sim

	RateLimitPerMin int

	WebhookMaxAttempts   int
	AllowPrivateWebhooks bool // permit webhook targets on private IPs (dev only)

	PollInterval time.Duration

	// Scheduled jobs. Reconciliation is off by default: the built-in simulators forget
	// state on restart, which would raise noise. Turn it on for real providers.
	InvariantCheckEvery time.Duration
	ReconEvery          time.Duration
	RetentionEvery      time.Duration
	SettlementEvery     time.Duration
	BillingEvery        time.Duration
	MonitoringEvery     time.Duration
	RetentionDays       int

	// Defence in depth for provider callbacks (the secret URL token is the primary check).
	CallbackAllowedCIDRs string // comma-separated, e.g. Safaricom's published ranges; empty = allow any
	TrustXFF             bool   // take the client IP from the LAST X-Forwarded-For entry (only behind a trusted proxy)
}

type MPesa struct {
	BaseURL, ConsumerKey, ConsumerSecret, ShortCode, PassKey string
	// B2C (payouts and refunds to customers' M-Pesa numbers)
	InitiatorName, InitiatorPassword, CertPath string
}

type Sim struct {
	MinDelay, MaxDelay time.Duration
	FailRate           float64
	DuplicateRate      float64
	DropRate           float64
}

func Load() Config {
	return Config{
		HTTPAddr:       env("HTTP_ADDR", ":8080"),
		DatabaseURL:    env("DATABASE_URL", "postgres://payflow:payflow@localhost:5432/payflow?sslmode=disable"),
		RedisURL:       env("REDIS_URL", ""),
		AdminToken:     env("ADMIN_TOKEN", "dev-admin-token"),
		OwnerEmail:     env("OWNER_EMAIL", ""),
		OwnerPassword:  env("OWNER_PASSWORD", ""),
		CallbackSecret: env("CALLBACK_SECRET", "dev-callback-secret"),
		PublicBaseURL:  strings.TrimRight(env("PUBLIC_BASE_URL", "http://localhost:8080"), "/"),
		Currency:       env("CURRENCY", "KES"),
		ProviderMode:   env("PROVIDER_MODE", "sim"),
		MPesa: MPesa{
			BaseURL:           env("MPESA_BASE_URL", "https://sandbox.safaricom.co.ke"),
			ConsumerKey:       env("MPESA_CONSUMER_KEY", ""),
			ConsumerSecret:    env("MPESA_CONSUMER_SECRET", ""),
			ShortCode:         env("MPESA_SHORTCODE", "174379"),
			PassKey:           env("MPESA_PASSKEY", ""),
			InitiatorName:     env("MPESA_INITIATOR_NAME", ""),
			InitiatorPassword: env("MPESA_INITIATOR_PASSWORD", ""),
			CertPath:          env("MPESA_CERT_PATH", ""),
		},
		Sim: Sim{
			MinDelay:      time.Duration(envInt("SIM_MIN_DELAY_MS", 300)) * time.Millisecond,
			MaxDelay:      time.Duration(envInt("SIM_MAX_DELAY_MS", 2000)) * time.Millisecond,
			FailRate:      envFloat("SIM_FAIL_RATE", 0.10),
			DuplicateRate: envFloat("SIM_DUPLICATE_RATE", 0.10),
			DropRate:      envFloat("SIM_DROP_RATE", 0.05),
		},
		RateLimitPerMin:      int(envInt("RATE_LIMIT_PER_MIN", 600)),
		WebhookMaxAttempts:   int(envInt("WEBHOOK_MAX_ATTEMPTS", 10)),
		AllowPrivateWebhooks: env("ALLOW_PRIVATE_WEBHOOKS", "false") == "true",
		PollInterval:         time.Duration(envInt("POLL_INTERVAL_MS", 300)) * time.Millisecond,
		InvariantCheckEvery:  time.Duration(envInt("INVARIANT_CHECK_SECONDS", 300)) * time.Second,
		ReconEvery:           time.Duration(envInt("RECON_INTERVAL_HOURS", 0)) * time.Hour,
		RetentionEvery:       time.Duration(envInt("RETENTION_INTERVAL_HOURS", 24)) * time.Hour,
		SettlementEvery:      time.Duration(envInt("SETTLEMENT_INTERVAL_MINUTES", 60)) * time.Minute,
		BillingEvery:         time.Duration(envInt("BILLING_INTERVAL_MINUTES", 60)) * time.Minute,
		MonitoringEvery:      time.Duration(envInt("MONITORING_INTERVAL_MINUTES", 5)) * time.Minute,
		RetentionDays:        int(envInt("RETENTION_DAYS", 30)),
		CallbackAllowedCIDRs: env("CALLBACK_ALLOWED_CIDRS", ""),
		TrustXFF:             env("TRUST_XFF", "false") == "true",
	}
}

// CallbackToken derives the secret path segment for a provider's callback URL.
// Safaricom does not sign callbacks, so the URL itself is the shared secret
// (combine with Safaricom's published IP allow-list at your edge in production).
func (c Config) CallbackToken(provider string) string {
	m := hmac.New(sha256.New, []byte(c.CallbackSecret))
	m.Write([]byte(provider))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// CallbackURL is the full URL a provider should POST results to.
func (c Config) CallbackURL(provider string) string {
	return c.PublicBaseURL + "/v1/callbacks/" + provider + "/" + c.CallbackToken(provider)
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int64) int64 {
	if v, err := strconv.ParseInt(os.Getenv(k), 10, 64); err == nil {
		return v
	}
	return d
}

func envFloat(k string, d float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(k), 64); err == nil {
		return v
	}
	return d
}
