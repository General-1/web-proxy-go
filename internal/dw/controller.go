package dw

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"webproxy/internal/httpx"
	"webproxy/internal/model"
)

// Controller maps HTTP requests onto Service operations. It only parses the
// request (query, headers, body), calls the service and encodes the reply.
type Controller struct {
	svc  *Service
	node string
}

// NewHandler builds the node's full HTTP handler: routes plus middleware.
// delay adds artificial processing time to every API request, which makes
// concurrency and caching visible in a demo.
func NewHandler(node string, svc *Service, delay time.Duration) http.Handler {
	c := &Controller{svc: svc, node: node}
	return withMiddleware(node, delay, c.routes())
}

func (c *Controller) routes() *http.ServeMux {
	mux := http.NewServeMux()
	// Each API path answers with and without the trailing slash.
	handle := func(method, path string, h http.HandlerFunc) {
		mux.HandleFunc(method+" "+path+"{$}", h)
		mux.HandleFunc(method+" "+strings.TrimSuffix(path, "/"), h)
	}
	handle("GET", "/employee/", c.getEmployee)
	handle("PUT", "/employee/", c.putEmployee)
	handle("POST", "/employee/", c.postEmployee)
	handle("GET", "/employees/", c.listEmployees)
	handle("GET", "/update/employees/", c.updates)
	mux.HandleFunc("PUT /internal/replicate", c.replicate)
	mux.HandleFunc("GET /health", c.health)
	return mux
}

// GET /employee/?id=1
func (c *Controller) getEmployee(w http.ResponseWriter, r *http.Request) {
	f, ok := negotiate(w, r)
	if !ok {
		return
	}
	id, err := queryInt(r, "id", 0, true)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, f, err.Error())
		return
	}
	e, err := c.svc.Get(id)
	if err != nil {
		fail(w, f, err)
		return
	}
	w.Header().Set("Last-Modified", e.UpdatedAt.UTC().Format(http.TimeFormat))
	httpx.Write(w, http.StatusOK, f, e)
}

// GET /employees/?offset=0&limit=4
func (c *Controller) listEmployees(w http.ResponseWriter, r *http.Request) {
	f, ok := negotiate(w, r)
	if !ok {
		return
	}
	offset, err := queryInt(r, "offset", 0, false)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, f, err.Error())
		return
	}
	limit, err := queryInt(r, "limit", DefaultLimit, false)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, f, err.Error())
		return
	}
	page, err := c.svc.List(offset, limit)
	if err != nil {
		fail(w, f, err)
		return
	}
	httpx.Write(w, http.StatusOK, f, page)
}

// PUT /employee/ — a data-source node sends a whole record.
// 201 Created for a new id, 200 OK when an existing record is replaced.
func (c *Controller) putEmployee(w http.ResponseWriter, r *http.Request) {
	f, ok := negotiate(w, r)
	if !ok {
		return
	}
	var e model.Employee
	if err := httpx.DecodeBody(w, r, &e); err != nil {
		fail(w, f, err)
		return
	}
	stored, created, err := c.svc.Put(e, r.Header.Get("From"))
	if err != nil {
		fail(w, f, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", fmt.Sprintf("/employee/?id=%d", stored.ID))
	}
	httpx.Write(w, status, f, stored)
}

// POST /employee/?id=1 — a client modifies some fields.
func (c *Controller) postEmployee(w http.ResponseWriter, r *http.Request) {
	f, ok := negotiate(w, r)
	if !ok {
		return
	}
	id, err := queryInt(r, "id", 0, true)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, f, err.Error())
		return
	}
	var p model.EmployeePatch
	if err := httpx.DecodeBody(w, r, &p); err != nil {
		fail(w, f, err)
		return
	}
	e, err := c.svc.Modify(id, p)
	if err != nil {
		fail(w, f, err)
		return
	}
	httpx.Write(w, http.StatusOK, f, e)
}

