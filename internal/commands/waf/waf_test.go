package waf

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const vhost = "example.com {\n    coraza_waf {\n        directives `\n            SecRuleEngine Off\n        `\n    }\n}\n"

func stubReload(t *testing.T, ok bool) *int {
	t.Helper()
	calls := 0
	old := reloadCaddyNow
	reloadCaddyNow = func() bool { calls++; return ok }
	t.Cleanup(func() { reloadCaddyNow = old })
	return &calls
}

func writeVhosts(t *testing.T, names ...string) []string {
	t.Helper()
	dir := t.TempDir()
	var files []string
	for _, n := range names {
		f := filepath.Join(dir, n+".conf")
		if err := os.WriteFile(f, []byte(vhost), 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	return files
}

// the change stays when caddy takes the config
func TestSwitchEngineKeepsChange(t *testing.T) {
	calls := stubReload(t, true)
	files := writeVhosts(t, "a.example.com", "b.example.com")
	if err := switchEngine(files, "On"); err != nil {
		t.Fatalf("switchEngine: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("reload ran %d times, want 1", *calls)
	}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if !strings.Contains(string(b), "            SecRuleEngine On\n") {
			t.Fatalf("%s not switched:\n%s", f, b)
		}
	}
}

// every file goes back when caddy refuses the config
func TestSwitchEngineRestoresOnRefusal(t *testing.T) {
	stubReload(t, false)
	files := writeVhosts(t, "a.example.com", "b.example.com")
	if err := switchEngine(files, "On"); err != errCaddyRefused {
		t.Fatalf("switchEngine = %v, want errCaddyRefused", err)
	}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if string(b) != vhost {
			t.Fatalf("%s not restored:\n%s", f, b)
		}
	}
}

// no vhost on disk means there is nothing for caddy to load
func TestSwitchEngineSkipsReloadWithoutFiles(t *testing.T) {
	calls := stubReload(t, false)
	if err := switchEngine([]string{filepath.Join(t.TempDir(), "missing.conf")}, "On"); err != nil {
		t.Fatalf("switchEngine: %v", err)
	}
	if *calls != 0 {
		t.Fatalf("reload ran %d times, want 0", *calls)
	}
}

// only waf handlers get the marker, at any depth, and the rest of the config is left alone
func TestMarkRules(t *testing.T) {
	cfg := `{"apps":{"http":{"servers":{"srv0":{"listen":[":443"],"routes":[{"handle":[{"handler":"subroute","routes":[{"handle":[{"handler":"waf","directives":"\n  Include /rules/*.conf\n  SecRuleEngine On\n"},{"handler":"reverse_proxy","upstreams":[{"dial":"127.0.0.1:32779"}],"directives":"not a waf"}]}]}]}],"max_header_bytes":1048576}}}}}`
	out, n, err := markRules([]byte(cfg), "1796040000")
	if err != nil {
		t.Fatalf("markRules: %v", err)
	}
	if n != 1 {
		t.Fatalf("marked %d handlers, want 1", n)
	}
	s := string(out)
	if !strings.Contains(s, `"directives":"# rules 1796040000\n\n  Include /rules/*.conf\n  SecRuleEngine On\n"`) {
		t.Fatalf("waf directives not marked:\n%s", s)
	}
	if !strings.Contains(s, `"directives":"not a waf"`) || !strings.Contains(s, `"max_header_bytes":1048576`) {
		t.Fatalf("other values changed:\n%s", s)
	}
}

// a config that isn't JSON is an error, never an empty reload
func TestMarkRulesBadJSON(t *testing.T) {
	if _, _, err := markRules([]byte("Error: adapting config"), "1"); err == nil {
		t.Fatal("markRules accepted bad JSON")
	}
}
