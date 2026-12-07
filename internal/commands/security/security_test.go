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

func TestVerCmpSortsKernelsByNumber(t *testing.T) {
	if verCmp("6.12.0-55.el10.x86_64", "6.12.0-9.el10.x86_64") <= 0 || verCmp("7.0.0-44-generic", "7.0.0-45-generic") >= 0 || verCmp("5.14.0", "5.14.0") != 0 {
		t.Fatal("kernel versions compared as text")
	}
}

func TestOSLayerReportsEOLAndPendingKernel(t *testing.T) {
	d := t.TempDir()
	swap(t, &osRelease, filepath.Join(d, "os-release"))
	swap(t, &bootDir, d)
	swap(t, &eolCache, filepath.Join(d, "cache"))
	n := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	swap(t, &now, func() time.Time { return n })
	swap(t, &runningKernel, func() string { return "6.12.0-9.el10.x86_64" })
	fetched := 0
	swap(t, &eolFetch, func(product, cycle string) (eolInfo, error) {
		fetched++
		if product != "almalinux" || cycle != "10" {
			t.Fatalf("asked for %s %s", product, cycle)
		}
		return eolInfo{EOL: "2035-05-31"}, nil
	})
	write(t, osRelease, "NAME=\"AlmaLinux\"\nPRETTY_NAME=\"AlmaLinux 10.1 (Heliotrope Lion)\"\n")
	write(t, filepath.Join(d, "vmlinuz-6.12.0-9.el10.x86_64"), "")
	write(t, filepath.Join(d, "vmlinuz-0-rescue-abc"), "")

	l := osLayer()
	if l.State != stOn || l.Facts["eol"] != "2035-05-31" || l.Facts["kernel_pending"] != false {
		t.Fatalf("supported os, same kernel: %+v", l)
	}
	// a newer kernel waits for a reboot, and the second run reads the cached date
	write(t, filepath.Join(d, "vmlinuz-6.12.0-55.el10.x86_64"), "")
	l = osLayer()
	if l.State != stWarn || l.Facts["kernel_newest"] != "6.12.0-55.el10.x86_64" || fetched != 1 {
		t.Fatalf("pending kernel: %+v fetched=%d", l, fetched)
	}
}

func TestOSLayerEndOfSupport(t *testing.T) {
	d := t.TempDir()
	swap(t, &osRelease, filepath.Join(d, "os-release"))
	swap(t, &bootDir, d)
	swap(t, &eolCache, filepath.Join(d, "cache"))
	n := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	swap(t, &now, func() time.Time { return n })
	swap(t, &runningKernel, func() string { return "" })
	write(t, osRelease, "PRETTY_NAME=\"Ubuntu 22.04.5 LTS\"\n")
	for eol, want := range map[string]string{"2026-01-01": stWarn, "2027-03-01": stPartial, "2030-01-01": stOn} {
		os.RemoveAll(eolCache)
		swap(t, &eolFetch, func(string, string) (eolInfo, error) { return eolInfo{EOL: eol}, nil })
		if l := osLayer(); l.State != want {
			t.Fatalf("eol %s: state %s, want %s", eol, l.State, want)
		}
	}
}

func TestCountAdvisoriesSkipsHeaders(t *testing.T) {
	out := "Name           Type     Severity  Package   Issued\nALSA-2025:1234 security Important openssl-3 2025-01-01\nFEDORA-2025-1a2b3c Moderate/Sec. curl-8\nLast metadata expiration check: 0:01:00 ago\n"
	if n := countAdvisories(out); n != 2 {
		t.Fatalf("counted %d", n)
	}
}

func TestWafMonitorDomainsArePartial(t *testing.T) {
	d := t.TempDir()
	swap(t, &caddyDomains, d)
	swap(t, &wafLogDir, d)
	write(t, filepath.Join(d, "a.com.conf"), "SecRuleEngine On\n")
	write(t, filepath.Join(d, "b.com.conf"), "  SecRuleEngine DetectionOnly\n")
	l := waf()
	mon, _ := l.Facts["domains_monitor"].([]string)
	off, _ := l.Facts["domains_off"].([]string)
	if len(mon) != 1 || mon[0] != "b.com" || len(off) != 0 || l.Facts["domains_on"] != 1 {
		t.Fatalf("facts %v", l.Facts)
	}
}

