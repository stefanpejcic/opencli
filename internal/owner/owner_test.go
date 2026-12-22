package owner

import "testing"

func TestMissingNotCached(t *testing.T) {
	Reset()
	defer func(l func(string) string) { Lookup = l; Reset() }(Lookup)
	db := map[string]string{}
	Lookup = func(d string) string { return db[d] }
	if Domain("example.com") != "" {
		t.Fatal("owner before the domain exists")
	}
	db["example.com"] = "alice"
	if got := Domain("Example.com."); got != "alice" {
		t.Fatalf("added domain: got %q", got)
	}
	db["example.com"] = "bob"
	if got := Domain("example.com"); got != "alice" {
		t.Fatalf("cached owner: got %q", got)
	}
	if got := Fresh("example.com"); got != "bob" || Domain("example.com") != "bob" {
		t.Fatalf("fresh: got %q", got)
	}
}
