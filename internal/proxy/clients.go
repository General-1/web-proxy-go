package proxy

import (
	"context"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// ClientInfo is what the smart proxy remembers about each client.
type ClientInfo struct {
	ID          string    `json:"id"`
	Addr        string    `json:"addr"`
	Requests    int64     `json:"requests"`
	LastBackend string    `json:"lastBackend"`
	LastSeen    time.Time `json:"lastSeen"`
}

// ClientStore keeps the proxy's record of its clients.
type ClientStore interface {
	Touch(ctx context.Context, id, addr, backend string)
	List(ctx context.Context) []ClientInfo
}

// MemoryClients keeps the records in a mutex-guarded map.
type MemoryClients struct {
	mu   sync.Mutex
	byID map[string]*ClientInfo
}

func NewMemoryClients() *MemoryClients {
	return &MemoryClients{byID: make(map[string]*ClientInfo)}
}

func (m *MemoryClients) Touch(_ context.Context, id, addr, backend string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.byID[id]
	if c == nil {
		c = &ClientInfo{ID: id}
		m.byID[id] = c
	}
	c.Addr, c.LastBackend, c.LastSeen = addr, backend, time.Now().UTC()
	c.Requests++
}

func (m *MemoryClients) List(_ context.Context) []ClientInfo {
	m.mu.Lock()
	out := make([]ClientInfo, 0, len(m.byID))
	for _, c := range m.byID {
		out = append(out, *c)
	}
	m.mu.Unlock()
	sortClients(out)
	return out
}

// RedisClients keeps one Redis hash per client (HINCRBY + HSET + EXPIRE in
// one transaction), so the records survive a proxy restart.
type RedisClients struct {
	rdb    *redis.Client
	prefix string
	ttl    time.Duration
}

func NewRedisClients(rdb *redis.Client) *RedisClients {
	return &RedisClients{rdb: rdb, prefix: "webproxy:client:", ttl: time.Hour}
}

func (r *RedisClients) Touch(ctx context.Context, id, addr, backend string) {
	key := r.prefix + id
	pipe := r.rdb.TxPipeline()
	pipe.HIncrBy(ctx, key, "requests", 1)
	pipe.HSet(ctx, key, "addr", addr, "lastBackend", backend, "lastSeen", time.Now().UTC().Format(time.RFC3339Nano))
	pipe.Expire(ctx, key, r.ttl)
	if _, err := pipe.Exec(ctx); err != nil {
		log.Printf("redis client record: %v", err)
	}
}

func (r *RedisClients) List(ctx context.Context) []ClientInfo {
	var out []ClientInfo
	iter := r.rdb.Scan(ctx, 0, r.prefix+"*", 100).Iterator()
	for iter.Next(ctx) {
		m, err := r.rdb.HGetAll(ctx, iter.Val()).Result()
		if err != nil || len(m) == 0 {
			continue
		}
		n, _ := strconv.ParseInt(m["requests"], 10, 64)
		seen, _ := time.Parse(time.RFC3339Nano, m["lastSeen"])
		out = append(out, ClientInfo{
			ID:          strings.TrimPrefix(iter.Val(), r.prefix),
			Addr:        m["addr"],
			Requests:    n,
			LastBackend: m["lastBackend"],
			LastSeen:    seen,
		})
	}
	sortClients(out)
	return out
}

func sortClients(c []ClientInfo) {
	sort.Slice(c, func(i, j int) bool { return c[i].LastSeen.After(c[j].LastSeen) })
}
