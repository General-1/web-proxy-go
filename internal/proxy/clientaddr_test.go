package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClientAddr(t *testing.T) {
	loopback, _ := ParseTrustedProxies("127.0.0.1/32,::1")
	vpc, _ := ParseTrustedProxies("10.10.0.0/16")

	cases := []struct {
		name    string
		trusted TrustedProxies
		remote  string
		xff     []string
		want    string
	}{
		{"direct client, nothing trusted", nil, "203.0.113.7:5000", nil, "203.0.113.7"},
		{"direct client ignores its own X-Forwarded-For", loopback, "203.0.113.7:5000", []string{"1.2.3.4"}, "203.0.113.7"},
		{"behind nginx on the same machine", loopback, "127.0.0.1:40000", []string{"92.115.24.4"}, "92.115.24.4"},
		{"behind nginx over IPv6 loopback", loopback, "[::1]:40000", []string{"92.115.24.4"}, "92.115.24.4"},
		{"spoofed entry on the left is not believed", loopback, "127.0.0.1:40000", []string{"6.6.6.6, 92.115.24.4"}, "92.115.24.4"},
		{"behind the load balancer", vpc, "10.10.2.33:41000", []string{"92.115.24.4"}, "92.115.24.4"},
		{"two trusted hops", vpc, "10.10.2.33:41000", []string{"92.115.24.4, 10.10.1.5"}, "92.115.24.4"},
		{"several header lines", vpc, "10.10.2.33:41000", []string{"92.115.24.4", "10.10.1.5"}, "92.115.24.4"},
		{"trusted peer without the header", loopback, "127.0.0.1:40000", nil, "127.0.0.1"},
		{"garbage in the header", loopback, "127.0.0.1:40000", []string{"not-an-ip"}, "127.0.0.1"},
		{"task in the VPC calling directly", vpc, "10.10.1.20:36422", nil, "10.10.1.20"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/employees/", nil)
			r.RemoteAddr = c.remote
			for _, v := range c.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := c.trusted.ClientAddr(r); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestParseTrustedProxies(t *testing.T) {
	tp, err := ParseTrustedProxies(" 127.0.0.1/32, ::1 ,10.10.0.0/16,")
	if err != nil || len(tp) != 3 {
		t.Fatalf("got %v, %v", tp, err)
	}
	if tp, err := ParseTrustedProxies(""); err != nil || len(tp) != 0 {
		t.Fatalf("empty list: got %v, %v", tp, err)
	}
	for _, bad := range []string{"10.10.0.0/99", "localhost", "1.2.3"} {
		if _, err := ParseTrustedProxies(bad); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}

// Through the proxy: a request forwarded by a trusted nginx is recorded
// under the real client's IP, not under 127.0.0.1.
func TestClientRecordBehindTrustedProxy(t *testing.T) {
	node := newFakeNode(t, "dw1")
	b, err := NewBalancer([]string{node.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	trusted, _ := ParseTrustedProxies("127.0.0.1/32,::1")
	clients := NewMemoryClients()
	p := New(Config{Balancer: b, Cache: NewMemoryCache(10), Clients: clients, TTL: time.Minute, TrustedProxies: trusted})

	r := httptest.NewRequest(http.MethodGet, "/employee/?id=1", nil)
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("X-Forwarded-For", "92.115.24.4")
	p.ServeHTTP(httptest.NewRecorder(), r)

	list := clients.List(context.Background())
	if len(list) != 1 || list[0].ID != "92.115.24.4" || list[0].Addr != "92.115.24.4" {
		t.Fatalf("clients = %+v, want one record for 92.115.24.4", list)
	}
}
