package services

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"

	"github.com/redis/go-redis/v9"

	"github.com/yogprajapati/truelead-backend/config"
)

// NewRedisClient connects to Redis and verifies connectivity with a ping,
// mirroring NewMongoRepo's fail-fast-at-startup pattern — callers should
// treat a connection error here as fatal, not something to retry lazily on
// first use.
func NewRedisClient(ctx context.Context, cfg config.Redis) (*redis.Client, error) {
	opts := &redis.Options{
		Addr:     cfg.Addr,
		Password: cfg.Password,
		DB:       cfg.DB,
	}
	if cfg.TLSEnabled {
		host, _, err := net.SplitHostPort(cfg.Addr)
		if err != nil {
			return nil, fmt.Errorf("redis addr %q: %w", cfg.Addr, err)
		}
		// ServerName is set explicitly (rather than left for go-redis to
		// infer) so certificate verification is correct regardless of
		// library defaults — required for managed TLS-only providers like
		// Upstash, where a plain-TCP connection attempt fails outright.
		opts.TLSConfig = &tls.Config{ServerName: host}
	}

	client := redis.NewClient(opts)
	if err := client.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return client, nil
}
