// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_idle.go
// Description: Stop the webserver and PHP of accounts without domains.
// Usage: opencli sentinel [--startup] [--report] [--action=<name> --title=<title> --message=<msg> [--severity=<level>] [--details=<json> [--merge-key=<key>]] [--no-send]] [--relay=<server> [--relay-ip=<ip>]]
// Author: Stefan Pejcic
// Created: 31.12.2026
// Last Modified: 31.12.2026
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

package sentinel

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"opencli/internal/db"
	"opencli/internal/rx"
)

// an account and a container someone started both get this long before they are stopped for having no domain
const webIdleGrace = 7200

var (
	webServers = []string{"nginx", "apache", "openresty", "openlitespeed", "litespeed"}
	// what the domain files of caddy have of an account: its webserver's port, or a path in its home
	caddyUpstreamRe = rx.New(`127\.0\.0\.1:([0-9]+)|/home/([^/\s]+)/`)
	idlePHPRe       = rx.New(`^php-fpm-[0-9.]+$`)
	idleCronRe      = rx.New(`(?m)^[[:space:]]*\[job-`)
)

// vars so tests can change them
var (
	idleHomeDir   = "/home/"
	idleCaddyDirs = []string{"/etc/openpanel/caddy/domains", "/etc/openpanel/caddy/suspended_domains"}
	idleAge       = accountAge
	idleDomains   = accountDomains
	// read once per run, there can be thousands of files
	idleCaddyUses = sync.OnceValues(func() (map[string]bool, bool) { return caddyUses(idleCaddyDirs) })
)

// accountDomains counts the domains of an active account in the database, suspended and .onion ones too, -1 when that isn't known
func accountDomains(u string) int {
	e := db.Escape(u)
	out := db.Cmd(`SELECT (SELECT COUNT(*) FROM users WHERE server = '`+e+`' AND username NOT LIKE 'SUSPENDED\_%'), (SELECT COUNT(*) FROM domains d JOIN users u ON u.id = d.user_id WHERE u.server = '`+e+`')`, "-N", "-B").Timeout(10 * time.Second).NoErr().Str()
	f := strings.Fields(out)
	if len(f) != 2 || f[0] == "0" {
		return -1
	}
	n, err := strconv.Atoi(f[1])
	if err != nil {
		return -1
	}
	return n
}

// caddyUses collects the ports and account names in the domain files, false when one can't be read
func caddyUses(dirs []string) (map[string]bool, bool) {
	uses := map[string]bool{}
	for i, dir := range dirs {
		ents, err := os.ReadDir(dir)
		// only the first one always exists
		if i > 0 && os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, false
		}
		for _, e := range ents {
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			// deleted since the listing
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, false
			}
			for _, m := range caddyUpstreamRe.FindAllStringSubmatch(string(b), -1) {
				uses[m[1]+m[2]] = true
			}
		}
	}
	return uses, true
}

// envPort is the host port in 127.0.0.1:32776:80
func envPort(v string) string {
	f := strings.Split(strings.Trim(v, `"'`), ":")
	if len(f) < 2 {
		return ""
	}
	p := f[len(f)-2]
	if n, err := strconv.Atoi(p); err != nil || n <= 0 {
		return ""
	}
	return p
}

// hasNoDomains is true only when the database, caddy and the vhost files all say so, anything that can't be read means false
func hasNoDomains(u string) bool {
	home := idleHomeDir + u
	if age := idleAge(u); age == "" || atoi(age) <= webIdleGrace {
		return false
	}
	env, err := os.ReadFile(home + "/.env")
	if err != nil {
		return false
	}
	crons, err := os.ReadFile(home + "/crons.ini")
	// a job can run in the php container or open a page of the webserver
	if err != nil && !os.IsNotExist(err) || idleCronRe.Match(crons) {
		return false
	}
	vhosts, err := os.ReadDir(home + "/docker-data/volumes/" + u + "_webserver_data/_data")
	if err != nil {
		return false
	}
	for _, v := range vhosts {
		// podman copies the image's own one into an empty folder each time nginx starts
		if v.Name() == "default.conf" {
			continue
		}
		if strings.HasSuffix(v.Name(), ".conf") || strings.HasSuffix(v.Name(), ".conf.suspended") {
			return false
		}
	}
	if idleDomains(u) != 0 {
		return false
	}
	uses, ok := idleCaddyUses()
	if !ok || uses[u] {
		return false
	}
	for _, key := range []string{"HTTP_PORT", "HTTPS_PORT"} {
		p := ""
		for _, l := range strings.Split(string(env), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), key+"="); ok {
				p = envPort(v)
			}
		}
		if p == "" || uses[p] {
			return false
		}
	}
	return true
}

