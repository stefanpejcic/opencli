package owner

import (
	"errors"
	"testing"
)

func TestMissingNotCached(t *testing.T) {
	Reset()
	defer func(l func(string) (string, error)) { Lookup = l; Reset() }(Lookup)
	db := map[string]string{}
	var down error
	Lookup = func(d string) (string, error) { return db[d], down }
	get := func(f func(string) (string, error), d string) string {
		u, err := f(d)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	if get(Domain, "example.com") != "" {
		t.Fatal("owner before the domain exists")
	}
	db["example.com"] = "alice"
	if got := get(Domain, "Example.com."); got != "alice" {
		t.Fatalf("added domain: got %q", got)
	}
	db["example.com"] = "bob"
	if got := get(Domain, "example.com"); got != "alice" {
		t.Fatalf("cached owner: got %q", got)
	}
	if got := get(Fresh, "example.com"); got != "bob" || get(Domain, "example.com") != "bob" {
		t.Fatalf("fresh: got %q", got)
	}
	down = errors.New("no database")
	if _, err := Fresh("example.com"); err == nil {
		t.Fatal("a failed lookup looks like a domain nobody owns")
	}
}
