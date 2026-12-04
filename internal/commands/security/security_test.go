package security

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCSFValuesParsesSpacedLines(t *testing.T) {
	d := t.TempDir()
	csfConf = filepath.Join(d, "csf.conf")
	write(t, csfConf, "# comment\nTESTING = \"0\"\nCT_LIMIT=\"300\"\n  SMTP_BLOCK = \"1\"\n")
	v := csfValues()
	if v["TESTING"] != "0" || v["CT_LIMIT"] != "300" || v["SMTP_BLOCK"] != "1" {
		t.Fatalf("got %v", v)
	}
}

func TestWafBlocksCountsOnlyInterruptedInLastDay(t *testing.T) {
	d := t.TempDir()
	wafLogDir = d
	n := time.Now()
	now = func() time.Time { return n }
	defer func() { now = time.Now }()
	recent := n.Add(-time.Hour).UnixNano()
	old := n.Add(-48 * time.Hour).UnixNano()
	body := `{"transaction":{"unix_timestamp":` + itoa(recent) + `,"is_interrupted":true}}
{"transaction":{"unix_timestamp":` + itoa(recent) + `,"is_interrupted":false}}
{"transaction":{"unix_timestamp":` + itoa(old) + `,"is_interrupted":true}}
not json
`
	write(t, filepath.Join(d, "example.com.log"), body)
	blocked, logged := wafBlocks24h()
	if blocked != 1 || logged != 2 {
		t.Fatalf("blocked=%d logged=%d", blocked, logged)
	}
}

func TestWafDomainsOffListed(t *testing.T) {
	d := t.TempDir()
	caddyDomains = d
	wafLogDir = filepath.Join(d, "logs")
	write(t, filepath.Join(d, "a.com.conf"), "coraza_waf {\n  directives `\n    SecRuleEngine On\n  `\n}\n")
	write(t, filepath.Join(d, "b.com.conf"), "coraza_waf {\n  directives `\n    SecRuleEngine Off\n  `\n}\n")
	write(t, filepath.Join(d, "c.com.conf"), "reverse_proxy x\n")
	l := waf()
	if l.Facts["domains"] != 3 || l.Facts["domains_on"] != 1 {
		t.Fatalf("facts %v", l.Facts)
	}
	off := l.Facts["domains_off"].([]string)
	if len(off) != 2 || off[0] != "b.com" || off[1] != "c.com" {
		t.Fatalf("off %v", off)
	}
}

func TestBruteForceCountsLast24h(t *testing.T) {
	d := t.TempDir()
	lfdLog = filepath.Join(d, "lfd.log")
	csfConf = filepath.Join(d, "csf.conf")
	write(t, csfConf, "LF_SSHD = \"5\"\n")
	n := time.Date(2026, 12, 4, 12, 0, 0, 0, time.Local)
	now = func() time.Time { return n }
	defer func() { now = time.Now }()
	write(t, lfdLog, "Dec  4 10:00:00 host lfd[1]: (sshd) Failed SSH login from 1.2.3.4: 5 in the last 3600 secs - *Blocked in csf* for 3600 secs\n"+
		"Dec  1 10:00:00 host lfd[1]: (sshd) x - *Blocked in csf*\n"+
		"Dec  4 11:00:00 host lfd[1]: daemon started\n")
	l := bruteForce()
	if l.State == stMissing {
		t.Skip("csf not installed here")
	}
	if l.Facts["blocks_total"] != 2 || l.Facts["blocks_24h"] != 1 {
		t.Fatalf("facts %v", l.Facts)
	}
}

func TestCollectSurvivesPanickingCheck(t *testing.T) {
	saved := collectors
	defer func() { collectors = saved }()
	collectors = []func() Layer{
		func() Layer { return Layer{ID: "ok", State: stOn} },
		func() Layer { panic("boom") },
	}
	r := collect()
	if len(r.Layers) != 2 || r.Layers[0].State != stOn || r.Layers[1].State != stMissing || r.Layers[0].Facts == nil {
		t.Fatalf("%+v", r.Layers)
	}
}

func itoa(n int64) string {
	b := make([]byte, 0, 20)
	if n == 0 {
		return "0"
	}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
