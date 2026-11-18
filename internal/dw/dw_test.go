package dw

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"webproxy/internal/model"
)

func newNode(t *testing.T) (*httptest.Server, *Service) {
	t.Helper()
	svc := NewService(NewStore())
	srv := httptest.NewServer(NewHandler("test", svc, 0))
	t.Cleanup(srv.Close)
	return srv, svc
}

type reply struct {
	status int
	header http.Header
	body   string
}

func do(t *testing.T, method, url, body string, headers ...string) reply {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header, string(b)}
}

const ana = `{"id":1,"name":"Ana","position":"Dev","department":"Eng","salary":100}`

func TestPutGetJSONAndXML(t *testing.T) {
	srv, _ := newNode(t)

	r := do(t, "PUT", srv.URL+"/employee/", ana, "Content-Type", "application/json", "From", "src@host")
	if r.status != http.StatusCreated || r.header.Get("Location") != "/employee/?id=1" {
		t.Fatalf("first PUT: %d %v %s", r.status, r.header, r.body)
	}
	if r = do(t, "PUT", srv.URL+"/employee", ana, "Content-Type", "application/json"); r.status != http.StatusOK {
		t.Fatalf("second PUT (replace) should be 200, got %d", r.status)
	}

	r = do(t, "GET", srv.URL+"/employee/?id=1", "", "Accept", "application/json")
	var e model.Employee
	if err := json.Unmarshal([]byte(r.body), &e); err != nil || e.Name != "Ana" {
		t.Fatalf("GET json: %d %s", r.status, r.body)
	}

	r = do(t, "GET", srv.URL+"/employee/?id=1", "", "Accept", "application/xml")
	if r.status != 200 || !strings.HasPrefix(r.header.Get("Content-Type"), "application/xml") || !strings.Contains(r.body, "<name>Ana</name>") {
		t.Fatalf("GET xml: %d %s %s", r.status, r.header.Get("Content-Type"), r.body)
	}

	xmlBody := `<employee><id>2</id><name>Ion</name><salary>50</salary></employee>`
	if r = do(t, "PUT", srv.URL+"/employee/", xmlBody, "Content-Type", "application/xml"); r.status != http.StatusCreated {
		t.Fatalf("PUT xml: %d %s", r.status, r.body)
	}
}

func TestErrors(t *testing.T) {
	srv, _ := newNode(t)
	do(t, "PUT", srv.URL+"/employee/", ana, "Content-Type", "application/json")

	cases := []struct {
		name, method, path, body string
		headers                  []string
		want                     int
	}{
		{"missing id", "GET", "/employee/", "", nil, 400},
		{"id not a number", "GET", "/employee/?id=abc", "", nil, 400},
		{"unknown id", "GET", "/employee/?id=99", "", nil, 404},
		{"unsupported Accept", "GET", "/employee/?id=1", "", []string{"Accept", "text/html"}, 406},
		{"no Content-Type", "PUT", "/employee/", ana, nil, 415},
		{"text/plain body", "PUT", "/employee/", "hi", []string{"Content-Type", "text/plain"}, 415},
		{"broken JSON", "PUT", "/employee/", "{bad", []string{"Content-Type", "application/json"}, 400},
		{"unknown field", "PUT", "/employee/", `{"id":3,"name":"X","boss":1}`, []string{"Content-Type", "application/json"}, 400},
		{"invalid record", "PUT", "/employee/", `{"id":-1,"name":""}`, []string{"Content-Type", "application/json"}, 400},
		{"broken XML", "PUT", "/employee/", "<employee><id>", []string{"Content-Type", "application/xml"}, 400},
		{"empty patch", "POST", "/employee/?id=1", `{}`, []string{"Content-Type", "application/json"}, 400},
		{"patch unknown id", "POST", "/employee/?id=42", `{"salary":1}`, []string{"Content-Type", "application/json"}, 404},
		{"bad limit", "GET", "/employees/?limit=0", "", nil, 400},
		{"wrong method", "DELETE", "/employee/?id=1", "", nil, 405},
	}
	for _, c := range cases {
		r := do(t, c.method, srv.URL+c.path, c.body, c.headers...)
		if r.status != c.want {
			t.Errorf("%s: got %d, want %d (%s)", c.name, r.status, c.want, r.body)
		}
	}
}

