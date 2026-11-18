package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// fakeNode answers every request with its name and counts the requests.
type fakeNode struct {
	srv  *httptest.Server
	hits atomic.Int64
}

func newFakeNode(t *testing.T, name string) *fakeNode {
	n := &fakeNode{}
	n.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		n.hits.Add(1)
		w.Header().Set("X-Served-By", name)
		if strings.Contains(r.Header.Get("Accept"), "xml") {
			w.Header().Set("Content-Type", "application/xml")
			io.WriteString(w, "<from>"+name+"</from>")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"from":"`+name+`"}`)
	}))
	t.Cleanup(n.srv.Close)
	return n
}

func newProxy(t *testing.T, cache Cache, nodes ...*fakeNode) *httptest.Server {
	var urls []string
	for _, n := range nodes {
		urls = append(urls, n.srv.URL)
	}
	b, err := NewBalancer(urls)
	if err != nil {
		t.Fatal(err)
	}
	p := httptest.NewServer(New(Config{Balancer: b, Cache: cache, Clients: NewMemoryClients(), TTL: time.Minute}))
	t.Cleanup(p.Close)
	return p
}

func call(t *testing.T, method, url string, headers ...string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader("{}"))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func TestRoundRobin(t *testing.T) {
	a, b, c := newFakeNode(t, "a"), newFakeNode(t, "b"), newFakeNode(t, "c")
	p := newProxy(t, NewMemoryCache(10), a, b, c)
	var order []string
	for range 6 {
		// /update/ is never cached, so every request reaches a node
		order = append(order, call(t, "GET", p.URL+"/update/employees/").Header.Get("X-Served-By"))
	}
	if got := strings.Join(order, ""); got != "abcabc" {
		t.Fatalf("round-robin order %q, want abcabc", got)
	}
}

func TestCacheHitKeyedByFormatAndPurgedByWrite(t *testing.T) {
	a := newFakeNode(t, "a")
	p := newProxy(t, NewMemoryCache(10), a)
	url := p.URL + "/employee/?id=1"

	if r := call(t, "GET", url); r.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("first GET: %s", r.Header.Get("X-Cache"))
	}
	if r := call(t, "GET", url); r.Header.Get("X-Cache") != "HIT" || r.Header.Get("X-Served-By") != "a" {
		t.Fatalf("second GET should be a HIT: %v", r.Header)
	}
	if r := call(t, "GET", url, "Accept", "application/xml"); r.Header.Get("X-Cache") != "MISS" {
		t.Fatal("XML must not be served from the JSON entry")
	}
	if r := call(t, "GET", url, "Cache-Control", "no-cache"); r.Header.Get("X-Cache") != "MISS" {
		t.Fatal("no-cache must skip the cached copy")
	}
	if n := a.hits.Load(); n != 3 {
		t.Fatalf("node saw %d requests, want 3", n)
	}

	call(t, "POST", url, "Content-Type", "application/json")
	if r := call(t, "GET", url); r.Header.Get("X-Cache") != "MISS" {
		t.Fatal("a successful POST must invalidate the cache")
	}
}

func TestFailover(t *testing.T) {
	a, b := newFakeNode(t, "a"), newFakeNode(t, "b")
	p := newProxy(t, NewMemoryCache(10), a, b)
	b.srv.Close() // node b dies
	for range 4 {
		r := call(t, "GET", p.URL+"/update/employees/")
		if r.StatusCode != 200 || r.Header.Get("X-Served-By") != "a" {
			t.Fatalf("expected a to take over, got %d from %q", r.StatusCode, r.Header.Get("X-Served-By"))
		}
	}
	a.srv.Close() // now every node is down
	if r := call(t, "GET", p.URL+"/update/employees/"); r.StatusCode != http.StatusBadGateway {
		t.Fatalf("all nodes down: got %d, want 502", r.StatusCode)
	}
}

func TestInternalPathsBlocked(t *testing.T) {
	a := newFakeNode(t, "a")
	p := newProxy(t, NewMemoryCache(10), a)
	if r := call(t, "PUT", p.URL+"/internal/replicate"); r.StatusCode != 404 || a.hits.Load() != 0 {
		t.Fatalf("/internal/ reached the node: %d", r.StatusCode)
	}
}

func TestRedisCache(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	c := NewRedisCache(rdb)
	ctx := t.Context()

	c.Set(ctx, "k", Entry{Status: 200, Header: http.Header{"X-Served-By": {"a"}}, Body: []byte("hi")}, 5*time.Second)
	e, ok := c.Get(ctx, "k")
	if !ok || string(e.Body) != "hi" || e.Header.Get("X-Served-By") != "a" {
		t.Fatalf("get after set: %v %+v", ok, e)
	}
	mr.FastForward(6 * time.Second) // TTL passes: Redis drops the key
	if _, ok := c.Get(ctx, "k"); ok {
		t.Fatal("entry should have expired")
	}
	c.Set(ctx, "x", Entry{}, time.Minute)
	c.Set(ctx, "y", Entry{}, time.Minute)
	if n := c.Purge(ctx); n != 2 || c.Len(ctx) != 0 {
		t.Fatalf("purge removed %d, %d left", n, c.Len(ctx))
	}

	clients := NewRedisClients(rdb)
	clients.Touch(ctx, "alice", "127.0.0.1:5000", "node-a")
	clients.Touch(ctx, "alice", "127.0.0.1:5001", "node-b")
	list := clients.List(ctx)
	if len(list) != 1 || list[0].Requests != 2 || list[0].LastBackend != "node-b" {
		t.Fatalf("clients: %+v", list)
	}
}

func TestMemoryCacheExpiry(t *testing.T) {
	c := NewMemoryCache(2)
	ctx := t.Context()
	c.Set(ctx, "a", Entry{Body: []byte("1")}, 20*time.Millisecond)
	if _, ok := c.Get(ctx, "a"); !ok {
		t.Fatal("fresh entry missing")
	}
	time.Sleep(30 * time.Millisecond)
	if _, ok := c.Get(ctx, "a"); ok {
		t.Fatal("expired entry returned")
	}
	c.Set(ctx, "b", Entry{StoredAt: time.Now()}, time.Minute)
	c.Set(ctx, "c", Entry{StoredAt: time.Now()}, time.Minute)
	c.Set(ctx, "d", Entry{StoredAt: time.Now()}, time.Minute) // over capacity
	if c.Len(ctx) != 2 {
		t.Fatalf("cache holds %d entries, max is 2", c.Len(ctx))
	}
}
