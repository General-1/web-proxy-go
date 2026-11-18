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
	"time"

	"github.com/redis/go-redis/v9"

	"webproxy/internal/proxy"
)

func main() {
	addr := flag.String("addr", ":8080", "address to listen on")
	backends := flag.String("backends", "http://localhost:8081,http://localhost:8082", "comma-separated DW node URLs")
	ttl := flag.Duration("ttl", 10*time.Second, "how long a cached response stays valid")
	healthEvery := flag.Duration("health", 2*time.Second, "how often to health-check the nodes")
	redisAddr := flag.String("redis", "", "Redis address (e.g. localhost:6379) for the cache and client records; empty = in memory")
	maxEntries := flag.Int("cache-size", 1000, "maximum entries of the in-memory cache")
	flag.Parse()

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
		rdb := redis.NewClient(&redis.Options{Addr: *redisAddr})
		ping, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := rdb.Ping(ping).Err()
		cancel()
		if err != nil {
			log.Fatalf("Redis at %s is unreachable: %v (start Redis, or run without -redis to keep everything in memory)", *redisAddr, err)
		}
		cache, clients = proxy.NewRedisCache(rdb), proxy.NewRedisClients(rdb)
		defer rdb.Close()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go balancer.RunHealthChecks(ctx, *healthEvery)

	srv := &http.Server{
		Addr: *addr,
		Handler: proxy.New(proxy.Config{
			Balancer: balancer, Cache: cache, Clients: clients, TTL: *ttl,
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

	log.Printf("listening on %s -> %v, cache: %s, ttl: %s", *addr, urls, cache.Kind(), *ttl)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	log.Print("stopped")
}
