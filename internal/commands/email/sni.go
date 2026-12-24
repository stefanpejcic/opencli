// ##############################################################################
// Script Name: internal/commands/email/sni.go
// Description: Gives mail.<domain> and webmail.<domain> their own certificate, served by SNI in Dovecot and Postfix.
// Usage: opencli email-sni [sync] [--domain=DOMAIN] [--quiet] | opencli email-sni remove DOMAIN | opencli email-sni list
// Author: Stefan Pejcic
// Created: 07.12.2026
// Last Modified: 07.12.2026
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package email

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/hostcert"
	"opencli/internal/podman"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "email-sni",
		Desc:  "Gives mail.<domain> and webmail.<domain> their own certificate, served by SNI in Dovecot and Postfix.",
		Usage: "opencli email-sni [sync] [--domain=DOMAIN] [--quiet] | opencli email-sni remove DOMAIN | opencli email-sni list",
		Docs:  "https://openpanel.com/docs/admin/emails/settings/#mail-hostnames-per-domain",
		Run:   emailSNI,
	})
}

const (
	sniCaddyDir    = "/etc/openpanel/caddy/mail_domains"
	sniList        = sniCaddyDir + "/sni.list"
	sniDomainsDir  = "/etc/openpanel/caddy/domains"
	sniCaddyfile   = "/etc/openpanel/caddy/Caddyfile"
	sniImport      = "import /etc/openpanel/caddy/mail_domains/*.conf"
	sniConfigDir   = mailDir + "/docker-data/dms/config"
	sniMapFile     = "postfix-sni"
	sniDovecotFile = "dovecot-sni.conf"
	// the config dir is /tmp/docker-mailserver inside the container
	sniInContainer = "/tmp/docker-mailserver/"
	sniInclude     = "!include_try " + sniInContainer + sniDovecotFile
	sniMapSetting  = "tls_server_sni_maps"
	sniMapValue    = "hash:" + sniInContainer + sniMapFile
	sniSumFile     = ".sni.sum"
	sniLock        = "/run/opencli-email-sni.lock"
	// each name is its own Let's Encrypt order, a server with hundreds of domains gets them over a few runs
	sniNewPerRun = 20
	sniCertWait  = 90 * time.Second
)

