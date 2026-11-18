package proxy

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

// Backend is one DW node behind the proxy.
type Backend struct {
	URL      *url.URL
	up       atomic.Bool
	served   atomic.Int64
	failures atomic.Int64
}

func (b *Backend) Up() bool { return b.up.Load() }

// Balancer chooses a backend for every request with Round-Robin: the
// healthy nodes take turns, so the load is spread evenly. Nodes that fail
// a request or a health check are skipped until they answer again.
type Balancer struct {
	backends []*Backend
	next     atomic.Uint64
	health   *http.Client
}

func NewBalancer(urls []string) (*Balancer, error) {
	if len(urls) == 0 {
		return nil, fmt.Errorf("at least one backend is required")
	}
	b := &Balancer{health: &http.Client{Timeout: time.Second}}
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("invalid backend URL %q", raw)
		}
		be := &Backend{URL: u}
		be.up.Store(true)
		b.backends = append(b.backends, be)
	}
	return b, nil
}

func (b *Balancer) Backends() []*Backend { return b.backends }

// Pick returns the next backend in round-robin order among the healthy ones
// not yet tried for this request. If every remaining node is marked down it
// still returns one of them (the mark may be stale), so a request fails only
// after real attempts. nil means every node was tried.
func (b *Balancer) Pick(tried map[*Backend]bool) *Backend {
	var healthy, rest []*Backend
	for _, be := range b.backends {
		switch {
		case tried[be]:
		case be.Up():
			healthy = append(healthy, be)
		default:
			rest = append(rest, be)
		}
	}
	cands := healthy
	if len(cands) == 0 {
		cands = rest
	}
	if len(cands) == 0 {
		return nil
	}
	i := b.next.Add(1) - 1
	return cands[i%uint64(len(cands))]
}

// MarkDown takes a backend out of rotation after a failed request.
func (b *Balancer) MarkDown(be *Backend, err error) {
	if be.up.Swap(false) {
		log.Printf("backend %s is DOWN (%v)", be.URL.Host, err)
	}
}

// RunHealthChecks asks every backend GET /health periodically and puts it
// back in (or takes it out of) rotation.
func (b *Balancer) RunHealthChecks(ctx context.Context, every time.Duration) {
	b.checkAll(ctx)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.checkAll(ctx)
		}
	}
}

func (b *Balancer) checkAll(ctx context.Context) {
	var wg sync.WaitGroup
	for _, be := range b.backends {
		wg.Go(func() {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, be.URL.String()+"/health", nil)
			resp, err := b.health.Do(req)
			ok := err == nil && resp.StatusCode == http.StatusOK
			if resp != nil {
				resp.Body.Close()
			}
			if ctx.Err() != nil {
				return
			}
			if ok && !be.up.Swap(true) {
				log.Printf("backend %s is UP", be.URL.Host)
			}
			if !ok {
				if err == nil {
					err = fmt.Errorf("health check answered %s", resp.Status)
				}
				b.MarkDown(be, err)
			}
		})
	}
	wg.Wait()
}
