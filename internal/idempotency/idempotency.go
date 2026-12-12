// Package idempotency makes "create" requests safe to retry.
//
// A key is claimed with INSERT ... ON CONFLICT DO NOTHING inside the same DB
// transaction that creates the resource and stores the response. Postgres' unique
// index therefore serialises concurrent requests with the same key: the loser
// blocks until the winner commits, then replays the stored response. If the winner
// rolls back, the key never existed and the loser simply proceeds.
package idempotency

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// ErrMismatch means the key was already used with a different request body.
var ErrMismatch = errors.New("idempotency key reused with a different request")

// Record is a stored response.
type Record struct {
	RequestHash string `json:"h"`
	Status      int    `json:"s"`
	Body        []byte `json:"b"`
}

// Hash fingerprints a request via its canonical JSON encoding (so whitespace and
// field order in the original body don't matter).
func Hash(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Claim returns (nil, nil) if the caller now owns the key and must create the
// resource and call Complete. Otherwise it returns the stored Record to replay,
// or ErrMismatch.
func Claim(ctx context.Context, tx *sql.Tx, merchantID, key, hash string) (*Record, error) {
	res, err := tx.ExecContext(ctx, `
		INSERT INTO idempotency_keys (merchant_id, key, request_hash)
		VALUES ($1,$2,$3) ON CONFLICT (merchant_id, key) DO NOTHING`, merchantID, key, hash)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil, nil
	}
	var rec Record
	var body string
	if err := tx.QueryRowContext(ctx, `
		SELECT request_hash, response_status, response_body
		  FROM idempotency_keys WHERE merchant_id=$1 AND key=$2`, merchantID, key).
		Scan(&rec.RequestHash, &rec.Status, &body); err != nil {
		return nil, err
	}
	if rec.RequestHash != hash {
		return nil, ErrMismatch
	}
	rec.Body = []byte(body)
	return &rec, nil
}

// Complete stores the response for a key claimed in this transaction.
func Complete(ctx context.Context, tx *sql.Tx, merchantID, key string, status int, body []byte, paymentID string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE idempotency_keys SET response_status=$3, response_body=$4, payment_id=$5
		 WHERE merchant_id=$1 AND key=$2`, merchantID, key, status, string(body), paymentID)
	return err
}

// Purge deletes keys older than the retention window.
func Purge(ctx context.Context, d *sql.DB, olderThan time.Duration) (int64, error) {
	res, err := d.ExecContext(ctx,
		`DELETE FROM idempotency_keys WHERE created_at < now() - make_interval(secs => $1)`, olderThan.Seconds())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