var sniDomainRe = rx.New(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

type sniOpts struct {
	quiet  bool
	domain string
}

func (o sniOpts) say(format string, a ...any) {
	if !o.quiet {
		fmt.Printf(format+"\n", a...)
	}
}

func emailSNI(args []string) int {
	o := sniOpts{}
	action := "sync"
	var rest []string
	for _, a := range args {
		switch {
		case a == "--quiet":
			o.quiet = true
		case strings.HasPrefix(a, "--domain="):
			o.domain = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--domain=")))
		case a == "sync" || a == "remove" || a == "list":
			action = a
		case a == "-h" || a == "--help":
			fmt.Println("Usage: opencli email-sni [sync] [--domain=DOMAIN] [--quiet] | opencli email-sni remove DOMAIN | opencli email-sni list")
			return 0
		default:
			rest = append(rest, strings.ToLower(a))
		}
	}
	if action == "remove" && len(rest) == 1 {
		o.domain = rest[0]
	} else if len(rest) > 0 {
		fmt.Println("Usage: opencli email-sni [sync] [--domain=DOMAIN] [--quiet] | opencli email-sni remove DOMAIN | opencli email-sni list")
		return 1
	}
	if o.domain != "" && !sniDomainRe.MatchString(o.domain) {
		fmt.Println("Invalid domain: " + o.domain)
		return 1
	}

	if action == "list" {
		return sniPrintList()
	}

	unlock, err := sniLockRun()
	if err != nil {
		fmt.Println("Could not lock " + sniLock + ": " + err.Error())
		return 1
	}
	defer unlock()

	switch action {
	case "remove":
		if o.domain == "" {
			fmt.Println("Usage: opencli email-sni remove DOMAIN")
			return 1
		}
		return sniRemove(o)
	default:
		return sniSync(o)
	}
}

// sniLockRun keeps two runs (cron, domains-add, domains-delete) from writing the same files
func sniLockRun() (func(), error) {
	f, err := os.OpenFile(sniLock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

func sniPrintList() int {
	active := map[string]bool{}
	for _, d := range conf.Lines(sniList) {
		active[strings.TrimSpace(d)] = true
	}
	for _, d := range sniCaddyDomains() {
		state := "waiting for certificate"
		if active[d] {
			state = "served by the mailserver"
		}
		fmt.Printf("%s\t%s\n", d, state)
	}
	return 0
}

// sniCaddyDomains are the domains that have a mail_domains/<domain>.conf
func sniCaddyDomains() []string {
	var out []string
	ents, _ := os.ReadDir(sniCaddyDir)
	for _, e := range ents {
		if d, ok := strings.CutSuffix(e.Name(), ".conf"); ok && sniDomainRe.MatchString(d) {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

func sniRemove(o sniOpts) int {
	f := filepath.Join(sniCaddyDir, o.domain+".conf")
	if conf.IsFile(f) {
		os.Remove(f)
		podman.CaddyReload()
		o.say("Removed mail.%s and webmail.%s from Caddy", o.domain, o.domain)
	}
	return sniMailSync(o)
}

func sniSync(o sniOpts) int {
	code := 0
	ok, importAdded := sniEnsureImport(o)
	if !ok {
		code = 1
	}
	sniCaddySync(o, importAdded)
	// the webmail domain may have got its DNS record since the last run
	sh.Opencli("domain-bg", "webmail-port", "--no-wait").Quiet().Run()
	sniWaitCerts(o)
	if c := sniMailSync(o); c != 0 {
		code = c
	}
	return code
}

// sniEnsureImport adds the mail_domains import next to the one for the sites, added tells if Caddy has to reload for it
func sniEnsureImport(o sniOpts) (ok, added bool) {
	text := conf.Read(sniCaddyfile)
	if text == "" {
		o.say("Caddyfile not found at %s", sniCaddyfile)
		return false, false
	}
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimSpace(l) == sniImport {
			return true, false
		}
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines)+3)
	done := false
	for _, l := range lines {
		out = append(out, l)
		if !done && strings.TrimSpace(l) == "import /etc/openpanel/caddy/domains/*" {
			out = append(out, "", "# import mail.<domain> and webmail.<domain> (opencli email-sni)", sniImport)
			done = true
		}
	}
	if !done {
		out = append(out, "", "# import mail.<domain> and webmail.<domain> (opencli email-sni)", sniImport)
	}
	// in place, caddy has the file itself bind-mounted and a renamed copy wouldn't show up in the container
	if err := conf.WriteInPlace(sniCaddyfile, strings.Join(out, "\n")); err != nil {
		o.say("Could not add the mail_domains import to %s: %v", sniCaddyfile, err)
		return false, false
	}
	o.say("Added %q to %s", sniImport, sniCaddyfile)
	return true, true
}

// sniUpstream is where the webmail block of the hostname proxies to, webmail.<domain> goes to the same place
func sniUpstream(caddyfile string) string {
	in := false
	for _, l := range strings.Split(caddyfile, "\n") {
		t := strings.TrimSpace(l)
		switch {
		case t == "# START WEBMAIL DOMAIN #":
			in = true
		case t == "# END WEBMAIL DOMAIN #":
			in = false
		case in && strings.HasPrefix(t, "reverse_proxy "):
			if f := strings.Fields(t); len(f) >= 2 && f[1] != "{" {
				return f[1]
			}
		}
	}
	return "localhost:8080"
}

// sniSiteNames are the host names in the Caddyfile's site addresses, with scheme and port taken off
func sniSiteNames(caddyfile string) map[string]bool {
	names := map[string]bool{}
	for _, l := range strings.Split(caddyfile, "\n") {
		t := strings.TrimSpace(l)
		if !strings.HasSuffix(t, "{") || strings.HasPrefix(t, "#") {
			continue
		}
		for _, f := range strings.FieldsFunc(strings.TrimSuffix(t, "{"), func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
			if i := strings.Index(f, "://"); i != -1 {
				f = f[i+3:]
			}
			if h, _, err := net.SplitHostPort(f); err == nil {
				f = h
			}
			names[strings.ToLower(f)] = true
		}
	}
	return names
}

// sniBlock is the Caddy site for a domain's mail names, plain sites so Caddy renews them even if nobody opens them in a browser
func sniBlock(domain string, names []string, upstream string) string {
	return "# opencli email-sni: mail apps of " + domain + " connect to these names, so they get their own certificate\n" +
		strings.Join(names, ", ") + " {\n    reverse_proxy " + upstream + "\n}\n"
}

// sniServerIPs are this server's addresses: every global one on an interface plus the public IPv4 behind NAT
func sniServerIPs() map[string]bool {
	ips := map[string]bool{}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() {
			ips[n.IP.String()] = true
		}
	}
	client := &http.Client{Timeout: 3 * time.Second}
	for _, u := range []string{"https://ip.openpanel.com", "https://ifconfig.me/ip"} {
		resp, err := client.Get(u)
		if err != nil {
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
		resp.Body.Close()
		if ip := net.ParseIP(strings.TrimSpace(string(b))); ip != nil {
			ips[ip.String()] = true
			break
		}
	}
	return ips
}

type sniDNS int

const (
	sniHere sniDNS = iota
	sniAway
	sniUnknown
)

// sniLookup asks public resolvers, a zone that only our own bind9 answers for doesn't get a certificate either
func sniLookup(host string, ips map[string]bool) sniDNS {
	for _, server := range []string{"1.1.1.1", "8.8.8.8"} {
		res := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, net.JoinHostPort(server, "53"))
		}}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		got, err := res.LookupIP(ctx, "ip", host+".")
		cancel()
		if err != nil {
			var de *net.DNSError
			if errors.As(err, &de) && de.IsNotFound {
				return sniAway
			}
			continue
		}
		for _, ip := range got {
			if ips[ip.String()] {
				return sniHere
			}
		}
		return sniAway
	}
	return sniUnknown
}

// sniLookupAll runs 8 lookups at a time, one after another they take minutes with hundreds of domains
func sniLookupAll(hosts []string, lookup func(string) sniDNS) map[string]sniDNS {
	res := make(map[string]sniDNS, len(hosts))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, h := range hosts {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			state := lookup(h)
			mu.Lock()
			res[h] = state
			mu.Unlock()
		})
	}
	wg.Wait()
	return res
}

