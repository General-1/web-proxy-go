// Package proxy is the reverse proxy in front of the DW nodes. Clients only
// know the proxy's address; which node answers, and whether a node answers
// at all (cache), is hidden from them: transparency of distribution.
package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"webproxy/internal/httpx"
)

const maxResponseBytes = 16 << 20

// hopHeaders describe one connection (client<->proxy or proxy<->node) and
// must not be forwarded to the next hop (RFC 9110, section 7.6.1).
var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

type Config struct {
	Balancer *Balancer
	Cache    Cache
	Clients  ClientStore
	TTL      time.Duration
	// Reverse proxies in front of this one (nginx, a load balancer) whose
	// X-Forwarded-For header is believed. Empty: the TCP peer is the client.
	TrustedProxies TrustedProxies
}

// Proxy is the smart reverse proxy: it keeps the client connection while it
// talks to a node, answers repeated reads from its cache, spreads the rest
// over the nodes with Round-Robin and retries on another node if one fails.
type Proxy struct {
	balancer *Balancer
	cache    Cache
	clients  ClientStore
	ttl      time.Duration
	client   *http.Client
	trusted  TrustedProxies

	// gen is bumped on every purge. A response is stored only if no purge
	// happened while it was being fetched, so an answer read before a write
	// can never be cached after that write.
	gen atomic.Uint64

	requests, hits, misses, purges, upstreamErrors atomic.Int64
}

