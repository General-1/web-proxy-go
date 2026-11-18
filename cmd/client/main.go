// Client node: reads and modifies employees through the proxy.
//
//	go run ./cmd/client get   -id 1 -format xml
//	go run ./cmd/client list  -offset 0 -limit 4
//	go run ./cmd/client post  -id 1 -salary 5000 -position "Team lead"
//	go run ./cmd/client bench -n 200 -c 20 -path "/employee/?id=1"
//	go run ./cmd/client raw   -method POST -path "/employee/?id=1" -type text/plain -body hello
//	go run ./cmd/client stats
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"webproxy/internal/httpx"
	"webproxy/internal/model"
)

type common struct {
	target   string
	format   string
	clientID string
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.target, "target", "http://localhost:8080", "proxy (or DW node) URL")
	fs.StringVar(&c.format, "format", "json", "response format: json or xml")
	fs.StringVar(&c.clientID, "client", "", "client id sent as X-Client-ID (the proxy tracks clients by it)")
}

func (c *common) fmt() httpx.Format {
	f, err := httpx.ParseFormat(c.format)
	if err != nil {
		fail(err)
	}
	return f
}

func (c *common) request(method, path string, body []byte, contentType string) *http.Request {
	var r io.Reader = http.NoBody
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, strings.TrimRight(c.target, "/")+path, r)
	if err != nil {
		fail(err)
	}
	req.Header.Set("Accept", c.fmt().MediaType())
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.clientID != "" {
		req.Header.Set("X-Client-ID", c.clientID)
	}
	return req
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd, args := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	var c common
	c.register(fs)

	switch cmd {
	case "get":
		id := fs.Int("id", 1, "employee id")
		_ = fs.Parse(args)
		show(c.request(http.MethodGet, fmt.Sprintf("/employee/?id=%d", *id), nil, ""))

	case "list":
		offset := fs.Int("offset", 0, "records to skip")
		limit := fs.Int("limit", 4, "records to return")
		_ = fs.Parse(args)
		show(c.request(http.MethodGet, fmt.Sprintf("/employees/?offset=%d&limit=%d", *offset, *limit), nil, ""))

	case "post":
		id := fs.Int("id", 1, "employee id")
		name := fs.String("name", "", "new name")
		position := fs.String("position", "", "new position")
		department := fs.String("department", "", "new department")
		salary := fs.String("salary", "", "new salary")
		_ = fs.Parse(args)
		// Only the flags actually given go into the patch.
		var p model.EmployeePatch
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "name":
				p.Name = name
			case "position":
				p.Position = position
			case "department":
				p.Department = department
			case "salary":
				v, err := strconv.ParseFloat(*salary, 64)
				if err != nil {
					fail(fmt.Errorf("salary must be a number"))
				}
				p.Salary = &v
			}
		})
		f := c.fmt()
		body, err := httpx.Marshal(f, p)
		if err != nil {
			fail(err)
		}
		show(c.request(http.MethodPost, fmt.Sprintf("/employee/?id=%d", *id), body, f.ContentType()))

	case "raw":
		method := fs.String("method", "GET", "HTTP method")
		path := fs.String("path", "/employees/", "path and query")
		accept := fs.String("accept", "", "Accept header (overrides -format)")
		ctype := fs.String("type", "", "Content-Type header")
		body := fs.String("body", "", "request body")
		_ = fs.Parse(args)
		var b []byte
		if *body != "" {
			b = []byte(*body)
		}
		req := c.request(strings.ToUpper(*method), *path, b, *ctype)
		if *accept != "" {
			req.Header.Set("Accept", *accept)
		}
		show(req)

	case "bench":
		n := fs.Int("n", 100, "number of requests")
		conc := fs.Int("c", 10, "concurrent requests")
		path := fs.String("path", "/employees/?offset=0&limit=4", "path and query to GET")
		_ = fs.Parse(args)
		bench(&c, *path, *n, *conc)

	case "stats":
		_ = fs.Parse(args)
		req := c.request(http.MethodGet, "/proxy/stats", nil, "")
		req.Header.Set("Accept", "application/json")
		show(req)

	default:
		usage()
	}
}

var shownHeaders = []string{"Content-Type", "X-Served-By", "X-Cache", "Age", "Last-Modified", "Location", "Via", "X-Request-ID"}

func show(req *http.Request) {
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fail(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	fmt.Printf("%s %s\n", req.Method, req.URL)
	fmt.Printf("HTTP %s  (%s)\n", resp.Status, time.Since(start).Round(time.Millisecond))
	for _, h := range shownHeaders {
		if v := resp.Header.Get(h); v != "" {
			fmt.Printf("%s: %s\n", h, v)
		}
	}
	fmt.Println()
	fmt.Println(strings.TrimSpace(string(body)))
}

// bench sends n GETs with conc of them in flight at once, then prints which
// node served them, how many came from the proxy cache, and the timing.
func bench(c *common, path string, n, conc int) {
	type result struct {
		status, servedBy, cache string
		took                    time.Duration
		err                     error
	}
	jobs := make(chan struct{})
	results := make(chan result, n)
	var wg sync.WaitGroup
	for range conc {
		wg.Go(func() {
			for range jobs {
				req := c.request(http.MethodGet, path, nil, "")
				start := time.Now()
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					results <- result{err: err}
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				results <- result{
					status:   resp.Status,
					servedBy: resp.Header.Get("X-Served-By"),
					cache:    resp.Header.Get("X-Cache"),
					took:     time.Since(start),
				}
			}
		})
	}
	start := time.Now()
	for range n {
		jobs <- struct{}{}
	}
	close(jobs)
	wg.Wait()
	close(results)
	total := time.Since(start)

	statuses, nodes, caches := map[string]int{}, map[string]int{}, map[string]int{}
	var sum, worst time.Duration
	errs := 0
	for r := range results {
		if r.err != nil {
			errs++
			continue
		}
		statuses[r.status]++
		if r.cache == "" {
			r.cache = "-"
		}
		caches[r.cache]++
		// A cache hit carries the X-Served-By of the node that produced the
		// cached copy, but no node did any work for it.
		if r.cache == "HIT" {
			nodes["(proxy cache)"]++
		} else {
			nodes[r.servedBy]++
		}
		sum += r.took
		worst = max(worst, r.took)
	}
	fmt.Printf("%d requests to %s, %d at a time, in %s\n", n, path, conc, total.Round(time.Millisecond))
	if ok := n - errs; ok > 0 {
		fmt.Printf("average %s, slowest %s\n", (sum / time.Duration(ok)).Round(time.Microsecond), worst.Round(time.Millisecond))
	}
	if errs > 0 {
		fmt.Printf("network errors: %d\n", errs)
	}
	printCounts("status", statuses)
	printCounts("answered by", nodes)
	printCounts("proxy cache (X-Cache)", caches)
}

func printCounts(title string, m map[string]int) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Println(title + ":")
	for _, k := range keys {
		fmt.Printf("  %-20s %d\n", k, m[k])
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: client <command> [flags]

commands:
  get    -id N                         GET /employee/?id=N
  list   -offset N -limit N            GET /employees/?offset=N&limit=N
  post   -id N [-name ..] [-position ..] [-department ..] [-salary ..]
  raw    -method M -path P [-type T] [-accept A] [-body B]   any request (to test errors)
  bench  -n N -c C -path P             N concurrent GETs: load balancing and cache stats
  stats                                the proxy's statistics

common flags: -target URL (default http://localhost:8080), -format json|xml, -client ID`)
	os.Exit(2)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