// sniCaddySync writes or removes mail_domains/<domain>.conf by where mail. and webmail. resolve, and reloads Caddy when something changed
func sniCaddySync(o sniOpts, reload bool) {
	os.MkdirAll(sniCaddyDir, 0o755)
	caddyfile := conf.Read(sniCaddyfile)
	upstream := sniUpstream(caddyfile)
	taken := sniSiteNames(caddyfile)

	var domains []string
	ents, _ := os.ReadDir(sniDomainsDir)
	sites := map[string]bool{}
	for _, e := range ents {
		if d, ok := strings.CutSuffix(e.Name(), ".conf"); ok && sniDomainRe.MatchString(d) {
			sites[d] = true
			if o.domain == "" || d == o.domain {
				domains = append(domains, d)
			}
		}
	}
	sort.Strings(domains)
	// files of deleted domains go too, domains-delete removes them but an older run may have missed it
	if o.domain == "" {
		for _, d := range sniCaddyDomains() {
			if !sites[d] {
				os.Remove(filepath.Join(sniCaddyDir, d+".conf"))
				o.say("Removed mail names of %s, the domain is gone", d)
			}
		}
	}
	changed := reload
	if len(domains) == 0 {
		if changed {
			podman.CaddyReload()
		}
		return
	}

	// a name Caddy already serves (the hostname's webmail block, or a domain added as mail.<domain>) would make the config ambiguous
	var hosts []string
	for _, d := range domains {
		for _, h := range []string{"mail." + d, "webmail." + d} {
			if !sites[h] && !taken[h] {
				hosts = append(hosts, h)
			}
		}
	}
	ips := sniServerIPs()
	dns := sniLookupAll(hosts, func(h string) sniDNS { return sniLookup(h, ips) })
	old := map[string]string{}
	added, skipped := 0, 0
	for _, d := range domains {
		f := filepath.Join(sniCaddyDir, d+".conf")
		var names []string
		unknown := false
		for _, h := range []string{"mail." + d, "webmail." + d} {
			state, asked := dns[h]
			switch {
			case !asked:
			case state == sniHere:
				names = append(names, h)
			case state == sniUnknown:
				unknown = true
			}
		}
		if unknown {
			continue
		}
		cur, exists := conf.Read(f), conf.IsFile(f)
		// without mail. there's nothing for the mailserver, webmail. alone isn't worth a certificate
		if len(names) == 0 || names[0] != "mail."+d {
			if exists {
				old[f] = cur
				os.Remove(f)
				changed = true
				o.say("Removed mail names of %s, they don't point to this server anymore", d)
			}
			continue
		}
		want := sniBlock(d, names, upstream)
		if cur == want {
			continue
		}
		if !exists {
			if added >= sniNewPerRun {
				skipped++
				continue
			}
			added++
		}
		old[f] = cur
		if err := os.WriteFile(f, []byte(want), 0o644); err != nil {
			o.say("Could not write %s: %v", f, err)
			continue
		}
		changed = true
		o.say("%s: %s", d, strings.Join(names, ", "))
	}
	if skipped > 0 {
		o.say("%d more domains get their mail names on the next run, Let's Encrypt limits new orders", skipped)
	}
	// a file that has no certificate yet may never have reached Caddy (a failed reload, an import added by hand), a reload of the same config does nothing
	for _, d := range sniCaddyDomains() {
		if !changed && !hostcert.Has("mail."+d) {
			changed = true
		}
	}
	if !changed {
		return
	}
	if !podman.CaddyReload() {
		// an invalid file must not keep Caddy on the old config forever, put back what was there
		for f, c := range old {
			if c == "" {
				os.Remove(f)
			} else {
				os.WriteFile(f, []byte(c), 0o644)
			}
		}
		podman.CaddyReload()
		fmt.Println("Caddy refused the mail names, the previous files were put back.")
	}
}

