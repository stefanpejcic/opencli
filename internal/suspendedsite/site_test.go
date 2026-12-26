package suspendedsite

import (
	"os"
	"strings"
	"testing"
)

const tpl = "<DOMAIN_NAME>, *.<DOMAIN_NAME> {\n\n  route {\n    rewrite * /suspended_domain.html\n  }\n  tls {\n    on_demand\n  }\n}\n"

func TestRender(t *testing.T) {
	for name, c := range map[string]struct{ original, want string }{
		"no original": {"", "example.com, www.example.com {"},
		"with www":    {"http://example.com, http://www.example.com {\n}\nhttps://example.com, https://www.example.com {\n}\n", "example.com, www.example.com {"},
		"without www": {"http://example.com {\n}\nhttps://example.com {\n}\n", "example.com {"},
		"wildcard":    {"https://example.com, https://*.example.com {\n}\n", "example.com, *.example.com {"},
		"only named":  {"# www.example.com {\nexample.com {\n  redir https://www.example.com{uri}\n}\n", "example.com {"},
		"other www":   {"example.com, www.example.com.au {\n}\n", "example.com {"},
	} {
		for _, in := range []string{tpl, strings.Replace(tpl, "*.<", "www.<", 1)} {
			if got, _, _ := strings.Cut(Render(in, "example.com", c.original), "\n"); got != c.want {
				t.Errorf("%s: got %q, want %q", name, got, c.want)
			}
		}
	}
}

func TestDropWildcards(t *testing.T) {
	DomainsDir, OriginalsDir = t.TempDir()+"/", t.TempDir()+"/"
	old := func(d string) string { return "# suspended_by: admin\n" + strings.ReplaceAll(tpl, "<DOMAIN_NAME>", d) }
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(DomainsDir+"a.com.conf", old("a.com"))
	write(OriginalsDir+"a.com.conf", "https://a.com, https://www.a.com {\n}\n")
	write(DomainsDir+"wild.com.conf", old("wild.com"))
	write(OriginalsDir+"wild.com.conf", "https://wild.com, https://*.wild.com {\n}\n")
	live := "live.com, *.live.com {\n  respond ok\n}\n"
	write(DomainsDir+"live.com.conf", live)

	if got := DropWildcards(); len(got) != 1 || got[0] != "a.com" {
		t.Fatalf("changed %v", got)
	}
	b, _ := os.ReadFile(DomainsDir + "a.com.conf")
	if want := strings.Replace(old("a.com"), "*.a.com", "www.a.com", 1); string(b) != want {
		t.Errorf("got:\n%s", b)
	}
	if b, _ := os.ReadFile(DomainsDir + "live.com.conf"); string(b) != live {
		t.Errorf("a site that isn't suspended changed:\n%s", b)
	}
	if got := DropWildcards(); got != nil {
		t.Errorf("second run changed %v", got)
	}
}