// GET /update/employees/ with If-Modified-Since — the pull request used by
// data-source nodes (and by peer nodes) to fetch what changed. Without the
// header every record is returned. 304 Not Modified when nothing changed.
func (c *Controller) updates(w http.ResponseWriter, r *http.Request) {
	f, ok := negotiate(w, r)
	if !ok {
		return
	}
	var since time.Time
	if h := r.Header.Get("If-Modified-Since"); h != "" {
		t, err := http.ParseTime(h)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, f, "If-Modified-Since is not a valid HTTP date")
			return
		}
		since = t.UTC()
	}
	ch := c.svc.Changes(since)
	w.Header().Set("Last-Modified", ch.AsOf.Format(http.TimeFormat))
	w.Header().Set("Cache-Control", "no-store")
	if len(ch.Items) == 0 {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	httpx.Write(w, http.StatusOK, f, ch)
}

// PUT /internal/replicate — a peer node pushes a version it just wrote.
// Not part of the public API: the proxy refuses /internal/ paths.
func (c *Controller) replicate(w http.ResponseWriter, r *http.Request) {
	var e model.Employee
	if err := httpx.DecodeBody(w, r, &e); err != nil {
		fail(w, httpx.JSON, err)
		return
	}
	applied, err := c.svc.Merge(e)
	if err != nil {
		fail(w, httpx.JSON, err)
		return
	}
	if applied {
		log.Printf("sync: applied employee %d pushed by %s", e.ID, r.Header.Get("X-Sync-From"))
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *Controller) health(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, http.StatusOK, httpx.JSON, map[string]any{
		"node": c.node, "status": "ok", "employees": c.svc.Count(),
	})
}

// negotiate picks XML or JSON from the Accept header, or answers 406.
func negotiate(w http.ResponseWriter, r *http.Request) (httpx.Format, bool) {
	f, ok := httpx.Negotiate(r.Header.Get("Accept"))
	if !ok {
		httpx.Error(w, http.StatusNotAcceptable, httpx.JSON,
			"cannot produce "+r.Header.Get("Accept")+"; supported: application/json, application/xml")
		return "", false
	}
	return f, true
}

// fail turns an error into the matching HTTP status.
func fail(w http.ResponseWriter, f httpx.Format, err error) {
	var ve *ValidationError
	var se *httpx.StatusError
	switch {
	case errors.Is(err, ErrNotFound):
		httpx.Error(w, http.StatusNotFound, f, err.Error())
	case errors.As(err, &ve):
		httpx.Error(w, http.StatusBadRequest, f, ve.Msg)
	case errors.As(err, &se):
		httpx.Error(w, se.Status, f, se.Msg)
	default:
		log.Printf("internal error: %v", err)
		httpx.Error(w, http.StatusInternalServerError, f, "internal error")
	}
}

func queryInt(r *http.Request, name string, def int, required bool) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		if required {
			return 0, fmt.Errorf("query parameter %q is required", name)
		}
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("query parameter %q must be an integer", name)
	}
	return n, nil
}

// statusRecorder remembers the status code for the access log.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wrote {
		s.status, s.wrote = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wrote {
		s.status, s.wrote = http.StatusOK, true
	}
	return s.ResponseWriter.Write(b)
}

// withMiddleware adds, around every request: the X-Served-By header (so a
// client behind the proxy can see which node answered), the optional delay,
// panic recovery and an access log line that shows how many requests are
// being processed at the same moment (thread-per-request in action).
func withMiddleware(node string, delay time.Duration, next http.Handler) http.Handler {
	var inFlight atomic.Int64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		quiet := r.URL.Path == "/health" || strings.HasPrefix(r.URL.Path, "/internal/")
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if v := recover(); v != nil {
				log.Printf("panic serving %s %s: %v\n%s", r.Method, r.URL, v, debug.Stack())
				if !rec.wrote {
					httpx.Error(rec, http.StatusInternalServerError, httpx.JSON, "internal error")
				}
			}
			if !quiet {
				log.Printf("%s %s from %s -> %d in %s (in flight: %d)",
					r.Method, r.URL.RequestURI(), who(r), rec.status, time.Since(start).Round(time.Millisecond), n)
			}
		}()
		w.Header().Set("X-Served-By", node)
		if delay > 0 && !quiet {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		next.ServeHTTP(rec, r)
	})
}

func who(r *http.Request) string {
	if from := r.Header.Get("From"); from != "" {
		return from
	}
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		return fwd + " via proxy"
	}
	return r.RemoteAddr
}
