package reseller

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func setting(t *testing.T, key string) Setting {
	for _, s := range Settings {
		if s.Key == key {
			return s
		}
	}
	t.Fatalf("no setting %s", key)
	return Setting{}
}

func withDirs(t *testing.T, files map[string]string) {
	oldDir, oldThemes := Dir, ThemesDir
	t.Cleanup(func() { Dir, ThemesDir = oldDir, oldThemes })
	Dir, ThemesDir = t.TempDir(), t.TempDir()
	os.MkdirAll(ThemesDir+"/modern", 0o755)
	os.WriteFile(ThemesDir+"/modern/readme.txt", []byte("Theme Name: Modern\n"), 0o644)
	os.MkdirAll(ThemesDir+"/notatheme", 0o755)
	for name, body := range files {
		os.WriteFile(Dir+"/"+name+".json", []byte(body), 0o644)
	}
}

func TestNormalize(t *testing.T) {
	withDirs(t, nil)
	for _, c := range []struct {
		key, in, want string
		ok            bool
	}{
		{"brand_name", "Agencija Čačak d.o.o. & Co", "Agencija Čačak d.o.o. & Co", true},
		{"brand_name", `a"b`, "", false},
		{"brand_name", "a$HOME", "", false},
		{"brand_name", "a\nb", "", false},
		{"brand_name", strings.Repeat("a", 61), "", false},
		{"logo_url", "https://example.com/logo.png?v=1", "https://example.com/logo.png?v=1", true},
		{"logo_url", "javascript:alert(1)", "", false},
		{"logo_dark_url", "https://example.com/a b.png", "", false},
		{"favicon_url", "", "", true},
		{"support_url", "mailto:help@example.com", "mailto:help@example.com", true},
		{"support_url", "https://example.com/support", "https://example.com/support", true},
		{"support_url", "help@example.com", "", false},
		{"ns1", " NS1.Example.com. ", "ns1.example.com", true},
		{"ns1", "ns1", "", false},
		{"ns1", "192.0.2.1", "", false},
		{"ns1", "-a.example.com", "", false},
		{"theme", "default", "default", true},
		{"theme", "modern", "modern", true},
		{"theme", "graphite", "graphite", true},
		{"theme", "notatheme", "", false},
		{"theme", "../modern", "", false},
	} {
		got, err := setting(t, c.key).Normalize(c.in)
		if got != c.want || (err == nil) != c.ok {
			t.Errorf("%s=%q: got %q, %v", c.key, c.in, got, err)
		}
	}
}

func TestNameservers(t *testing.T) {
	withDirs(t, map[string]string{
		"own":  `{"ns1":"ns1.example.com","ns2":"ns2.example.com","ns3":"","ns4":"ns4.example.com"}`,
		"half": `{"ns1":"ns1.example.com"}`,
		"none": `{"max_accounts":0}`,
	})
	if got := Nameservers("own"); !slices.Equal(got, []string{"ns1.example.com", "ns2.example.com", "ns4.example.com"}) {
		t.Errorf("own: %v", got)
	}
	for _, o := range []string{"half", "none", "missing", "", "root", "../own"} {
		if got := Nameservers(o); got != nil {
			t.Errorf("%q should use the server's, got %v", o, got)
		}
	}
}

// the script is what runs as the account, a change of owner is the same call with another owner
func TestEnvFollowsTheOwner(t *testing.T) {
	withDirs(t, map[string]string{
		"a": `{"brand_name":"Agency A","logo_url":"https://a.example.com/l.png","theme":"modern"}`,
		"b": `{"brand_name":"Agency B","ns1":"ns1.example.com","ns2":"ns2.example.com","theme":"gone"}`,
	})
	env := filepath.Join(t.TempDir(), ".env")
	const base = "WEB_SERVER=\"nginx\"\nRESELLER_LOGO_URL=\"https://old.example.com/l.png\"\nHTTP_PORT=\"1\"\n"
	os.WriteFile(env, []byte(base), 0o640)
	run := func(owner string) string {
		out, err := exec.Command("bash", append([]string{"-c", envScript, "_", env}, envLines(owner)...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
		b, _ := os.ReadFile(env)
		return string(b)
	}
	const clean = "WEB_SERVER=\"nginx\"\nHTTP_PORT=\"1\"\n"
	if got := run("a"); got != clean+"RESELLER_BRAND_NAME=\"Agency A\"\nRESELLER_LOGO_URL=\"https://a.example.com/l.png\"\nRESELLER_THEME=\"modern\"\n" {
		t.Errorf("a: %q", got)
	}
	// a theme that was removed is left out
	if got := run("b"); got != clean+"RESELLER_BRAND_NAME=\"Agency B\"\nRESELLER_NS1=\"ns1.example.com\"\nRESELLER_NS2=\"ns2.example.com\"\n" {
		t.Errorf("b: %q", got)
	}
	if got := run(""); got != clean {
		t.Errorf("no reseller: %q", got)
	}
	if left, _ := filepath.Glob(env + ".*"); len(left) > 0 {
		t.Errorf("temp files left: %v", left)
	}
	if st, _ := os.Stat(env); st.Mode().Perm() != 0o640 {
		t.Errorf("mode changed to %v", st.Mode())
	}
}