func TestPostPatchAndList(t *testing.T) {
	srv, _ := newNode(t)
	for i := 1; i <= 6; i++ {
		do(t, "PUT", srv.URL+"/employee/", fmt.Sprintf(`{"id":%d,"name":"E%d","salary":10}`, i, i), "Content-Type", "application/json")
	}
	r := do(t, "POST", srv.URL+"/employee/?id=3", `<employee><salary>999</salary></employee>`, "Content-Type", "application/xml")
	var e model.Employee
	if err := json.Unmarshal([]byte(r.body), &e); err != nil || e.Salary != 999 || e.Name != "E3" {
		t.Fatalf("POST: %d %s", r.status, r.body)
	}

	r = do(t, "GET", srv.URL+"/employees/?offset=1&limit=4", "")
	var page model.EmployeeList
	if err := json.Unmarshal([]byte(r.body), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 6 || len(page.Items) != 4 || page.Items[0].ID != 2 || page.Items[3].ID != 5 {
		t.Fatalf("page: %+v", page)
	}
}

func TestUpdatesPull(t *testing.T) {
	srv, _ := newNode(t)
	do(t, "PUT", srv.URL+"/employee/", ana, "Content-Type", "application/json")

	r := do(t, "GET", srv.URL+"/update/employees/", "")
	if r.status != 200 || !strings.Contains(r.body, `"Ana"`) || r.header.Get("Last-Modified") == "" {
		t.Fatalf("first pull: %d %s", r.status, r.body)
	}
	future := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	if r = do(t, "GET", srv.URL+"/update/employees/", "", "If-Modified-Since", future); r.status != http.StatusNotModified {
		t.Fatalf("pull with nothing new should be 304, got %d", r.status)
	}
	if r = do(t, "GET", srv.URL+"/update/employees/", "", "If-Modified-Since", "yesterday"); r.status != 400 {
		t.Fatalf("bad date should be 400, got %d", r.status)
	}
}

// Many goroutines write and read at the same time: every write must survive
// (no lost updates, no crash on concurrent map access).
func TestConcurrentRequests(t *testing.T) {
	srv, svc := newNode(t)
	do(t, "PUT", srv.URL+"/employee/", `{"id":1000,"name":"Counter","salary":0}`, "Content-Type", "application/json")
	var wg sync.WaitGroup
	for i := 1; i <= 50; i++ {
		wg.Go(func() {
			body := fmt.Sprintf(`{"id":%d,"name":"E%d","salary":1}`, i, i)
			if r := do(t, "PUT", srv.URL+"/employee/", body, "Content-Type", "application/json"); r.status != 201 {
				t.Errorf("PUT %d: %d", i, r.status)
			}
			do(t, "GET", srv.URL+"/employees/?limit=100", "")
			do(t, "POST", srv.URL+"/employee/?id=1000", fmt.Sprintf(`{"position":"p%d"}`, i), "Content-Type", "application/json")
		})
	}
	wg.Wait()
	if n := svc.Count(); n != 51 {
		t.Fatalf("want 51 employees, have %d", n)
	}
}

func TestLastWriterWins(t *testing.T) {
	s := NewStore()
	now := time.Now()
	v1, _ := s.Put(model.Employee{ID: 1, Name: "old"}, now)
	newer := v1
	newer.Name, newer.UpdatedAt = "new", v1.UpdatedAt.Add(time.Second)
	if !s.Merge(newer) {
		t.Fatal("newer version rejected")
	}
	older := v1
	older.Name = "stale"
	if s.Merge(older) {
		t.Fatal("older version accepted")
	}
	if e, _ := s.Get(1); e.Name != "new" {
		t.Fatalf("have %q", e.Name)
	}
}

// lazyServer lets nodes know each other's URL before their handlers exist.
func lazyServer(t *testing.T) (*httptest.Server, *http.Handler) {
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	return srv, &h
}

func TestSyncPushAndPull(t *testing.T) {
	srvA, hA := lazyServer(t)
	srvB, hB := lazyServer(t)
	svcA, svcB := NewService(NewStore()), NewService(NewStore())
	NewSync("a", []string{srvB.URL}, svcA)
	NewSync("b", []string{srvA.URL}, svcB)
	*hA, *hB = NewHandler("a", svcA, 0), NewHandler("b", svcB, 0)

	// push: a write on A is on B before the PUT returns
	do(t, "PUT", srvA.URL+"/employee/", ana, "Content-Type", "application/json")
	if r := do(t, "GET", srvB.URL+"/employee/?id=1", ""); r.status != 200 || r.header.Get("X-Served-By") != "b" {
		t.Fatalf("B does not have the record pushed by A: %d %s", r.status, r.body)
	}
	do(t, "POST", srvB.URL+"/employee/?id=1", `{"salary":555}`, "Content-Type", "application/json")
	if e, _ := svcA.Get(1); e.Salary != 555 {
		t.Fatalf("A did not get B's modification: %+v", e)
	}

	// pull: a node that starts later catches up from its peer
	svcC := NewService(NewStore())
	NewSync("c", []string{srvA.URL}, svcC).PullAll(t.Context())
	if e, err := svcC.Get(1); err != nil || e.Salary != 555 {
		t.Fatalf("C did not catch up: %+v %v", e, err)
	}
}
