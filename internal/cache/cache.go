// Package cache wraps Redis for two best-effort jobs: a fast idempotency-replay
// cache and a fixed-window rate limiter. Postgres remains the source of truth, so
// every method degrades gracefully (miss / allow) if Redis is down or unconfigured.
package cache

import (
	"context"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

type Cache interface {
	Get(ctx context.Context, key string) ([]byte, bool)
	Set(ctx context.Context, key string, val []byte, ttl time.Duration)
	// Allow counts a hit in a fixed window and reports whether it is within limit.
	Allow(ctx context.Context, key string, limit int, window time.Duration) bool
	Close() error
}

// Noop is used when Redis is not configured.
type Noop struct{}

func (Noop) Get(context.Context, string) ([]byte, bool)             { return nil, false }
func (Noop) Set(context.Context, string, []byte, time.Duration)     {}
func (Noop) Allow(context.Context, string, int, time.Duration) bool { return true }
func (Noop) Close() error                                           { return nil }

type Redis struct {
	c   *redis.Client
	log *slog.Logger
}

func NewRedis(url string, log *slog.Logger) (*Redis, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, err
	}
	opt.DialTimeout = 500 * time.Millisecond
	opt.ReadTimeout = 300 * time.Millisecond
	opt.WriteTimeout = 300 * time.Millisecond
	return &Redis{c: redis.NewClient(opt), log: log}, nil
}

func (r *Redis) Get(ctx context.Context, key string) ([]byte, bool) {
	b, err := r.c.Get(ctx, key).Bytes()
	if err != nil {
		if err != redis.Nil {
			r.log.Warn("redis get failed, falling back to postgres", "err", err)
		}
		return nil, false
	}
	return b, true
}

func (r *Redis) Set(ctx context.Context, key string, val []byte, ttl time.Duration) {
	if err := r.c.Set(ctx, key, val, ttl).Err(); err != nil {
		r.log.Warn("redis set failed", "err", err)
	}
}

func (r *Redis) Allow(ctx context.Context, key string, limit int, window time.Duration) bool {
	pipe := r.c.Pipeline()
	incr := pipe.Incr(ctx, key)
	pipe.ExpireNX(ctx, key, window)
	if _, err := pipe.Exec(ctx); err != nil {
		r.log.Warn("redis rate limit failed, allowing", "err", err)
		return true // fail open
	}
	return incr.Val() <= int64(limit)
}

func (r *Redis) Close() error { return r.c.Close() }