func New(cfg Config) *Proxy {
	transport := &http.Transport{
		// Connections to the nodes are pooled and reused (keep-alive).
		DialContext:           (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
	}
	return &Proxy{
		balancer: cfg.Balancer,
		cache:    cfg.Cache,
		clients:  cfg.Clients,
		ttl:      cfg.TTL,
		trusted:  cfg.TrustedProxies,
		client: &http.Client{
			Transport: transport,
			// Redirects are the client's business: pass them through.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/proxy/stats" && r.Method == http.MethodGet:
		p.serveStats(w, r)
		return
	case r.URL.Path == "/proxy/cache" && r.Method == http.MethodDelete:
		n := p.purge(r.Context())
		httpx.Write(w, http.StatusOK, httpx.JSON, map[string]int{"purged": n})
		return
	case strings.HasPrefix(r.URL.Path, "/internal/"):
		// Node-to-node endpoints are not part of the public API.
		httpx.Error(w, http.StatusNotFound, httpx.JSON, "not found")
		return
	}

	start := time.Now()
	p.requests.Add(1)
	ctx := r.Context()
	reqID := r.Header.Get("X-Request-ID")
	if reqID == "" {
		reqID = newID()
	}
	clientID, clientAddr := p.clientIdentity(r)
	errFormat, ok := httpx.Negotiate(r.Header.Get("Accept"))
	if !ok {
		errFormat = httpx.JSON
	}

	// The body is read once and kept, so the request can be retried on
	// another node if the first one fails.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, httpx.MaxBodyBytes))
	if err != nil {
		httpx.Error(w, http.StatusRequestEntityTooLarge, errFormat, "request body too large")
		return
	}

	key, readCache, storeCache := cachePolicy(r)
	var gen uint64
	if key != "" {
		if readCache {
			if e, ok := p.cache.Get(ctx, key); ok {
				p.hits.Add(1)
				p.write(w, e, "HIT", reqID)
				p.clients.Touch(ctx, clientID, clientAddr, "cache")
				log.Printf("%s %s [%s] -> %d from cache (%s)", r.Method, r.URL.RequestURI(), clientID, e.Status, time.Since(start).Round(time.Microsecond))
				return
			}
		}
		p.misses.Add(1)
		gen = p.gen.Load()
	}

	resp, be, err := p.forward(r, body, reqID)
	if err != nil {
		p.upstreamErrors.Add(1)
		log.Printf("%s %s [%s] -> 502: %v", r.Method, r.URL.RequestURI(), clientID, err)
		httpx.Error(w, http.StatusBadGateway, errFormat, "no warehouse node could serve the request")
		return
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	resp.Body.Close()
	if err != nil {
		p.upstreamErrors.Add(1)
		httpx.Error(w, http.StatusBadGateway, errFormat, "the warehouse node broke the connection")
		return
	}

	entry := Entry{Status: resp.StatusCode, Header: cleanHeader(resp.Header), Body: respBody, StoredAt: time.Now().UTC()}
	cacheState := "BYPASS"
	if key != "" {
		cacheState = "MISS"
		if storeCache && resp.StatusCode == http.StatusOK && !hasToken(resp.Header, "Cache-Control", "no-store") && p.gen.Load() == gen {
			p.cache.Set(ctx, key, entry, p.ttl)
			if p.gen.Load() != gen { // a purge raced with the Set
				p.cache.Delete(ctx, key)
			}
		}
	}
	// A successful write makes cached reads stale: invalidate them.
	if (r.Method == http.MethodPut || r.Method == http.MethodPost) && resp.StatusCode < 300 {
		if n := p.purge(ctx); n > 0 {
			log.Printf("cache invalidated after %s: %d entr(ies) removed", r.Method, n)
		}
	}
	p.write(w, entry, cacheState, reqID)
	p.clients.Touch(ctx, clientID, clientAddr, be.URL.Host)
	log.Printf("%s %s [%s] -> %s %d %s (%s)", r.Method, r.URL.RequestURI(), clientID, be.URL.Host, resp.StatusCode, cacheState, time.Since(start).Round(time.Millisecond))
}

// forward sends the request to a node chosen by the balancer. On a network
// error the node is marked down and the next one is tried, as long as
// repeating the request is safe (see retryable).
func (p *Proxy) forward(r *http.Request, body []byte, reqID string) (*http.Response, *Backend, error) {
	tried := make(map[*Backend]bool)
	var lastErr error
	for {
		be := p.balancer.Pick(tried)
		if be == nil {
			break
		}
		tried[be] = true
		resp, err := p.client.Do(p.outbound(r, be, body, reqID))
		if err == nil {
			be.served.Add(1)
			return resp, be, nil
		}
		if r.Context().Err() != nil { // the client went away, not the node's fault
			return nil, nil, r.Context().Err()
		}
		lastErr = err
		be.failures.Add(1)
		p.balancer.MarkDown(be, err)
		if !retryable(r.Method, err) {
			break
		}
		log.Printf("%s %s: %s failed (%v), trying another node", r.Method, r.URL.RequestURI(), be.URL.Host, err)
	}
	if lastErr == nil {
		lastErr = errors.New("no backend available")
	}
	return nil, nil, lastErr
}

func (p *Proxy) outbound(r *http.Request, be *Backend, body []byte, reqID string) *http.Request {
	var rd io.Reader = http.NoBody
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	out, _ := http.NewRequestWithContext(r.Context(), r.Method, be.URL.Scheme+"://"+be.URL.Host+r.URL.RequestURI(), rd)
	out.Header = r.Header.Clone()
	removeHopHeaders(out.Header)
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if prior := out.Header.Get("X-Forwarded-For"); prior != "" {
			ip = prior + ", " + ip
		}
		out.Header.Set("X-Forwarded-For", ip)
	}
	out.Header.Set("X-Forwarded-Host", r.Host)
	out.Header.Set("X-Forwarded-Proto", "http")
	out.Header.Set("X-Request-ID", reqID)
	out.Header.Add("Via", "1.1 webproxy")
	return out
}

// retryable: idempotent methods (GET, PUT, ...) give the same result when
// repeated, so they can always go to another node. POST is not idempotent,
// so it is retried only if the connection was never made (dial error), when
// the first node certainly did not process it.
func retryable(method string, err error) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions:
		return true
	}
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// cachePolicy decides how a request uses the cache. Only plain GET reads of
// /employee/ and /employees/ are cached. The key contains the negotiated
// format, because the same URL returns JSON or XML depending on Accept.
//
//	Cache-Control: no-cache  -> do not answer from cache, but store the fresh reply
//	Cache-Control: no-store  -> do not touch the cache
func cachePolicy(r *http.Request) (key string, read, store bool) {
	if r.Method != http.MethodGet {
		return "", false, false
	}
	path := strings.TrimSuffix(r.URL.Path, "/")
	if path != "/employee" && path != "/employees" {
		return "", false, false
	}
	if r.Header.Get("If-Modified-Since") != "" || r.Header.Get("If-None-Match") != "" {
		return "", false, false
	}
	if hasToken(r.Header, "Cache-Control", "no-store") {
		return "", false, false
	}
	f, ok := httpx.Negotiate(r.Header.Get("Accept"))
	if !ok {
		return "", false, false
	}
	// Query().Encode() sorts the parameters: ?limit=4&offset=0 and
	// ?offset=0&limit=4 share one entry.
	key = fmt.Sprintf("GET %s?%s [%s]", path, r.URL.Query().Encode(), f)
	return key, !hasToken(r.Header, "Cache-Control", "no-cache"), true
}

func (p *Proxy) purge(ctx context.Context) int {
	p.gen.Add(1)
	p.purges.Add(1)
	return p.cache.Purge(ctx)
}

func (p *Proxy) write(w http.ResponseWriter, e Entry, cacheState, reqID string) {
	h := w.Header()
	for k, vs := range e.Header {
		h[k] = append([]string(nil), vs...)
	}
	h.Set("X-Cache", cacheState)
	h.Set("X-Request-ID", reqID)
	h.Add("Via", "1.1 webproxy")
	if cacheState == "HIT" {
		h.Set("Age", strconv.Itoa(int(time.Since(e.StoredAt).Seconds())))
	}
	w.WriteHeader(e.Status)
	_, _ = w.Write(e.Body)
}

// Stats is the body of GET /proxy/stats.
type Stats struct {
	Requests       int64          `json:"requests"`
	CacheHits      int64          `json:"cacheHits"`
	CacheMisses    int64          `json:"cacheMisses"`
	CachePurges    int64          `json:"cachePurges"`
	UpstreamErrors int64          `json:"upstreamErrors"`
	Cache          CacheStats     `json:"cache"`
	Backends       []BackendStats `json:"backends"`
	Clients        []ClientInfo   `json:"clients"`
}

type CacheStats struct {
	Kind    string `json:"kind"`
	Entries int    `json:"entries"`
	TTL     string `json:"ttl"`
}

type BackendStats struct {
	URL      string `json:"url"`
	Up       bool   `json:"up"`
	Served   int64  `json:"served"`
	Failures int64  `json:"failures"`
}

func (p *Proxy) serveStats(w http.ResponseWriter, r *http.Request) {
	s := Stats{
		Requests:       p.requests.Load(),
		CacheHits:      p.hits.Load(),
		CacheMisses:    p.misses.Load(),
		CachePurges:    p.purges.Load(),
		UpstreamErrors: p.upstreamErrors.Load(),
		Cache:          CacheStats{Kind: p.cache.Kind(), Entries: p.cache.Len(r.Context()), TTL: p.ttl.String()},
		Clients:        p.clients.List(r.Context()),
	}
	for _, be := range p.balancer.Backends() {
		s.Backends = append(s.Backends, BackendStats{
			URL: be.URL.String(), Up: be.Up(), Served: be.served.Load(), Failures: be.failures.Load(),
		})
	}
	httpx.Write(w, http.StatusOK, httpx.JSON, s)
}

// clientIdentity: the X-Client-ID header if the client sends one, else its
// IP. addr is where the request came from: the TCP peer (ip:port), or the
// real client IP when a trusted proxy (nginx, the load balancer) forwarded it.
func (p *Proxy) clientIdentity(r *http.Request) (id, addr string) {
	ip := p.trusted.ClientAddr(r)
	addr = r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err != nil || host != ip {
		addr = ip
	}
	if id := strings.TrimSpace(r.Header.Get("X-Client-ID")); id != "" && len(id) <= 64 {
		return id, addr
	}
	return ip, addr
}

func cleanHeader(h http.Header) http.Header {
	out := h.Clone()
	removeHopHeaders(out)
	out.Del("Content-Length") // recomputed when the body is written
	return out
}

func removeHopHeaders(h http.Header) {
	for _, v := range h.Values("Connection") {
		for f := range strings.SplitSeq(v, ",") {
			if f = textproto.TrimString(f); f != "" {
				h.Del(f)
			}
		}
	}
	for _, k := range hopHeaders {
		h.Del(k)
	}
}

func hasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
