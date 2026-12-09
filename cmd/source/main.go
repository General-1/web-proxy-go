// Data-source node ("employee node"): owns a file of employees (JSON or
// XML), sends them to the warehouse with PUT, then keeps asking for changes
// made by clients with GET /update/employees/ + If-Modified-Since (the
// pull model) and writes those changes back into its file.
//
//	go run ./cmd/source -file data/source-a.json -target http://localhost:8080
//	go run ./cmd/source -file data/source-b.xml  -target http://localhost:8080
package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"webproxy/internal/httpx"
	"webproxy/internal/model"
)

// xmlFile is the layout of an XML source file: <employees><employee>...
type xmlFile struct {
	XMLName xml.Name         `xml:"employees"`
	Items   []model.Employee `xml:"employee"`
}

type source struct {
	file   string
	format httpx.Format
	target string
	from   string
	client *http.Client

	employees []model.Employee
	index     map[int]int // id -> position in employees (the ids this node owns)
}

func main() {
	file := flag.String("file", "data/source-a.json", "employee file (.json or .xml); the format is also used on the wire")
	target := flag.String("target", "http://localhost:8080", "proxy (or DW node) URL")
	name := flag.String("name", "", "node name sent in the From header (default: file name)")
	poll := flag.Duration("poll", 3*time.Second, "how often to pull changes")
	flag.Parse()

	s := &source{
		file:   *file,
		target: strings.TrimRight(*target, "/"),
		client: &http.Client{Timeout: 5 * time.Second},
		index:  make(map[int]int),
	}
	nodeName := *name
	if nodeName == "" {
		nodeName = strings.TrimSuffix(filepath.Base(*file), filepath.Ext(*file))
	}
	host, _ := os.Hostname()
	s.from = nodeName + "@" + host
	log.SetPrefix("[" + nodeName + "] ")
	log.SetFlags(log.Ltime)

	if err := s.load(); err != nil {
		log.Fatalf("cannot load %s: %v", *file, err)
	}
	log.Printf("loaded %d employee(s) from %s (%s)", len(s.employees), *file, s.format)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	for _, e := range s.employees {
		s.putWithRetry(ctx, e)
	}

	var since time.Time
	ticker := time.NewTicker(*poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			since = s.pull(since)
		}
	}
}

func (s *source) load() error {
	data, err := os.ReadFile(s.file)
	if err != nil {
		return err
	}
	switch strings.ToLower(filepath.Ext(s.file)) {
	case ".xml":
		s.format = httpx.XML
		var f xmlFile
		if err := httpx.Unmarshal(bytes.NewReader(data), httpx.XML, &f); err != nil {
			return err
		}
		s.employees = f.Items
	case ".json":
		s.format = httpx.JSON
		if err := httpx.Unmarshal(bytes.NewReader(data), httpx.JSON, &s.employees); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown extension (use .json or .xml)")
	}
	for i, e := range s.employees {
		if err := e.Validate(); err != nil {
			return fmt.Errorf("employee #%d: %v", i+1, err)
		}
		if _, dup := s.index[e.ID]; dup {
			return fmt.Errorf("duplicate id %d", e.ID)
		}
		s.index[e.ID] = i
	}
	return nil
}

// save writes the file atomically (temp file + rename).
func (s *source) save() error {
	var v any = s.employees
	if s.format == httpx.XML {
		v = xmlFile{Items: s.employees}
	}
	data, err := httpx.Marshal(s.format, v)
	if err != nil {
		return err
	}
	tmp := s.file + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.file)
}

// putWithRetry sends one employee, retrying while the target is unreachable.
func (s *source) putWithRetry(ctx context.Context, e model.Employee) {
	backoff := time.Second
	for {
		status, servedBy, err := s.put(e)
		if err == nil {
			log.Printf("PUT employee %d -> %s (served by %s)", e.ID, status, servedBy)
			return
		}
		log.Printf("PUT employee %d failed: %v; retrying in %s", e.ID, err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

func (s *source) put(e model.Employee) (status, servedBy string, err error) {
	body, err := httpx.Marshal(s.format, e)
	if err != nil {
		return "", "", err
	}
	req, _ := http.NewRequest(http.MethodPut, s.target+"/employee/", bytes.NewReader(body))
	req.Header.Set("Content-Type", s.format.ContentType())
	req.Header.Set("Accept", s.format.MediaType())
	req.Header.Set("From", s.from)
	resp, err := s.client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		// A 4xx will not get better by retrying: report it and move on.
		if resp.StatusCode < 500 {
			return resp.Status + " " + strings.TrimSpace(string(msg)), resp.Header.Get("X-Served-By"), nil
		}
		return "", "", fmt.Errorf("%s", resp.Status)
	}
	return resp.Status, resp.Header.Get("X-Served-By"), nil
}

// pull asks for the changes since the last watermark and stores those that
// concern this node's employees. It returns the new watermark.
func (s *source) pull(since time.Time) time.Time {
	req, _ := http.NewRequest(http.MethodGet, s.target+"/update/employees/", nil)
	req.Header.Set("Accept", s.format.MediaType())
	req.Header.Set("From", s.from)
	if !since.IsZero() {
		req.Header.Set("If-Modified-Since", since.Format(http.TimeFormat))
	}
	resp, err := s.client.Do(req)
	if err != nil {
		log.Printf("pull failed: %v", err)
		return since
	}
	defer resp.Body.Close()

	next := since
	if t, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
		next = t
	}
	switch resp.StatusCode {
	case http.StatusNotModified:
		return next
	case http.StatusOK:
	default:
		log.Printf("pull: %s", resp.Status)
		return since
	}

	var ch model.Changes
	if err := httpx.DecodeResponse(resp, &ch); err != nil {
		log.Printf("pull: bad reply: %v", err)
		return since
	}
	changed := 0
	for _, remote := range ch.Items {
		i, mine := s.index[remote.ID]
		if !mine || model.SameData(s.employees[i], remote) {
			continue
		}
		log.Printf("employee %d was modified on the warehouse: %s -> %s",
			remote.ID, describe(s.employees[i]), describe(remote))
		remote.Source = ""
		remote.XMLName = xml.Name{}
		s.employees[i] = remote
		changed++
	}
	if changed > 0 {
		if err := s.save(); err != nil {
			log.Printf("cannot save %s: %v", s.file, err)
		} else {
			log.Printf("saved %d change(s) to %s", changed, s.file)
		}
	}
	return next
}

func describe(e model.Employee) string {
	return fmt.Sprintf("{%s, %s, %s, %.2f}", e.Name, e.Position, e.Department, e.Salary)
}