func TestBruteForceTotalIsCappedOnBigLogs(t *testing.T) {
	d := t.TempDir()
	swap(t, &lfdLog, filepath.Join(d, "lfd.log"))
	swap(t, &csfConf, filepath.Join(d, "csf.conf"))
	swap(t, &csfInstalled, func() bool { return true })
	write(t, csfConf, "LF_SSHD = \"5\"\n")
	line := "Dec  7 10:00:00 host lfd[1]: (sshd) Failed SSH login from 203.0.113.5 (XX/-/-): 5 in the last 3600 secs - *Blocked in csf* for 3600 secs [LF_SSHD]\n"
	write(t, lfdLog, strings.Repeat(line, lfdLogTailBytes/len(line)+1000))
	l := bruteForce()
	if l.Facts["blocks_total_capped"] != true {
		t.Fatalf("facts %v", l.Facts)
	}
}

func accessFixture(t *testing.T, tcpIn, allow, adminIni, apiValue string, hostBlock bool) {
	t.Helper()
	d := t.TempDir()
	swap(t, &csfConf, filepath.Join(d, "csf.conf"))
	swap(t, &csfAllow, filepath.Join(d, "csf.allow"))
	swap(t, &caddyfile, filepath.Join(d, "Caddyfile"))
	swap(t, &adminINI, filepath.Join(d, "admin.ini"))
	swap(t, &panelConfig, filepath.Join(d, "openpanel.config"))
	swap(t, &adminDisabled, filepath.Join(d, "disabled"))
	swap(t, &adminOn443, filepath.Join(d, "on443"))
	swap(t, &csfInstalled, func() bool { return true })
	swap(t, &adminRunning, func() bool { return true })
	write(t, csfConf, "TCP_IN = \""+tcpIn+"\"\n")
	write(t, csfAllow, allow)
	write(t, adminINI, "[SECURITY]\n"+adminIni)
	write(t, panelConfig, "[PANEL]\napi="+apiValue+"\n")
	cf := "# START HOSTNAME DOMAIN #\n# END HOSTNAME DOMAIN #\n"
	if hostBlock {
		cf = "# START HOSTNAME DOMAIN #\nserver.example.com {\n    reverse_proxy localhost:2087\n}\n# END HOSTNAME DOMAIN #\n"
	}
	write(t, caddyfile, cf)
}

func TestAdminAccessOpenPortWithoutBasicAuth(t *testing.T) {
	accessFixture(t, "22,80,443,2083,2087", "", "basic_auth=no\n", "off", true)
	l := adminAccess()
	if l.State != stPartial || l.Facts["port_open"] != true || l.Facts["hostname"] != "server.example.com" || l.Facts["port"] != 2087 {
		t.Fatalf("%+v", l)
	}
	if a := apiAccess(); a.State != stOn || a.Facts["enabled"] != false {
		t.Fatalf("api off: %+v", a)
	}
}

func TestAdminAccessBasicAuthOrClosedPort(t *testing.T) {
	accessFixture(t, "22,80,443,2087", "", "basic_auth=yes\n", "on", false)
	if l := adminAccess(); l.State != stOn {
		t.Fatalf("basic auth: %+v", l)
	}
	// basic auth doesn't cover /api, so the api is still open to everyone
	if a := apiAccess(); a.State != stWarn {
		t.Fatalf("api open: %+v", a)
	}
	accessFixture(t, "22,80,443,32768:60999", "tcp|in|d=2087|s=203.0.113.5 # office\n", "basic_auth=no\n", "on", false)
	l := adminAccess()
	if l.State != stOn || l.Facts["port_open"] != false || l.Facts["allow_rules"] != 1 {
		t.Fatalf("closed port: %+v", l)
	}
	if a := apiAccess(); a.State != stOn {
		t.Fatalf("api behind closed port: %+v", a)
	}
}

func TestCSFPortOpenRanges(t *testing.T) {
	if !csfPortOpen("22, 1000:3000", 2087) || csfPortOpen("22,20870", 2087) || !csfPortOpen("2087", 2087) {
		t.Fatal("TCP_IN parsing")
	}
}
