package pubip

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLookup(t *testing.T) {
	answer := func(code int, body string, delay time.Duration) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(code)
			fmt.Fprint(w, body)
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	backup := answer(200, "203.0.113.2\n", 0)
	down := answer(502, "bad gateway", 0)
	for _, c := range []struct{ name, set, first, second, want string }{
		{"the setting wins", answer(200, "203.0.113.7", 0), backup, backup, "203.0.113.7"},
		{"the setting is down", down, backup, down, "203.0.113.2"},
		{"the setting is slow", answer(200, "203.0.113.7", 2*time.Second), backup, down, "203.0.113.2"},
		{"the setting returns a page", answer(200, "<html>", 0), backup, down, "203.0.113.2"},
		{"first answers", "", answer(200, "203.0.113.1", 0), backup, "203.0.113.1"},
		{"first is slow", "", answer(200, "203.0.113.1", 2*time.Second), backup, "203.0.113.2"},
		{"first is an error", "", down, backup, "203.0.113.2"},
		{"error page with 200", "", answer(200, "<html>", 0), backup, "203.0.113.2"},
		{"ipv6 answer to an ipv4 question", "", answer(200, "2001:db8::1", 0), backup, "203.0.113.2"},
		{"both are down", "", down, down, ""},
		{"off asks nobody", Off, backup, backup, ""},
		{"a fixed address asks nobody", "198.51.100.9", backup, backup, "198.51.100.9"},
		{"a fixed ipv6 address says nothing about ipv4", "2001:db8::9", backup, backup, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			old := sources
			defer func() { sources = old }()
			sources = []source{{c.first, 200 * time.Millisecond}, {c.second, time.Second}}
			if got := lookup(c.set, "tcp4"); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestUsable(t *testing.T) {
	for in, want := range map[string]string{
		"https://ip.example.com/":     "https://ip.example.com/",
		`"https://ip.example.com"`:    "https://ip.example.com",
		"":                            "",
		"ip.example.com":              "",
		"off":                         Off,
		`"OFF"`:                       Off,
		"198.51.100.9":                "198.51.100.9",
		"ftp://ip.example.com":        "",
		"https://a.example.com/;id":   "",
		"https://a.example.com/$(id)": "",
	} {
		if got := usable(in); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}
