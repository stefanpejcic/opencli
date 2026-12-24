package extdata

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func settings(t *testing.T, body string) {
	t.Helper()
	old := config
	t.Cleanup(func() { config = old })
	config = filepath.Join(t.TempDir(), "openpanel.config")
	if err := os.WriteFile(config, []byte("[PANEL]\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func master(t *testing.T, body string, found, ok bool) *int {
	t.Helper()
	old, calls := fromMaster, 0
	t.Cleanup(func() { fromMaster = old })
	fromMaster = func(string, time.Duration) ([]byte, bool, bool) {
		calls++
		return []byte(body), found, ok
	}
	return &calls
}

func TestMasterIsAskedFirst(t *testing.T) {
	direct := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct++
		w.Write([]byte("direct"))
	}))
	defer srv.Close()

	master(t, "from the master", true, true)
	if b, err := Get(srv.URL, time.Second); err != nil || string(b) != "from the master" || direct != 0 {
		t.Fatalf("%q %v, direct requests: %d", b, err, direct)
	}
	master(t, "", false, true)
	if _, err := Get(srv.URL, time.Second); err != ErrNotFound || direct != 0 {
		t.Fatalf("missing on the master: %v, direct requests: %d", err, direct)
	}
	master(t, "", false, false)
	if b, err := Get(srv.URL, time.Second); err != nil || string(b) != "direct" || direct != 1 {
		t.Fatalf("master is down: %q %v, direct requests: %d", b, err, direct)
	}
}

func TestEOLBase(t *testing.T) {
	for set, want := range map[string]string{
		"":                             EOLURL,
		"eol_url=\n":                   EOLURL,
		"eol_url=nonsense\n":           EOLURL,
		"eol_url=off\n":                "",
		"eol_url=\"OFF\"\n":            "",
		"eol_url=https://e.test/api\n": "https://e.test/api/",
	} {
		settings(t, set)
		if got := EOLBase(); got != want {
			t.Errorf("%q: got %q, want %q", set, got, want)
		}
	}
}

func TestOnlyRealListsAreAccepted(t *testing.T) {
	good4 := "173.245.48.0/20\n103.21.244.0/22\n103.22.200.0/22\n103.31.4.0/22\n141.101.64.0/18\n"
	for name, c := range map[string]struct {
		body string
		ok   bool
	}{
		"ranges":             {good4, true},
		"an error page":      {"<html>some error page with words</html>", false},
		"too wide":           {good4 + "0.0.0.0/0\n", false},
		"ipv6 in ipv4 list":  {good4 + "2400:cb00::/32\n", false},
		"cut off":            {"173.245.48.0/20\n", false},
		"config in the list": {good4 + "1.1.1.1/32}\n", false},
	} {
		master(t, c.body, true, true)
		if _, err := ranges("ips-v4", 4); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	master(t, "<html>", true, true)
	if _, err := SuffixList(); err == nil || !strings.Contains(err.Error(), "not a suffix list") {
		t.Errorf("an error page was taken for the suffix list: %v", err)
	}
	master(t, "// ===BEGIN ICANN DOMAINS===\ncom\nrs\n", true, true)
	if _, err := SuffixList(); err != nil {
		t.Error(err)
	}
}

func TestListsCanBeTurnedOff(t *testing.T) {
	calls := master(t, "// ===BEGIN ICANN DOMAINS===\ncom\n", true, true)
	settings(t, "suffix_list=no\ncloudflare_ranges=off\n")
	if _, err := SuffixList(); err != ErrOff {
		t.Errorf("suffix list: %v", err)
	}
	if _, _, err := CloudflareRanges(); err != ErrOff {
		t.Errorf("cloudflare ranges: %v", err)
	}
	if *calls != 0 {
		t.Errorf("%d requests while both are off", *calls)
	}
}
