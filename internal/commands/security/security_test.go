package security

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"opencli/internal/livepatch"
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
	collectors = []collector{
		{"ok", func() Layer { return Layer{ID: "ok", State: stOn} }},
		{"bad", func() Layer { panic("boom") }},
	}
	r := collect(collectors)
	if len(r.Layers) != 2 || r.Layers[0].State != stOn || r.Layers[1].State != stMissing || r.Layers[1].ID != "bad" || r.Layers[0].Facts == nil {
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
	swap(t, &livepatch.Dir, filepath.Join(d, "livepatch"))
	swap(t, &livepatch.KcareDir, filepath.Join(d, "kcare"))
	swap(t, &livepatch.Pro, func() bool { return false })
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
	// a livepatch keeps the running kernel patched, the reboot can wait
	write(t, filepath.Join(d, "livepatch", "kpatch_6_12_0_9_1", "enabled"), "0\n")
	if l = osLayer(); l.State != stWarn || l.Facts["livepatch"] != nil {
		t.Fatalf("disabled livepatch: %+v", l)
	}
	write(t, filepath.Join(d, "livepatch", "lkp_Ubuntu_6_12_0_9_1", "enabled"), "1\n")
	if l = osLayer(); l.State != stOn || l.Facts["livepatch"] != "Canonical Livepatch" {
		t.Fatalf("livepatched pending kernel: %+v", l)
	}
	write(t, filepath.Join(d, "kcare", "effective_version"), "")
	if l = osLayer(); l.Facts["livepatch"] != "KernelCare" {
		t.Fatalf("kernelcare: %+v", l)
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

func TestSplitDnfSecurity(t *testing.T) {
	out := "Name           Type     Severity  Package   Issued\nALSA-2025:1234 security Important openssl-3.2.2-6.el10.x86_64 2025-01-01\nALSA-2025:2000 Important/Sec. kernel-core-6.12.0-55.el10.x86_64\nFEDORA-2025-1a2b3c Moderate/Sec. curl-8.9.1-2.fc41.x86_64\nLast metadata expiration check: 0:01:00 ago\n"
	pkgs, kernel := splitDnfSecurity(out)
	if strings.Join(pkgs, ",") != "openssl-3.2.2-6.el10.x86_64,curl-8.9.1-2.fc41.x86_64" || strings.Join(kernel, ",") != "kernel-core-6.12.0-55.el10.x86_64" {
		t.Fatalf("pkgs %v kernel %v", pkgs, kernel)
	}
}

func TestSplitAptSecurity(t *testing.T) {
	out := "Inst libssl3t64 [3.0.13-0ubuntu3.4] (3.0.13-0ubuntu3.5 Ubuntu:24.04/noble-updates, Ubuntu:24.04/noble-security [amd64])\n" +
		"Inst linux-image-6.8.0-60-generic (6.8.0-60.63 Ubuntu:24.04/noble-updates, Ubuntu:24.04/noble-security [amd64])\n" +
		"Inst linux-headers-6.8.0-60 (6.8.0-60.63 Ubuntu:24.04/noble-security [all])\n" +
		"Inst vim [2:9.1.0016-1ubuntu7.7] (2:9.1.0016-1ubuntu7.8 Ubuntu:24.04/noble-updates [amd64])\n" +
		"Conf libssl3t64 (3.0.13-0ubuntu3.5 Ubuntu:24.04/noble-security [amd64])\n"
	pkgs, kernel := splitAptSecurity(out)
	// headers are only for building modules, vim isn't a security update
	if strings.Join(pkgs, ",") != "libssl3t64,linux-headers-6.8.0-60" || strings.Join(kernel, ",") != "linux-image-6.8.0-60-generic" {
		t.Fatalf("pkgs %v kernel %v", pkgs, kernel)
	}
}

func TestAptKernelOnlyInUpdates(t *testing.T) {
	updates := "Inst linux-image-6.8.0-163-generic (6.8.0-163.163 Ubuntu:24.04/noble-updates [amd64])\n" +
		"Inst linux-image-generic [6.8.0-155.155] (6.8.0-163.163 Ubuntu:24.04/noble-updates [amd64])\n"
	if _, kernel := splitAptSecurity(updates); len(kernel) != 0 || aptNewerKernel(updates, "6.8.0-155-generic") != "6.8.0-163-generic" {
		t.Fatalf("regular update: kernel %v newer %q", kernel, aptNewerKernel(updates, "6.8.0-155-generic"))
	}
	if v := aptNewerKernel(updates, "6.8.0-163-generic"); v != "" {
		t.Fatalf("already running: %q", v)
	}
	// the second simulation finds the security kernel the newer one hides
	security := "Inst linux-image-6.8.0-155-generic (6.8.0-155.155 Ubuntu:24.04/noble-updates, Ubuntu:24.04/noble-security [amd64])\n"
	if _, kernel := splitAptSecurity(updates + security + security); strings.Join(kernel, ",") != "linux-image-6.8.0-155-generic" {
		t.Fatalf("hidden security kernel: %v", kernel)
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

// writes a PEM certificate for name ending at end, signed by a separate CA unless self is set
func writeCert(t *testing.T, path, name string, end time.Time, self bool) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name}, NotBefore: end.Add(-90 * 24 * time.Hour), NotAfter: end, DNSNames: []string{name}}
	parent, signer := leaf, key
	if !self {
		ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test CA R3"}, NotBefore: end.Add(-365 * 24 * time.Hour), NotAfter: end.Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
		parent = ca
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(path), 0o755)
	write(t, path, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
}

func TestSSLLayerFindsExpiringSelfSignedAndMissing(t *testing.T) {
	d := t.TempDir()
	swap(t, &caddyDomains, filepath.Join(d, "domains"))
	swap(t, &sslDir, filepath.Join(d, "ssl"))
	n := time.Now()
	swap(t, &now, func() time.Time { return n })
	swap(t, &caddyLogs, func() string {
		return `{"level":"error","logger":"tls.obtain","identifier":"new.com","error":"HTTP 429 urn:ietf:params:acme:error:rateLimited - too many certificates"}` + "\n" +
			`{"level":"error","logger":"http.log.access","identifier":"good.com","error":"x"}` + "\n"
	})
	acme := filepath.Join(d, "ssl", "acme-v02.api.letsencrypt.org-directory")
	for _, dom := range []string{"good.com", "soon.com", "self.com", "new.com", "own.com"} {
		body := "tls {\n on_demand\n}\n"
		if dom == "own.com" {
			body = "tls /etc/openpanel/caddy/ssl/custom/own.com/fullchain.pem /etc/openpanel/caddy/ssl/custom/own.com/key.pem\n"
		}
		write(t, filepath.Join(d, "domains", dom+".conf"), body)
	}
	writeCert(t, filepath.Join(acme, "good.com", "good.com.crt"), "good.com", n.Add(60*24*time.Hour), false)
	writeCert(t, filepath.Join(acme, "soon.com", "soon.com.crt"), "soon.com", n.Add(5*24*time.Hour), false)
	writeCert(t, filepath.Join(d, "ssl", "local", "self.com", "self.com.crt"), "self.com", n.Add(5*24*time.Hour), true)
	writeCert(t, filepath.Join(d, "ssl", "custom", "own.com", "fullchain.pem"), "own.com", n.Add(-24*time.Hour), false)

	l := sslLayer()
	f := l.Facts
	eq := func(k string, want ...string) {
		got, _ := f[k].([]string)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s = %v, want %v", k, got, want)
		}
	}
	eq("no_cert", "new.com")
	eq("self_signed", "self.com")
	eq("expiring", "soon.com")
	eq("expired", "own.com")
	eq("acme_failed_24h", "new.com")
	if l.State != stWarn || f["rate_limited"] != true || f["valid"] != 2 || f["custom"] != 1 || f["auto"] != 4 {
		t.Fatalf("%s %v", l.State, f)
	}
}

func TestSSHSessionsActiveAndHistory(t *testing.T) {
	swap(t, &sshSockets, func() string {
		return `0 0 10.0.0.1:22 203.0.113.5:45670 users:(("sshd-session",pid=11,fd=9),("sshd-session",pid=10,fd=9))
0 0 10.0.0.1:22 198.51.100.7:4000 users:(("sshd-auth",pid=21,fd=5),("sshd-session",pid=20,fd=9))
0 0 10.0.0.1:443 192.0.2.1:5000 users:(("caddy",pid=30,fd=9))`
	})
	swap(t, &sshProc, func(pid string) string {
		return map[string]string{"10": "sshd-session: root [priv]", "11": "sshd-session: root@pts/0", "20": "sshd-session: root [priv]", "21": "sshd-auth: root [net]"}[pid]
	})
	n := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	swap(t, &now, func() time.Time { return n })
	swap(t, &sshJournal, func(since, grep string) string {
		if since == "-24h" {
			return "2026-12-07T10:00:00+00:00 h sshd-session[3]: Invalid user admin from 192.0.2.9 port 3\n"
		}
		return "2026-12-01T10:00:00+00:00 h sshd-session[1]: Accepted publickey for root from 203.0.113.5 port 1 ssh2: ED25519\n" +
			"2026-12-07T11:00:00+00:00 h sshd-session[4]: Accepted password for root from 198.51.100.7 port 4 ssh2\n"
	})
	l := sshSessions()
	active, _ := l.Facts["active"].([]sshSession)
	// the second connection is still logging in, only the first one counts
	if len(active) != 1 || active[0] != (sshSession{User: "root", IP: "203.0.113.5", Count: 1}) {
		t.Fatalf("active %+v", active)
	}
	recent, _ := l.Facts["recent"].([]sshLoginEntry)
	if l.State != stWarn || l.Facts["logins_7d"] != 2 || l.Facts["ips_7d"] != 2 || l.Facts["root_password_logins_7d"] != 1 || l.Facts["failed_24h"] != 1 || len(recent) != 2 || recent[0].IP != "198.51.100.7" {
		t.Fatalf("%s %+v", l.State, l.Facts)
	}
}

func TestAptSimulateCachedUntilInputsChange(t *testing.T) {
	dir := t.TempDir()
	status := filepath.Join(dir, "status")
	os.WriteFile(status, []byte("a"), 0o644)
	origCache, origInputs, origRun := eolCache, aptInputs, aptSimRun
	t.Cleanup(func() { eolCache, aptInputs, aptSimRun = origCache, origInputs, origRun })
	eolCache, aptInputs = filepath.Join(dir, "cache"), []string{status}
	runs := 0
	aptSimRun = func() (string, error) { runs++; return "Inst x [1] (2 Ubuntu:26.04/resolute-security)\n", nil }

	first, _ := aptSimulate()
	second, _ := aptSimulate()
	if runs != 1 || first != second {
		t.Fatalf("second call should come from the cache, runs=%d %q %q", runs, first, second)
	}
	os.WriteFile(status, []byte("ab"), 0o644)
	if aptSimulate(); runs != 2 {
		t.Fatalf("a changed dpkg status should run apt again, runs=%d", runs)
	}
}

func TestAptSimulateFailureNotCached(t *testing.T) {
	dir := t.TempDir()
	origCache, origInputs, origRun := eolCache, aptInputs, aptSimRun
	t.Cleanup(func() { eolCache, aptInputs, aptSimRun = origCache, origInputs, origRun })
	eolCache, aptInputs = filepath.Join(dir, "cache"), []string{filepath.Join(dir, "status")}
	runs := 0
	aptSimRun = func() (string, error) { runs++; return "", errors.New("locked") }
	aptSimulate()
	if _, err := aptSimulate(); err == nil {
		t.Fatal("the error must reach the caller, no output isn't no updates")
	}
	if runs != 2 {
		t.Fatalf("a failed run must not be cached, runs=%d", runs)
	}
}

func TestPickLayers(t *testing.T) {
	got := pick(collectors, "waf_rules, waf,nope")
	if len(got) != 2 || got[0].id != "waf" || got[1].id != "waf_rules" {
		t.Fatalf("%v", got)
	}
	if len(pick(collectors, "")) != 0 {
		t.Fatal("nothing asked for")
	}
}
