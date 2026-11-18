package dw

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"webproxy/internal/httpx"
	"webproxy/internal/model"
)

// Sync is the SyncService between warehouse nodes. Behind a load balancer
// a PUT may land on node A and the next GET on node B, so B must have the
// record too. Two mechanisms work together:
//
//   - push: after a local write the node sends the new version to every
//     peer (PUT /internal/replicate) and waits for them, so the change is
//     everywhere before the client gets its reply;
//   - pull: at startup, and then periodically, the node asks every peer
//     GET /update/employees/ with If-Modified-Since. A node that was down
//     catches up this way, and a push that failed is repaired.
//
// Conflicts are resolved by last-writer-wins on UpdatedAt.
type Sync struct {
	node   string
	peers  []string
	svc    *Service
	client *http.Client

	mu    sync.Mutex
	since map[string]time.Time // pull watermark per peer
	up    map[string]bool      // last known reachability, to log changes only
}

func NewSync(node string, peers []string, svc *Service) *Sync {
	s := &Sync{
		node:   node,
		peers:  peers,
		svc:    svc,
		client: &http.Client{Timeout: 2 * time.Second},
		since:  make(map[string]time.Time),
		up:     make(map[string]bool),
	}
	svc.onChange = s.push
	return s
}

// push replicates a local write to every peer in parallel.
func (s *Sync) push(e model.Employee) {
	if len(s.peers) == 0 {
		return
	}
	body, err := json.Marshal(e)
	if err != nil {
		log.Printf("sync: cannot encode employee %d: %v", e.ID, err)
		return
	}
	var wg sync.WaitGroup
	for _, peer := range s.peers {
		wg.Go(func() {
			req, _ := http.NewRequest(http.MethodPut, peer+"/internal/replicate", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Sync-From", s.node)
			resp, err := s.client.Do(req)
			if err != nil {
				s.setUp(peer, false, err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			s.setUp(peer, true, nil)
			if resp.StatusCode != http.StatusNoContent {
				log.Printf("sync: %s refused employee %d: %s", peer, e.ID, resp.Status)
			}
		})
	}
	wg.Wait()
}

// PullAll pulls the changes of every peer once.
func (s *Sync) PullAll(ctx context.Context) {
	for _, peer := range s.peers {
		s.pull(ctx, peer)
	}
}

// Run pulls periodically until ctx is cancelled.
func (s *Sync) Run(ctx context.Context, every time.Duration) {
	if len(s.peers) == 0 || every <= 0 {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.PullAll(ctx)
		}
	}
}

func (s *Sync) pull(ctx context.Context, peer string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, peer+"/update/employees/", nil)
	if err != nil {
		return
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Sync-From", s.node)
	s.mu.Lock()
	since := s.since[peer]
	s.mu.Unlock()
	if !since.IsZero() {
		req.Header.Set("If-Modified-Since", since.Format(http.TimeFormat))
	}

	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			s.setUp(peer, false, err)
		}
		return
	}
	defer resp.Body.Close()
	s.setUp(peer, true, nil)

	var asOf time.Time
	switch resp.StatusCode {
	case http.StatusNotModified:
	case http.StatusOK:
		var ch model.Changes
		if err := httpx.DecodeResponse(resp, &ch); err != nil {
			log.Printf("sync: bad reply from %s: %v", peer, err)
			return
		}
		applied := 0
		for _, e := range ch.Items {
			if ok, _ := s.svc.Merge(e); ok {
				applied++
			}
		}
		if applied > 0 {
			log.Printf("sync: pulled %d change(s) from %s", applied, peer)
		}
	default:
		log.Printf("sync: %s answered %s", peer, resp.Status)
		return
	}
	if t, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
		asOf = t
	}
	if !asOf.IsZero() {
		s.mu.Lock()
		s.since[peer] = asOf
		s.mu.Unlock()
	}
}

// setUp logs only when a peer changes state, so a dead peer does not flood
// the log every few seconds.
func (s *Sync) setUp(peer string, up bool, err error) {
	s.mu.Lock()
	was, known := s.up[peer]
	s.up[peer] = up
	s.mu.Unlock()
	if known && was == up {
		return
	}
	if up {
		log.Printf("sync: peer %s reachable", peer)
	} else {
		log.Printf("sync: peer %s unreachable (%v); it will catch up by pulling when it is back", peer, err)
	}
}
