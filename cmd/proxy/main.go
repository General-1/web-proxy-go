// Reverse proxy in front of the DW nodes: caching + Round-Robin load
// balancing + client tracking.
//
//	go run ./cmd/proxy -backends http://localhost:8081,http://localhost:8082
//	go run ./cmd/proxy -backends ... -redis localhost:6379
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"webproxy/internal/proxy"
)

func main() {
	addr := flag.String("addr", ":8080", "address to listen on")
	backends := flag.String("backends", "http://localhost:8081,http://localhost:8082", "comma-separated DW node URLs")
	ttl := flag.Duration("ttl", 10*time.Second, "how long a cached response stays valid")
	healthEvery := flag.Duration("health", 2*time.Second, "how often to health-check the nodes")
	redisAddr := flag.String("redis", os.Getenv("REDIS_URL"),
		"Redis for the cache and client records: host:port, redis://:pass@host:port or rediss://:pass@host:port (TLS); "+
			"defaults to $REDIS_URL; empty = in memory")
	maxEntries := flag.Int("cache-size", 1000, "maximum entries of the in-memory cache")
	trustedList := flag.String("trusted-proxies", "127.0.0.1/32,::1",
		"CIDRs of reverse proxies in front of this one (nginx, a load balancer) whose X-Forwarded-For is believed; empty = none")
	flag.Parse()

	trusted, err := proxy.ParseTrustedProxies(*trustedList)
	if err != nil {
		log.Fatal(err)
	}

	log.SetPrefix("[proxy] ")
	log.SetFlags(log.Ltime | log.Lmicroseconds)

	var urls []string
	for u := range strings.SplitSeq(*backends, ",") {
		if u = strings.TrimRight(strings.TrimSpace(u), "/"); u != "" {
			urls = append(urls, u)
		}
	}
	balancer, err := proxy.NewBalancer(urls)
	if err != nil {
		log.Fatal(err)
	}

	var cache proxy.Cache = proxy.NewMemoryCache(*maxEntries)
	var clients proxy.ClientStore = proxy.NewMemoryClients()
	if *redisAddr != "" {
		opt, err := proxy.RedisOptions(*redisAddr)
		if err != nil {
			log.Fatal(err)
		}
		rdb := redis.NewClient(opt)
		// A managed Redis in the cloud can take a few seconds to accept the
		// first connection, so try for a while before giving up.
		for attempt := 1; ; attempt++ {
			ping, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			err = rdb.Ping(ping).Err()
			cancel()
			if err == nil {
				break
			}
			if attempt == 5 {
				log.Fatalf("Redis at %s is unreachable: %v (start Redis, or run without -redis to keep everything in memory)", proxy.RedisDisplay(opt), err)
			}
			log.Printf("Redis at %s not ready (%v), retrying", proxy.RedisDisplay(opt), err)
			time.Sleep(2 * time.Second)
		}
		log.Printf("using Redis at %s", proxy.RedisDisplay(opt))
		cache, clients = proxy.NewRedisCache(rdb), proxy.NewRedisClients(rdb)
		defer rdb.Close()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go balancer.RunHealthChecks(ctx, *healthEvery)

	srv := &http.Server{
		Addr: *addr,
		Handler: proxy.New(proxy.Config{
			Balancer: balancer, Cache: cache, Clients: clients, TTL: *ttl,
			TrustedProxies: trusted,
		}),
		ReadHeaderTimeout: 5 * time.Second,
		// Client connections stay open between requests (HTTP keep-alive).
		IdleTimeout: 2 * time.Minute,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	log.Printf("listening on %s -> %v, cache: %s, ttl: %s, trusted proxies: %v", *addr, urls, cache.Kind(), *ttl, trusted)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	log.Print("stopped")
}