// sniWaitCerts gives Caddy a moment to issue the certificates it doesn't have yet, the ones that take longer are picked up by the next run
func sniWaitCerts(o sniOpts) {
	var domains []string
	for _, d := range sniCaddyDomains() {
		if (o.domain == "" || d == o.domain) && !hostcert.Has("mail."+d) {
			domains = append(domains, d)
		}
	}
	if len(domains) == 0 {
		return
	}
	deadline := time.Now().Add(sniCertWait)
	for time.Now().Before(deadline) {
		time.Sleep(3 * time.Second)
		missing := 0
		for _, d := range domains {
			if !hostcert.Has("mail." + d) {
				missing++
			}
		}
		if missing == 0 {
			return
		}
	}
	o.say("Some certificates are not issued yet, they are added to the mailserver on the next run")
}

type sniEntry struct {
	host string
	cert hostcert.Cert
}

// sniDovecotVersion is major*100+minor of the Dovecot in the mailserver, 0 when it can't be read
func sniDovecotVersion() int {
	out := sh.C("podman", "exec", container, "dovecot", "--version").Timeout(20 * time.Second).NoErr().Str()
	m := regexp.MustCompile(`^(\d+)\.(\d+)`).FindStringSubmatch(strings.TrimSpace(out))
	if m == nil {
		return 0
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	return major*100 + minor
}

// sniDovecotConf has one local_name per host, 2.4 renamed the settings and reads paths without the < of 2.3
func sniDovecotConf(entries []sniEntry, version int) string {
	var b strings.Builder
	b.WriteString("# written by opencli email-sni, changes are overwritten\n")
	for _, e := range entries {
		b.WriteString("local_name " + e.host + " {\n")
		if version >= 204 {
			b.WriteString("  ssl_server_cert_file = " + e.cert.CertFile + "\n  ssl_server_key_file = " + e.cert.KeyFile + "\n")
		} else {
			b.WriteString("  ssl_cert = <" + e.cert.CertFile + "\n  ssl_key = <" + e.cert.KeyFile + "\n")
		}
		b.WriteString("}\n")
	}
	return b.String()
}

// sniPostfixMap lists key first and then the chain, the order postmap -F wants
func sniPostfixMap(entries []sniEntry) string {
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e.host + " " + e.cert.KeyFile + " " + e.cert.CertFile + "\n")
	}
	return b.String()
}

