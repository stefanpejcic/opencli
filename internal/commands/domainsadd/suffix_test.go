package domainsadd

import "testing"

func TestMatchSuffix(t *testing.T) {
	list := []string{"// comment", "", "com", "uk", "co.uk"}
	for _, c := range []struct {
		domain string
		anyTLD bool
		want   string
	}{
		{"example.com", false, "com"},
		{"shop.example.co.uk", false, "co.uk"},
		{"example.dummy", false, ""},
		{"example.dummy", true, "dummy"},
		{"shop.example.dummy", true, "dummy"},
		{"shop.example.co.uk", true, "co.uk"},
	} {
		if got := matchSuffix(c.domain, list, c.anyTLD); got != c.want {
			t.Errorf("%s (any %v): got %q, want %q", c.domain, c.anyTLD, got, c.want)
		}
	}
	if got := matchSuffix("example.co.uk", nil, true); got != "uk" {
		t.Errorf("no list on disk: got %q", got)
	}
}
