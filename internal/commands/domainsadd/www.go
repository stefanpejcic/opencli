// ##############################################################################
// Script Name: internal/commands/domainsadd/www.go
// Description: Keeps <domain> and www.<domain> from being served by two Caddy files, and checks the Caddyfile before a domain is added.
// Usage: n/a
// Author: Stefan Pejcic
// Created: 23.12.2026
// Last Modified: 23.12.2026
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

package domainsadd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/podman"
	"opencli/internal/sh"
)

var (
	caddySitesDir     = "/etc/openpanel/caddy/domains"
	caddySuspendedDir = "/etc/openpanel/caddy/suspended_domains"
	caddyMailDir      = "/etc/openpanel/caddy/mail_domains"
)

const domainsAddLock = "/run/opencli-domains-add.lock"

// setWWW puts www.<domain> in or takes it out of the domain's own caddy file, the copy of a suspended domain too
func setWWW(domain string, on bool) bool {
	changed := false
	for _, dir := range []string{caddySitesDir, caddySuspendedDir} {
		f := filepath.Join(dir, domain+".conf")
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		s := string(b)
		for _, scheme := range []string{"http://", "https://"} {
			alone, both := scheme+domain+" {", scheme+domain+", "+scheme+"www."+domain+" {"
			if on {
				s = replaceLine(s, alone, both)
			} else {
				s = replaceLine(s, both, alone)
			}
		}
		if s != string(b) && conf.WriteFileKeep(f, s, false) == nil {
			changed = true
		}
	}
	return changed
}

// replaceLine swaps whole lines only, "https://example.com {" is also the end of longer addresses
func replaceLine(s, old, repl string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if strings.TrimRight(l, " \t\r") == old {
			lines[i] = repl
		}
	}
	return strings.Join(lines, "\n")
}

// splitWWWPairs takes www out of the file of every domain whose www name was added as its own domain, caddy won't start with both
func splitWWWPairs() []string {
	var fixed []string
	files, _ := filepath.Glob(filepath.Join(caddySitesDir, "www.*.conf"))
	for _, f := range files {
		domain := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "www."), ".conf")
		if setWWW(domain, false) {
			fixed = append(fixed, domain)
		}
	}
	return fixed
}

func wwwPairs() int {
	fixed := splitWWWPairs()
	if len(fixed) == 0 {
		return 0
	}
	fmt.Println("www name moved out of the Caddy file of domains whose www was added separately: " + strings.Join(fixed, ", "))
	if !podman.CaddyReload() {
		return 1
	}
	return 0
}

// lockAdds makes adds wait for each other until the domain is in the database, two at once would both pass the checks
func lockAdds() {
	f, err := os.OpenFile(domainsAddLock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX) != nil {
		f.Close()
		return
	}
	addsLock = f
}

// kept in a variable so the file isn't garbage collected, which would drop the lock
var addsLock *os.File

func unlockAdds() {
	if addsLock != nil {
		addsLock.Close()
		addsLock = nil
	}
}

// caddyRefuses returns caddy's error when it can't read the Caddyfile, "" also when caddy isn't there to ask
func caddyRefuses() string {
	if !podman.IsRunning("caddy") {
		return ""
	}
	out, err := sh.C("podman", "exec", "caddy", "caddy", "adapt", "--config", "/etc/caddy/Caddyfile").Timeout(60 * time.Second).Combined()
	if err == nil {
		return ""
	}
	return adaptError(out)
}

// adaptError finds the error between caddy's warnings, a podman or timeout problem isn't caddy refusing the file
func adaptError(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "Error: ") || strings.Contains(l, `"level":"error"`) {
			return l
		}
	}
	return ""
}

// mailParent is example.com for mail.example.com and webmail.example.com
func mailParent(domain string) string {
	for _, p := range []string{"mail.", "webmail."} {
		if rest, ok := strings.CutPrefix(domain, p); ok {
			return rest
		}
	}
	return ""
}

// checkCaddy asks caddy about the new file before the domain is in the database, and puts everything back when it's refused
func (j *addJob) checkCaddy(file string) {
	var mailFile, mailConf string
	if p := mailParent(j.domain); p != "" {
		// email-sni serves this name already, it leaves it out on its next run and caddyTask starts one
		f := filepath.Join(caddyMailDir, p+".conf")
		if conf.IsFile(f) {
			mailFile, mailConf = f, conf.Read(f)
			os.Remove(f)
		}
	}
	split := ""
	if j.withWWW {
		base := strings.TrimPrefix(j.domain, "www.")
		if conf.IsFile(filepath.Join(caddySitesDir, "www."+base+".conf")) && setWWW(base, false) {
			split = base
		}
	}
	j.undo = func() {
		os.Remove(file)
		if mailFile != "" {
			os.WriteFile(mailFile, []byte(mailConf), 0o644)
		}
		if split != "" {
			setWWW(split, true)
		}
	}
	reason := caddyRefuses()
	if reason == "" {
		return
	}
	j.undo()
	j.undo = nil
	// the reason can name domains of other accounts and users see this output, so it only goes to the system log
	sh.C("logger", "-t", "openpanel", "domains-add "+j.domain+": "+reason).Quiet().Run()
	if caddyRefuses() != "" {
		j.err("The web server configuration was already invalid before adding " + j.domain + ", new domains can't be added until the administrator fixes it. To see the reason: podman exec caddy caddy validate --config /etc/caddy/Caddyfile")
	}
	j.err("The web server doesn't accept " + j.domain + ", it was not added. The administrator can see the reason with: journalctl -t openpanel")
}