func sniWrite(path, content string) error {
	tmp := path + ".opencli-tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// sniMailSync points Dovecot and Postfix at the certificates Caddy has, and reloads them only when a file or a certificate changed
func sniMailSync(o sniOpts) int {
	if !conf.IsDir(sniConfigDir) {
		return 0
	}
	// without a hostname certificate the mailserver has no TLS at all, so no SNI either
	tls := conf.Get(srvEnv, "SSL_TYPE") != ""
	var entries []sniEntry
	var active []string
	if tls {
		for _, d := range sniCaddyDomains() {
			if !strings.Contains(conf.Read(filepath.Join(sniCaddyDir, d+".conf")), "mail."+d) {
				continue
			}
			if c, ok := hostcert.Find("mail." + d); ok {
				entries = append(entries, sniEntry{"mail." + d, c})
				active = append(active, d)
			}
		}
	}

	if !podman.IsRunning(container) {
		o.say("The mailserver is not running, mail names are added when it is")
		return 0
	}
	version := sniDovecotVersion()
	if version == 0 {
		fmt.Println("Could not read the Dovecot version of the mailserver, left as it is.")
		return 1
	}
	dovecot := sniDovecotConf(entries, version)
	pmap := sniPostfixMap(entries)

	sum := sha256.New()
	sum.Write([]byte(dovecot + pmap + strconv.FormatBool(tls)))
	for _, e := range entries {
		b, _ := os.ReadFile(e.cert.CertFile)
		sum.Write(b)
	}
	digest := hex.EncodeToString(sum.Sum(nil))
	sumPath := filepath.Join(sniConfigDir, sniSumFile)
	runtimeOK := !tls || sh.C("podman", "exec", container, "postconf", "-h", sniMapSetting).Timeout(20*time.Second).NoErr().Str() == sniMapValue
	if strings.TrimSpace(conf.Read(sumPath)) == digest && runtimeOK {
		sniWriteList(active)
		return 0
	}

	dovecotPath := filepath.Join(sniConfigDir, sniDovecotFile)
	mapPath := filepath.Join(sniConfigDir, sniMapFile)
	oldDovecot, oldMap := conf.Read(dovecotPath), conf.Read(mapPath)
	if sniWrite(dovecotPath, dovecot) != nil || sniWrite(mapPath, pmap) != nil {
		fmt.Println("Could not write the SNI files in " + sniConfigDir)
		return 1
	}
	restore := func() {
		sniWrite(dovecotPath, oldDovecot)
		sniWrite(mapPath, oldMap)
	}

	// dovecot.cf becomes local.conf when the container starts, the running one gets the include too
	sniEnsureLine(filepath.Join(sniConfigDir, "dovecot.cf"), sniInclude)
	exec := func(script string) (string, error) {
		return sh.C("podman", "exec", container, "sh", "-c", script).Timeout(60 * time.Second).Combined()
	}
	if out, err := exec(`grep -qxF '` + sniInclude + `' /etc/dovecot/local.conf || printf '\n%s\n' '` + sniInclude + `' >> /etc/dovecot/local.conf; doveconf -n >/dev/null`); err != nil {
		restore()
		fmt.Println("Dovecot refused the SNI config, the previous one was put back: " + strings.TrimSpace(out))
		return 1
	}

	mainCF := filepath.Join(sniConfigDir, "postfix-main.cf")
	if tls {
		if out, err := exec("postmap -F " + sniMapValue + " && postconf -e '" + sniMapSetting + " = " + sniMapValue + "'"); err != nil {
			restore()
			exec("postmap -F " + sniMapValue)
			fmt.Println("Postfix refused the SNI map, the previous one was put back: " + strings.TrimSpace(out))
			return 1
		}
		sniSetMainCF(mainCF, true)
	} else {
		exec("postconf -X " + sniMapSetting)
		sniSetMainCF(mainCF, false)
	}

	if out, err := exec("doveadm reload && postfix reload"); err != nil {
		fmt.Println("Could not reload Dovecot and Postfix: " + strings.TrimSpace(out))
		return 1
	}
	os.WriteFile(sumPath, []byte(digest+"\n"), 0o644)
	sniWriteList(active)
	if len(active) > 0 {
		o.say("Mailserver serves its own certificate to mail.<domain> of: %s", strings.Join(active, ", "))
	} else {
		o.say("No domain has a mail.<domain> certificate yet")
	}
	return 0
}

// sniWriteList is what OpenPanel and OpenAdmin read to show mail.<domain> instead of the hostname
func sniWriteList(active []string) {
	content := strings.Join(active, "\n")
	if content != "" {
		content += "\n"
	}
	if conf.Read(sniList) != content {
		os.MkdirAll(sniCaddyDir, 0o755)
		sniWrite(sniList, content)
	}
}

func sniEnsureLine(path, line string) {
	for _, l := range conf.Lines(path) {
		if strings.TrimSpace(l) == line {
			return
		}
	}
	text := conf.Read(path)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	text += line + "\n"
	if conf.WriteFileKeep(path, text, false) != nil {
		os.WriteFile(path, []byte(text), 0o644)
	}
}

// sniSetMainCF keeps the setting in postfix-main.cf, the container applies that file when it starts
func sniSetMainCF(path string, on bool) {
	var out []string
	found := false
	for _, l := range conf.Lines(path) {
		if srvCFKey(l) == sniMapSetting {
			if on && !found {
				out = append(out, sniMapSetting+" = "+sniMapValue)
				found = true
			}
			continue
		}
		out = append(out, l)
	}
	if on && !found {
		out = append(out, "# added by: opencli email-sni", sniMapSetting+" = "+sniMapValue)
	}
	if !on {
		for i := len(out) - 1; i >= 0; i-- {
			if out[i] == "# added by: opencli email-sni" {
				out = append(out[:i], out[i+1:]...)
			}
		}
	}
	text := strings.Join(out, "\n") + "\n"
	if conf.Read(path) == text {
		return
	}
	if conf.WriteFileKeep(path, text, false) != nil {
		os.WriteFile(path, []byte(text), 0o644)
	}
}
