package proxy

import "testing"

func TestRedisOptions(t *testing.T) {
	cases := []struct {
		in       string
		addr     string
		password string
		tls      bool
	}{
		{"localhost:6379", "localhost:6379", "", false},
		{"redis://:secret@cache:6379/0", "cache:6379", "secret", false},
		{"rediss://:k3y%21@master.demo.euc1.cache.amazonaws.com:6379", "master.demo.euc1.cache.amazonaws.com:6379", "k3y!", true},
	}
	for _, c := range cases {
		opt, err := RedisOptions(c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if opt.Addr != c.addr || opt.Password != c.password || (opt.TLSConfig != nil) != c.tls {
			t.Errorf("%s: got addr=%q password=%q tls=%v", c.in, opt.Addr, opt.Password, opt.TLSConfig != nil)
		}
	}
	for _, bad := range []string{"", "   ", "redis://host:notaport"} {
		if _, err := RedisOptions(bad); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}
