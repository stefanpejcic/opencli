package domainsadd

import (
	"slices"
	"testing"
)

func TestParentDomains(t *testing.T) {
	for _, c := range []struct {
		domain, apex string
		want         []string
	}{
		{"example.com", "example.com", nil},
		{"mail.shop.example.com", "example.com", []string{"shop.example.com", "example.com"}},
		{"a.example.co.uk", "example.co.uk", []string{"example.co.uk"}},
		{"a.other.com", "example.com", nil},
	} {
		if got := parentDomains(c.domain, c.apex); !slices.Equal(got, c.want) {
			t.Errorf("parentDomains(%s) = %v, want %v", c.domain, got, c.want)
		}
	}
}

func TestForeignOwner(t *testing.T) {
	for _, c := range []struct {
		domain string
		owners map[string]string
		name   string
		always bool
	}{
		{"mail.shop.example.com", map[string]string{"shop.example.com": "bob"}, "shop.example.com", false},
		{"mail.shop.example.com", map[string]string{"shop.example.com": "bob", "example.com": "alice"}, "shop.example.com", false},
		{"x.example.com", map[string]string{"example.com": "bob"}, "example.com", false},
		{"www.shop.example.com", map[string]string{"shop.example.com": "bob"}, "shop.example.com", true},
		{"example.com", map[string]string{"www.example.com": "bob"}, "www.example.com", true},
		{"mail.shop.example.com", map[string]string{"shop.example.com": "alice"}, "", false},
		{"example.com", nil, "", false},
	} {
		name, always := foreignOwner(c.domain, "example.com", "alice", c.owners)
		if name != c.name || always != c.always {
			t.Errorf("foreignOwner(%s, %v) = %q %v, want %q %v", c.domain, c.owners, name, always, c.name, c.always)
		}
	}
}
