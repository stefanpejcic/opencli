package security

import (
	"os"
	"path/filepath"
	"strings"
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

// swap sets a package var for one test and puts the old value back after it
func swap[T any](t *testing.T, v *T, val T) {
	t.Helper()
	old := *v
	*v = val
	t.Cleanup(func() { *v = old })
}

func TestCSFValuesParsesSpacedLines(t *testing.T) {
	d := t.TempDir()
	swap(t, &csfConf, filepath.Join(d, "csf.conf"))
	write(t, csfConf, "# comment\nTESTING = \"0\"\nCT_LIMIT=\"300\"\n  SMTP_BLOCK = \"1\"\n")
	v := csfValues()
	if v["TESTING"] != "0" || v["CT_LIMIT"] != "300" || v["SMTP_BLOCK"] != "1" {
		t.Fatalf("got %v", v)
	}
}

func TestWafBlocksCountsOnlyInterruptedInLastDay(t *testing.T) {
	d := t.TempDir()
	swap(t, &wafLogDir, d)
	n := time.Now()
	swap(t, &now, func() time.Time { return n })
	recent := n.Add(-time.Hour).UnixNano()
	old := n.Add(-48 * time.Hour).UnixNano()
	// oldest first, as caddy writes them
	body := `{"transaction":{"unix_timestamp":` + itoa(old) + `,"is_interrupted":true}}
not json
{"transaction":{"unix_timestamp":` + itoa(recent) + `,"is_interrupted":true}}
{"transaction":{"unix_timestamp":` + itoa(recent) + `,"is_interrupted":false}}
`
	write(t, filepath.Join(d, "example.com.log"), body)
	blocked, logged, capped := wafBlocks24h()
	if blocked != 1 || logged != 2 || capped {
		t.Fatalf("blocked=%d logged=%d capped=%v", blocked, logged, capped)
	}
}

func TestWafBlocksStopsAtTheFirstOldEntry(t *testing.T) {
	d := t.TempDir()
	swap(t, &wafLogDir, d)
	n := time.Now()
	swap(t, &now, func() time.Time { return n })
	entry := func(age time.Duration, hit string) string {
		return `{"transaction":{"unix_timestamp":` + itoa(n.Add(-age).UnixNano()) + `,"is_interrupted":` + hit + `},"pad":"` + strings.Repeat("x", 1000) + `"}` + "\n"
	}
	// 3 MB of old entries, then 700 recent ones that cross several read chunks
	oldPart := strings.Repeat(entry(72*time.Hour, "true"), 3000)
	recent := strings.Repeat(entry(time.Hour, "true")+entry(time.Hour, "false"), 350)
	path := filepath.Join(d, "busy.com.log")
	write(t, path, oldPart+recent)
	blocked, logged, read, short := wafBlocksIn(path, n.Add(-24*time.Hour).UnixNano(), wafLogTailBytes)
	if blocked != 350 || logged != 700 || short {
		t.Fatalf("blocked=%d logged=%d short=%v", blocked, logged, short)
	}
	if read > int64(len(recent))+2*wafLogChunk {
		t.Fatalf("read %d bytes for %d bytes of recent entries", read, len(recent))
	}
}

func TestWafBlocksCapsABusyLog(t *testing.T) {
	d := t.TempDir()
	swap(t, &wafLogDir, d)
	n := time.Now()
	swap(t, &now, func() time.Time { return n })
	line := `{"transaction":{"unix_timestamp":` + itoa(n.Add(-time.Hour).UnixNano()) + `,"is_interrupted":true},"pad":"` + strings.Repeat("x", 1000) + `"}` + "\n"
	// 12 MB of recent blocks, the cap stops the read at 8 MB and says so
	total := 12 * 1024 * 1024 / len(line)
	write(t, filepath.Join(d, "big.com.log"), strings.Repeat(line, total))
	blocked, logged, capped := wafBlocks24h()
	want := wafLogTailBytes / len(line)
	if !capped || blocked != logged || blocked < want-1 || blocked > want || blocked >= total {
		t.Fatalf("blocked=%d logged=%d capped=%v, want about %d of %d", blocked, logged, capped, want, total)
	}
}

func TestWafDomainsOffListed(t *testing.T) {
	d := t.TempDir()
	swap(t, &caddyDomains, d)
	swap(t, &wafLogDir, filepath.Join(d, "logs"))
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
	swap(t, &lfdLog, filepath.Join(d, "lfd.log"))
	swap(t, &csfConf, filepath.Join(d, "csf.conf"))
	swap(t, &csfInstalled, func() bool { return true })
	write(t, csfConf, "LF_SSHD = \"5\"\n")
	n := time.Date(2026, 12, 4, 12, 0, 0, 0, time.Local)
	swap(t, &now, func() time.Time { return n })
	write(t, lfdLog, "Dec  4 10:00:00 host lfd[1]: (sshd) Failed SSH login from 1.2.3.4: 5 in the last 3600 secs - *Blocked in csf* for 3600 secs\n"+
		"Dec  1 10:00:00 host lfd[1]: (sshd) x - *Blocked in csf*\n"+
		"Dec  4 11:00:00 host lfd[1]: daemon started\n")
	l := bruteForce()
	if l.Facts["blocks_total"] != 2 || l.Facts["blocks_24h"] != 1 || l.Facts["ssh_tries"] != 5 {
		t.Fatalf("facts %v", l.Facts)
	}
	swap(t, &csfInstalled, func() bool { return false })
	if l := bruteForce(); l.State != stMissing {
		t.Fatalf("without csf the layer is missing, got %s", l.State)
	}
}

func TestSSHUsesSshdAnswer(t *testing.T) {
	swap(t, &sshEffective, func() map[string]string {
		return map[string]string{"port": "2222", "permitrootlogin": "yes", "passwordauthentication": "yes"}
	})
	l := sshLogin()
	if l.State != stWarn || l.Facts["port"] != 2222 || l.Facts["password_login"] != true {
		t.Fatalf("%s %v", l.State, l.Facts)
	}
}

func TestSSHFallsBackToConfigFile(t *testing.T) {
	d := t.TempDir()
	swap(t, &sshEffective, func() map[string]string { return map[string]string{} })
	swap(t, &sshdConfig, filepath.Join(d, "sshd_config"))
	// the drop-in is included first, so its value wins over the one further down
	write(t, sshdConfig, "Include sshd_config.d/*.conf\n#Port 22\nPort 2200\nPermitRootLogin yes\nPasswordAuthentication yes\nMatch User deploy\n  PasswordAuthentication no\n")
	write(t, filepath.Join(d, "sshd_config.d", "00-openadmin.conf"), "PasswordAuthentication no\n")
	l := sshLogin()
	if l.State != stOn || l.Facts["port"] != 2200 || l.Facts["root_login"] != "yes" || l.Facts["password_login"] != false {
		t.Fatalf("%s %v", l.State, l.Facts)
	}
	// nothing set in the file means the OpenSSH defaults
	write(t, sshdConfig, "# empty\n")
	os.RemoveAll(filepath.Join(d, "sshd_config.d"))
	l = sshLogin()
	if l.Facts["port"] != 22 || l.Facts["root_login"] != "prohibit-password" || l.Facts["password_login"] != true {
		t.Fatalf("defaults: %v", l.Facts)
	}
	swap(t, &sshdConfig, filepath.Join(d, "nope"))
	if l := sshLogin(); l.State != stMissing {
		t.Fatalf("no sshd and no config is missing, got %s", l.State)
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
