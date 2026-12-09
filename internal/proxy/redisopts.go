package proxy

import (
	"crypto/tls"
	"fmt"
	"strings"

	"github.com/redis/go-redis/v9"
)

// RedisOptions turns the -redis setting into client options. It accepts
//
//	host:port                              plain Redis, no password (local Docker)
//	redis://:password@host:port/0          Redis URL
//	rediss://:password@host:6379           Redis URL over TLS (Amazon ElastiCache)
func RedisOptions(s string) (*redis.Options, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("empty Redis address")
	}
	if !strings.Contains(s, "://") {
		return &redis.Options{Addr: s}, nil
	}
	opt, err := redis.ParseURL(s)
	if err != nil {
		return nil, fmt.Errorf("invalid Redis URL: %w", err)
	}
	if opt.TLSConfig != nil && opt.TLSConfig.MinVersion == 0 {
		opt.TLSConfig.MinVersion = tls.VersionTLS12
	}
	return opt, nil
}

// RedisDisplay is the Redis address without the password, for the log.
func RedisDisplay(opt *redis.Options) string {
	if opt.TLSConfig != nil {
		return opt.Addr + " (TLS)"
	}
	return opt.Addr
}
