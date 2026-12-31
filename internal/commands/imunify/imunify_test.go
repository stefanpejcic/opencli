package imunify

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAddIgnorePatternsOnlyMissing(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ignored.txt")
	os.WriteFile(p, []byte("# comment\n^/home/(.*)/docker-data/image/(.*)\n/mine"), 0o644)
	for range 2 {
		if err := addIgnorePatterns(p); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(p)
		want := "# comment\n^/home/(.*)/docker-data/image/(.*)\n/mine\n^/home/(.*)/docker-data/containers/(.*)\n^/home/(.*)/docker-data/overlay/(.*)\n"
		if string(raw) != want {
			t.Fatalf("got %q", raw)
		}
	}
	fresh := filepath.Join(t.TempDir(), "ignored.txt")
	if err := addIgnorePatterns(fresh); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(fresh); strings.Count(string(raw), "\n") != 3 {
		t.Fatalf("got %q", raw)
	}
	if addIgnorePatterns(filepath.Join(t.TempDir(), "no", "ignored.txt")) == nil {
		t.Fatal("no error without the folder")
	}
}

func TestAddServiceOnce(t *testing.T) {
	p := filepath.Join(t.TempDir(), "services.json")
	os.WriteFile(p, []byte("[\n    {\n        \"name\": \"Caddy\"\n    }\n]\n"), 0o644)
	addService(p)
	addService(p)
	raw, _ := os.ReadFile(p)
	var list []map[string]string
	if err := json.Unmarshal(raw, &list); err != nil || len(list) != 2 {
		t.Fatalf("got %d services, %v: %s", len(list), err, raw)
	}
}

func TestRepeatedInstallKeepsSchedule(t *testing.T) {
	set := "MALWARE_SCANNING:\n  hyperscan: true\nMALWARE_SCAN_SCHEDULE:\n  hour: 6\n  interval: week\n"
	for _, tc := range []struct {
		installed bool
		config    string
		want      bool
	}{
		{false, "", true}, {false, set, true}, {true, "", true}, {true, "MALWARE_SCANNING:\n  hyperscan: true\n", true},
		{true, set, false}, {true, "MALWARE_SCAN_SCHEDULE:\n  hour: 6\n", false},
	} {
		if got := needsSchedule(tc.installed, tc.config); got != tc.want {
			t.Errorf("installed %v, %q: got %v", tc.installed, tc.config, got)
		}
	}
}