// idleWebContainers are the webserver, varnish and php containers from list ("name state started-unix" lines) an account without domains doesn't need
func idleWebContainers(webServer, list string) (stop, running []string) {
	for _, l := range strings.Split(list, "\n") {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		name := f[0]
		if name != webServer && name != "varnish" && !idlePHPRe.MatchString(name) {
			continue
		}
		if f[1] == "running" {
			// someone may be using it, Start in the panel would otherwise last only until the next check
			started, err := strconv.ParseInt(f[2], 10, 64)
			if err != nil || time.Now().Unix()-started <= webIdleGrace {
				continue
			}
			running = append(running, name)
		}
		stop = append(stop, name)
	}
	// varnish goes before the webserver it's in front of
	slices.SortStableFunc(running, func(a, b string) int {
		rank := func(s string) int {
			if s == "varnish" {
				return 0
			}
			return 1
		}
		return rank(a) - rank(b)
	})
	return stop, running
}

// lsBusy says what runs in a litespeed container besides the server itself, PHP scripts and wp-cli run in there too
func lsBusy(top string) string {
	seen := false
	for _, l := range strings.Split(top, "\n")[min(1, strings.Count(top, "\n")):] {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		cmd := strings.Fields(l)[0]
		base := filepath.Base(cmd)
		switch {
		case strings.HasPrefix(base, "litespeed"), strings.HasPrefix(base, "openlitespeed"), strings.HasPrefix(base, "lshttpd"), strings.HasPrefix(base, "lscgid"):
			seen = true
		case base == "lsphp" && len(strings.Fields(l)) == 1, base == "sleep", base == "tail", strings.Contains(l, "entrypoint.sh"):
		default:
			return "it is running " + cmd
		}
	}
	if !seen {
		return "its processes could not be listed"
	}
	return ""
}

// stopIdleWeb stops the webserver and php of an account without domains and returns the ones the sweep has to leave stopped
func (r *run) stopIdleWeb(u, sock string) []string {
	if !hasNoDomains(u) {
		return nil
	}
	ws := strings.Trim(firstMatchValue(idleHomeDir+u+"/.env", "WEB_SERVER="), `"' `)
	if ws != "caddy" && !slices.Contains(webServers, ws) {
		return nil
	}
	stop, running := idleWebContainers(ws, atSock(sock, "ps", "-a", "--format", "{{.Names}} {{.State}} {{.StartedAt}}").Timeout(20*time.Second).NoErr().Str())
	for _, name := range running {
		why := ""
		if idlePHPRe.MatchString(name) {
			why = phpBusy(sock, name)
		} else if strings.HasSuffix(name, "litespeed") {
			why = lsBusy(atSock(sock, "top", name, "args").Timeout(15 * time.Second).NoErr().Str())
		}
		if why != "" {
			r.printf("%s: keeping %s, the account has no domains but %s\n", u, name, why)
			continue
		}
		// domains-add saves the domain first and starts only what is down
		if idleDomains(u) != 0 {
			return nil
		}
		r.printf("%s: stopping %s (the account has no domains)\n", u, name)
		if atSock(sock, "stop", "-t", "30", name).Timeout(60*time.Second).Quiet().Run() != nil {
			r.printf("%s %s: FAILED to stop %s\n", cFail, u, name)
		}
	}
	// a domain was added meanwhile, the sweep starts them again
	if len(running) > 0 && idleDomains(u) != 0 {
		return nil
	}
	return stop
}
