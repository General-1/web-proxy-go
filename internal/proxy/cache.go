package proxy

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Entry is a stored response: enough to replay it to another client.
type Entry struct {
	Status   int         `json:"status"`
	Header   http.Header `json:"header"`
	Body     []byte      `json:"body"`
	StoredAt time.Time   `json:"storedAt"`
}

// Cache keeps responses for a limited time (TTL). Expiry is what keeps the
// cache from serving data that has meanwhile become wrong.
type Cache interface {
	Get(ctx context.Context, key string) (Entry, bool)
	Set(ctx context.Context, key string, e Entry, ttl time.Duration)
	Delete(ctx context.Context, key string)
	Purge(ctx context.Context) int // removes everything, returns how many
	Len(ctx context.Context) int
	Kind() string
}

// MemoryCache is a thread-safe in-process cache.
type MemoryCache struct {
	mu    sync.RWMutex
	items map[string]memItem
	max   int
}

type memItem struct {
	entry   Entry
	expires time.Time
}

func NewMemoryCache(maxEntries int) *MemoryCache {
	return &MemoryCache{items: make(map[string]memItem), max: maxEntries}
}

func (c *MemoryCache) Kind() string { return "memory" }

func (c *MemoryCache) Get(_ context.Context, key string) (Entry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	it, ok := c.items[key]
	if !ok || time.Now().After(it.expires) {
		return Entry{}, false
	}
	return it.entry, true
}

func (c *MemoryCache) Set(_ context.Context, key string, e Entry, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if _, exists := c.items[key]; !exists && len(c.items) >= c.max {
		for k, it := range c.items { // drop expired entries first
			if now.After(it.expires) {
				delete(c.items, k)
			}
		}
		if len(c.items) >= c.max { // still full: evict the oldest
			oldest := ""
			for k, it := range c.items {
				if oldest == "" || it.entry.StoredAt.Before(c.items[oldest].entry.StoredAt) {
					oldest = k
				}
			}
			delete(c.items, oldest)
		}
	}
	c.items[key] = memItem{entry: e, expires: now.Add(ttl)}
}

func (c *MemoryCache) Delete(_ context.Context, key string) {
	c.mu.Lock()
	delete(c.items, key)
	c.mu.Unlock()
}

func (c *MemoryCache) Purge(_ context.Context) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.items)
	c.items = make(map[string]memItem)
	return n
}

func (c *MemoryCache) Len(_ context.Context) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	now, n := time.Now(), 0
	for _, it := range c.items {
		if !now.After(it.expires) {
			n++
		}
	}
	return n
}

// RedisCache stores entries in Redis with SET ... EX ttl, so Redis itself
// expires them, and the cache survives a restart of the proxy and can be
// shared by several proxy instances.
type RedisCache struct {
	rdb    *redis.Client
	prefix string
}

func NewRedisCache(rdb *redis.Client) *RedisCache {
	return &RedisCache{rdb: rdb, prefix: "webproxy:cache:"}
}

func (c *RedisCache) Kind() string { return "redis" }

func (c *RedisCache) Get(ctx context.Context, key string) (Entry, bool) {
	data, err := c.rdb.Get(ctx, c.prefix+key).Bytes()
	if err != nil {
		if err != redis.Nil {
			log.Printf("redis GET: %v", err)
		}
		return Entry{}, false
	}
	var e Entry
	if err := json.Unmarshal(data, &e); err != nil {
		return Entry{}, false
	}
	return e, true
}

func (c *RedisCache) Set(ctx context.Context, key string, e Entry, ttl time.Duration) {
	data, err := json.Marshal(e)
	if err != nil {
		return
	}
	if err := c.rdb.Set(ctx, c.prefix+key, data, ttl).Err(); err != nil {
		log.Printf("redis SET: %v", err)
	}
}

func (c *RedisCache) Delete(ctx context.Context, key string) {
	if err := c.rdb.Del(ctx, c.prefix+key).Err(); err != nil {
		log.Printf("redis DEL: %v", err)
	}
}

func (c *RedisCache) keys(ctx context.Context) []string {
	var keys []string
	iter := c.rdb.Scan(ctx, 0, c.prefix+"*", 100).Iterator()
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
	}
	if err := iter.Err(); err != nil {
		log.Printf("redis SCAN: %v", err)
	}
	return keys
}

func (c *RedisCache) Purge(ctx context.Context) int {
	keys := c.keys(ctx)
	if len(keys) == 0 {
		return 0
	}
	n, err := c.rdb.Del(ctx, keys...).Result()
	if err != nil {
		log.Printf("redis DEL: %v", err)
	}
	return int(n)
}

func (c *RedisCache) Len(ctx context.Context) int { return len(c.keys(ctx)) }
