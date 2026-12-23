package domainsadd

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWWWPairs(t *testing.T) {
	caddySitesDir, caddySuspendedDir = t.TempDir(), t.TempDir()
	site := func(d string) string {
		return "http://" + d + ", http://www." + d + " {\n}\n\nhttps://" + d + ", https://www." + d + " {\n}\n"
	}
	write := func(dir, d, s string) { os.WriteFile(filepath.Join(dir, d+".conf"), []byte(s), 0o644) }
	read := func(dir, d string) string { b, _ := os.ReadFile(filepath.Join(dir, d+".conf")); return string(b) }

	for _, d := range []string{"example.com", "www.example.com", "alone.com", "www.only.com"} {
		write(caddySitesDir, d, site(d))
	}
	// suspended: the live file is the notice, the real one is in the other folder
	write(caddySitesDir, "susp.com", "susp.com, *.susp.com {\n}\n")
	write(caddySitesDir, "www.susp.com", site("www.susp.com"))
	write(caddySuspendedDir, "susp.com", site("susp.com"))

	if got := splitWWWPairs(); !slices.Equal(got, []string{"example.com", "susp.com"}) {
		t.Fatalf("fixed %v", got)
	}
	bare := "http://example.com {\n}\n\nhttps://example.com {\n}\n"
	if got := read(caddySitesDir, "example.com"); got != bare {
		t.Errorf("example.com = %q", got)
	}
	if got := read(caddySuspendedDir, "susp.com"); got != "http://susp.com {\n}\n\nhttps://susp.com {\n}\n" {
		t.Errorf("suspended copy = %q", got)
	}
	for _, d := range []string{"www.example.com", "alone.com", "www.only.com"} {
		if got := read(caddySitesDir, d); got != site(d) {
			t.Errorf("%s changed: %q", d, got)
		}
	}
	if got := splitWWWPairs(); len(got) != 0 {
		t.Errorf("second run fixed %v", got)
	}
	if !setWWW("example.com", true) || read(caddySitesDir, "example.com") != site("example.com") {
		t.Errorf("www not put back: %q", read(caddySitesDir, "example.com"))
	}
}

func TestAdaptError(t *testing.T) {
	refused := `Error: ambiguous site definition: https://www.example.com`
	if got := adaptError("{\"level\":\"warn\",\"msg\":\"not formatted\"}\n" + refused + "\n"); got != refused {
		t.Errorf("got %q", got)
	}
	if got := adaptError("{\"level\":\"warn\",\"msg\":\"Import file is empty\"}\n"); got != "" {
		t.Errorf("a warning isn't a refusal: %q", got)
	}
}

func TestMailParent(t *testing.T) {
	for d, want := range map[string]string{"mail.example.com": "example.com", "webmail.a.example.com": "a.example.com", "example.com": "", "mailer.example.com": ""} {
		if got := mailParent(d); got != want {
			t.Errorf("mailParent(%s) = %q, want %q", d, got, want)
		}
	}
}
