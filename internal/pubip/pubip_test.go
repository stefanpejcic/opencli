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
	for _, c := range []struct{ name, first, second, want string }{
		{"first answers", answer(200, "203.0.113.1", 0), backup, "203.0.113.1"},
		{"first is slow", answer(200, "203.0.113.1", 2*time.Second), backup, "203.0.113.2"},
		{"first is an error", down, backup, "203.0.113.2"},
		{"error page with 200", answer(200, "<html>", 0), backup, "203.0.113.2"},
		{"ipv6 answer to an ipv4 question", answer(200, "2001:db8::1", 0), backup, "203.0.113.2"},
		{"both are down", down, down, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			old := sources
			defer func() { sources = old }()
			sources = []source{{c.first, 200 * time.Millisecond}, {c.second, time.Second}}
			if got := Lookup(); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}
