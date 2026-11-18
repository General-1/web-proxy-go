package httpx

import "testing"

func TestNegotiate(t *testing.T) {
	cases := []struct {
		accept string
		want   Format
		ok     bool
	}{
		{"", JSON, true},
		{"application/json", JSON, true},
		{"application/xml", XML, true},
		{"text/xml", XML, true},
		{"*/*", JSON, true},
		{"*/*, application/xml", XML, true}, // concrete beats wildcard on a tie
		{"application/json;q=0.5, application/xml", XML, true},
		{"application/xml;q=0.2, application/json;q=0.9", JSON, true},
		{"text/html", "", false},
		{"application/xml;q=0", "", false},
		{"text/html, application/xml;q=0.1", XML, true},
	}
	for _, c := range cases {
		got, ok := Negotiate(c.accept)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("Negotiate(%q) = %q, %v; want %q, %v", c.accept, got, ok, c.want, c.ok)
		}
	}
}

func TestFormatOfContentType(t *testing.T) {
	for ct, want := range map[string]Format{
		"application/json":                JSON,
		"application/json; charset=utf-8": JSON,
		"application/xml":                 XML,
		"text/xml; charset=utf-8":         XML,
	} {
		if got, err := FormatOfContentType(ct); err != nil || got != want {
			t.Errorf("FormatOfContentType(%q) = %q, %v", ct, got, err)
		}
	}
	for _, ct := range []string{"", "text/plain", "garbage;;"} {
		if _, err := FormatOfContentType(ct); err == nil {
			t.Errorf("FormatOfContentType(%q) accepted", ct)
		}
	}
}
