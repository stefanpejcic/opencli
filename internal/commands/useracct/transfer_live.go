// ##############################################################################
// Script Name: internal/commands/useracct/transfer_live.go
// Description: Switches an account to the destination without errors for its visitors, and back when something fails.
// Usage: imported by user-transfer
// Author: Stefan Pejcic
// Created: 25.12.2026
// Last Modified: 25.12.2026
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

package useracct

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/dbcopy"
	"opencli/internal/dnszone"
	"opencli/internal/ftplock"
	"opencli/internal/mailforward"
	"opencli/internal/podman"
	"opencli/internal/sh"
	"opencli/internal/text"
)

const (
	vhostDir     = "/etc/openpanel/caddy/domains/"
	vhostKeepDir = "/etc/openpanel/caddy/suspended_domains/"
	drainMax     = 20 * time.Second
)

var (
	upstreamRe   = regexp.MustCompile(`^(\s*)reverse_proxy (https?)://127\.0\.0\.1:([0-9]+)(\s*\{)?\s*$`)
	vhostMarkRe  = regexp.MustCompile(`(?m)^# suspended_by:|suspended_domain\.html`)
	vhostUserRe  = regexp.MustCompile(`suspended_user\.html`)
	httpStatusRe = regexp.MustCompile(`^[234][0-9][0-9]$`)
)

// forwardVhost points a domain's websites somewhere else, target gets the site's scheme, the old upstream's scheme and its port
func forwardVhost(vhost string, target func(site, scheme, port string) string) string {
	var out []string
	site := "http"
	lines := strings.Split(vhost, "\n")
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if strings.HasPrefix(l, "https://") {
			site = "https"
		} else if strings.HasPrefix(l, "http://") {
			site = "http"
		}
		m := upstreamRe.FindStringSubmatch(l)
		if m == nil {
			out = append(out, l)
			continue
		}
		pad := m[1]
		out = append(out, pad+"reverse_proxy "+site+"://"+target(site, m[2], m[3])+" {", pad+"  lb_try_duration 15s")
		if site == "https" {
			// without the name the other caddy has no certificate to answer with, and a held connection finishes its handshake late
			out = append(out, pad+"  transport http {", pad+"    tls_insecure_skip_verify", pad+"    tls_server_name {host}", pad+"    tls_timeout 10m", pad+"  }")
		}
		// the other server trusts this one, so a visitor can't be the one who sets it
		out = append(out, pad+"  header_up Host {host}", pad+"  header_up CF-Connecting-IP {client_ip}", pad+"}")
		if m[4] == "" {
			continue
		}
		for depth := 1; depth > 0 && i+1 < len(lines); {
			i++
			if c := strings.TrimSpace(lines[i]); !strings.HasPrefix(c, "#") {
				depth += strings.Count(strings.ReplaceAll(c, "{host}", ""), "{") - strings.Count(strings.ReplaceAll(c, "{host}", ""), "}")
			}
		}
	}
	return strings.Join(out, "\n")
}

// trHolder accepts connections and keeps them waiting until it's told where they go, so a visitor waits instead of getting an error
type trHolder struct {
	mu    sync.Mutex
	open  map[string]net.Listener // site/scheme/port
	ready chan struct{}
	to    func(key string) string
}

func newHolder() *trHolder {
	return &trHolder{open: map[string]net.Listener{}, ready: make(chan struct{})}
}

func (h *trHolder) addr(site, scheme, port string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := site + "/" + scheme + "/" + port
	if l := h.open[key]; l != nil {
		return l.Addr().String(), nil
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	h.open[key] = l
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go h.serve(c, key)
		}
	}()
	return l.Addr().String(), nil
}

func (h *trHolder) serve(c net.Conn, key string) {
	defer c.Close()
	<-h.ready
	to := h.to(key)
	if to == "" {
		return
	}
	up, err := net.DialTimeout("tcp", to, 15*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	pipe := func(a, b net.Conn) {
		io.Copy(a, b)
		if t, ok := a.(*net.TCPConn); ok {
			t.CloseWrite()
		}
		done <- struct{}{}
	}
	go pipe(up, c)
	go pipe(c, up)
	<-done
	<-done
}

// release lets everything that waited go on, later connections pass right away
func (h *trHolder) release(to func(key string) string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.to == nil {
		h.to = to
		close(h.ready)
	}
}

func (h *trHolder) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.open {
		l.Close()
	}
}

// trCutover is what has to be put back when the switch fails, it's on disk so --undo works after this process is gone
type trCutover struct {
	domains, paused, stopped []string
}

func cutoverFile(account string) string { return mailStateDir + "/" + account + ".cutover" }

// switchedFile tells the cluster that the destination already has newer data, so a transfer that dies after this isn't rolled back
func switchedFile(account string) string { return mailStateDir + "/" + account + ".switched" }

func (c trCutover) save(account string) error {
	os.MkdirAll(mailStateDir, 0o700)
	return conf.WriteTmp(cutoverFile(account), []byte("domains "+strings.Join(c.domains, " ")+"\npaused "+strings.Join(c.paused, " ")+"\nstopped "+strings.Join(c.stopped, " ")+"\n"), 0o600)
}

func loadCutover(account string) (trCutover, bool) {
	var c trCutover
	if !conf.IsFile(cutoverFile(account)) {
		return c, false
	}
	for _, l := range conf.Lines(cutoverFile(account)) {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "domains":
			c.domains = f[1:]
		case "paused":
			c.paused = f[1:]
		case "stopped":
			c.stopped = f[1:]
		}
	}
	return c, true
}

func reloadCaddy() bool {
	return sh.C("podman", "exec", "caddy", "caddy", "reload", "--config", "/etc/caddy/Caddyfile").Quiet().OK()
}

// undoCutover starts the account here again first and only then takes its visitors back
func (t *transferJob) undoCutover() {
	c, ok := loadCutover(t.username)
	if !ok {
		return
	}
	t.log("Putting the account back on this server ...")
	ftplock.Set(t.context, false)
	if len(c.stopped) > 0 {
		podman.User(t.context, append([]string{"start"}, c.stopped...)...).Quiet().Run()
		for _, n := range c.stopped {
			_ = podman.User(t.context, "exec", n, "sh", "-c", dbcopy.Ready).Quiet().Timeout(70 * time.Second).Run()
		}
	}
	if len(c.paused) > 0 {
		podman.User(t.context, append([]string{"unpause"}, c.paused...)...).Quiet().Run()
	}
	for _, d := range c.domains {
		if conf.IsFile(vhostKeepDir + d + ".conf") {
			cp(vhostKeepDir+d+".conf", vhostDir+d+".conf")
			os.Remove(vhostKeepDir + d + ".conf")
		}
	}
	reloadCaddy()
	os.Remove(cutoverFile(t.username))
}

func (t *transferJob) undoRun() int {
	t.restoreTTL()
	if _, ok := loadCutover(t.username); !ok {
		t.log("Nothing to undo for " + t.username + ".")
		return 0
	}
	t.context = t.q("SELECT server FROM users WHERE username = '" + t.username + "';")
	if t.context == "" {
		t.log("[✘] ERROR: No active account '" + t.username + "' on this server, use opencli user-unsuspend.")
		return 1
	}
	t.undoCutover()
	return 0
}

// remoteCompose runs podman-compose as the account on the destination
func (t *transferJob) remoteCompose(cmds ...string) bool {
	ctx := t.context
	// from the home and not with -f: newer podman-compose also reads .env of the folder it runs in, from /root that gave accounts the panel's database password
	s := "cd /home/" + ctx + " || exit 1; remote_uid=$(stat -c '%u' /home/" + ctx + "); export CONTAINER_HOST=unix:///hostfs/run/user/${remote_uid}/podman/podman.sock; "
	for _, c := range cmds {
		s += c + " >/dev/null 2>&1; "
	}
	return t.ssh(s).Stdin("").OK()
}

// answers counts the domains whose website doesn't fail, asked on the server itself so dns doesn't matter
func answers(run func(script string) string, domains []string) int {
	if len(domains) > 10 {
		domains = domains[:10]
	}
	n := 0
	for _, d := range domains {
		q := shellQuote(d)
		code := run("curl --noproxy '*' -sk -o /dev/null -m 20 -w '%{http_code}' --resolve " + q + ":443:127.0.0.1 https://" + q + "/")
		if httpStatusRe.MatchString(strings.TrimSpace(code)) {
			n++
		}
	}
	return n
}

func (t *transferJob) answersHere(d []string) int {
	return answers(func(s string) string { return sh.Bash(s).NoErr().Str() }, d)
}

func (t *transferJob) answersThere(d []string) int {
	return answers(func(s string) string { return t.ssh(s).Stdin("").NoErr().Str() }, d)
}

// writeVhosts rewrites the domains from their kept originals, an invalid result stops here and not in caddy
func (t *transferJob) writeVhosts(domains []string, target func(site, scheme, port string) string) bool {
	for _, d := range domains {
		b := conf.Read(vhostKeepDir + d + ".conf")
		if b == "" || conf.WriteFileKeep(vhostDir+d+".conf", forwardVhost(b, target), false) != nil {
			return false
		}
	}
	return reloadCaddy()
}

// drain waits for requests that were running when the visitors were switched, reload already closed caddy's idle connections
func drain(ports []string) {
	if len(ports) == 0 {
		return
	}
	var f []string
	for _, p := range ports {
		f = append(f, "dport = :"+p)
	}
	for end := time.Now().Add(drainMax); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		out, err := sh.C("ss", "-Htn", "state", "established", "( "+strings.Join(f, " or ")+" )").NoErr().Out()
		if err != nil || strings.TrimSpace(out) == "" {
			return
		}
	}
}

// goLive moves the visitors over: this server answers until the other one is ready, only requests in the last seconds wait for it
func (t *transferJob) goLive(domains []string) {
	running := strings.Fields(podman.User(t.context, "ps", "--format", "{{.Names}}").NoErr().Str())
	dbs, _ := t.runningDatabases()
	var rest []string
	for _, n := range running {
		if dbcopy.ContainerRe.MatchString(n) && !slices.Contains(dbs, n) {
			rest = append(rest, n)
		}
	}
	names := strings.Join(slices.Concat(dbs, rest), " ")

	t.log("Preparing the destination, the account keeps running here ...")
	t.startServicesThere()
	// visitors sent from here all have this server's ip there, without this its firewall and limits could block everyone at once
	t.ssh("bash", "-s").Stdin("IP=" + bashQuote(t.currentIP) + "\n" + trTrustSource).Quiet().Run()
	t.ssh("opencli domains-ratelimit trusted add " + bashQuote(t.currentIP) + " >/dev/null 2>&1").Stdin("").Quiet().Run()
	if len(running) > 0 {
		t.remoteCompose("podman-compose down", "podman-compose pull "+names, "podman-compose up --no-start "+names)
	}
	for range 3 {
		start := time.Now()
		t.rsyncHome().Quiet().Run()
		t.syncDatabases()
		if time.Since(start) < 10*time.Second {
			break
		}
	}
	// what this server's own page or a domain suspension answers isn't the account's website
	var move []string
	for _, d := range domains {
		if b := conf.Read(vhostDir + d + ".conf"); b != "" && !vhostMarkRe.MatchString(b) && !vhostUserRe.MatchString(b) {
			move = append(move, d)
		}
	}
	before := t.answersHere(move)

	hold := newHolder()
	defer hold.close()
	back := func(key string) string {
		f := strings.Split(key, "/")
		if f[0] != f[1] {
			return ""
		}
		return "127.0.0.1:" + f[2]
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(stop)
	var once sync.Once
	undo := func() {
		once.Do(func() {
			t.undoCutover()
			hold.release(back)
			time.Sleep(3 * time.Second)
		})
	}
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-stop:
			undo()
			os.Exit(1)
		case <-finished:
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			undo()
			panic(r)
		}
	}()
	fail := func(msg string) {
		t.log("[✘] ERROR: " + msg + " The account stays on this server.")
		cli.Exit(1)
	}

	t.finalSync = true
	t.speed.urgent()
	os.MkdirAll(vhostKeepDir, 0o755)
	for _, d := range move {
		if !cp(vhostDir+d+".conf", vhostKeepDir+d+".conf") {
			fail("Could not keep the configuration of " + d + ".")
		}
	}
	// only now, before this an undo could bring back an old copy
	if (trCutover{move, rest, dbs}).save(t.username) != nil {
		fail("Could not save what to undo.")
	}
	t.log("Switching visitors to " + t.host + " ...")
	start := time.Now()
	var ports []string
	holdErr := false
	if !t.writeVhosts(move, func(site, scheme, port string) string {
		if !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
		a, err := hold.addr(site, scheme, port)
		holdErr = holdErr || err != nil
		return a
	}) || holdErr {
		fail("Caddy didn't accept the forwarding.")
	}
	drain(ports)
	// an upload that lands here after the last copy would be lost, the destination has these logins open already
	if _, err := ftplock.Set(t.context, true); err != nil {
		t.log("[!] Warning: FTP accounts could not be locked on this server: " + err.Error())
	}
	sessions := t.saveSessions(rest)
	defer os.RemoveAll(sessions)
	caches := t.saveCaches(rest)
	defer os.RemoveAll(caches)
	// nothing may write anymore, databases are stopped so their files are complete and the rest only stands still
	if len(rest) > 0 && podman.User(t.context, append([]string{"pause"}, rest...)...).Quiet().Run() != nil {
		t.log("[!] Warning: some containers could not be paused.")
	}
	if len(dbs) > 0 && podman.User(t.context, append([]string{"stop", "-t", "60"}, dbs...)...).Quiet().Run() != nil {
		fail("The databases could not be stopped.")
	}
	var wg sync.WaitGroup
	filesOK := false
	wg.Add(1)
	go func() {
		defer wg.Done()
		err := t.rsyncHome().Quiet().Run()
		filesOK = err == nil || sh.Code(err) == 24
	}()
	dbOK := t.syncDatabases()
	wg.Wait()
	if !dbOK || !filesOK {
		fail("The last copy failed.")
	}
	t.fixOwners()
	if len(running) > 0 {
		for _, n := range dbs {
			if !t.remoteCompose("podman-compose up -d "+n) || !t.dbReadyThere(n) {
				fail("The database didn't start on the destination.")
			}
		}
		t.restoreCaches(caches)
		t.remoteCompose("podman-compose up -d " + names)
		t.restoreSessions(sessions)
	}
	// visitors wait meanwhile, one broken site out of many doesn't get the full minute
	up, tried := 0, time.Now()
	for before > 0 {
		up = t.answersThere(move)
		if up >= before || up > 0 && time.Since(tried) > 10*time.Second || time.Since(tried) > time.Minute {
			break
		}
		time.Sleep(time.Second)
	}
	// a static homepage answers before php does
	for _, n := range rest {
		if strings.HasPrefix(n, "php-fpm-") && !t.ssh(t.execThere(n, phpReady(n))).Stdin("").Quiet().OK() {
			t.log("[!] Warning: " + n + " doesn't answer on the destination, check it.")
		}
	}
	if before > 0 && up == 0 {
		fail("The websites don't answer on the destination.")
	}
	if up < before {
		t.log("[!] Warning: not all websites answer on the destination, check them.")
	}
	hold.release(func(key string) string {
		if strings.HasPrefix(key, "https/") {
			return net.JoinHostPort(t.host, "443")
		}
		return net.JoinHostPort(t.host, "80")
	})
	t.log(fmt.Sprintf("Visitors are on %s now. Requests in between waited up to %.1f seconds.", t.host, time.Since(start).Seconds()))
	if !t.writeVhosts(move, func(site, _, _ string) string {
		if site == "https" {
			return net.JoinHostPort(t.host, "443")
		}
		return net.JoinHostPort(t.host, "80")
	}) {
		fail("Caddy didn't accept the forwarding.")
	}
	// from here the destination has the newest data, going back would lose it
	once.Do(func() {})
	os.WriteFile(switchedFile(t.username), []byte(t.host+"\n"), 0o600)
	os.Remove(cutoverFile(t.username))
	if len(rest) > 0 {
		podman.User(t.context, append([]string{"unpause"}, rest...)...).Quiet().Run()
	}
	if sh.Opencli("user-suspend", t.username, "-y", "--keep-vhosts").Quiet().Run() != nil {
		t.log("[!] Warning: suspending " + t.username + " on this server reported an error")
	}
	// caddy still has open connections through the holder, reload lets running requests finish
	time.Sleep(5 * time.Second)
}

// forwardMail opens the moved mailboxes on the destination for mail programs that still come here, unsuspending the account ends it
func (t *transferJob) forwardMail(domains []string) {
	if mailforward.Loaded() == "" {
		return
	}
	addresses := grepLines(mailforward.Accounts, regexp.MustCompile("^[^#|]+@("+mailDomainAlt(domains)+`)\|`))
	if len(domains) == 0 || len(addresses) == 0 {
		return
	}
	stays := func(why string) {
		t.log("[!] Warning: " + why + " Until DNS updates, mail programs that connect to this server see the old mailbox.")
	}
	ip := t.host
	if net.ParseIP(ip) == nil {
		if a, err := net.ResolveIPAddr("ip4", ip); err == nil {
			ip = a.String()
		}
	}
	var ports []string
	for _, p := range []string{"143", "110"} {
		if mailforward.Answers("127.0.0.1", p) {
			ports = append(ports, p)
		}
	}
	if len(ports) == 0 {
		return
	}
	// its mailserver may have been started a moment ago
	there := ""
	for end := time.Now().Add(2 * time.Minute); ; time.Sleep(3 * time.Second) {
		there = t.ssh("podman exec openadmin_mailserver cat /etc/dovecot/userdb").Stdin("").NoErr().Str()
		ready := !slices.ContainsFunc(ports, func(p string) bool { return !mailforward.Answers(ip, p) })
		missing := slices.ContainsFunc(addresses, func(l string) bool {
			name, _, _ := strings.Cut(l, "|")
			return !strings.Contains("\n"+there, "\n"+name+":")
		})
		if ready && !missing {
			break
		}
		if time.Now().After(end) {
			if !ready {
				stays("The mailserver on " + t.host + " doesn't take IMAP or POP3 logins from here.")
				return
			}
			break
		}
	}
	on, skipped, err := mailforward.On(domains, ip, there)
	if err != nil {
		stays("Mailboxes could not be forwarded, " + err.Error() + ".")
		return
	}
	if skipped > 0 {
		stays(fmt.Sprintf("%d mailbox(es) are missing on %s or have another password there.", skipped, t.host))
	}
	if on == 0 {
		return
	}
	t.log(fmt.Sprintf("%d mailbox(es) opened on this server now show the ones on %s.", on, t.host))
	// what arrived or was saved here since the last copy
	src, dst := t.mailRoots()
	t.syncNewMail(domains, src, dst)
}

const liveTTL = 300

func ttlFile(account string) string { return mailStateDir + "/" + account + ".ttl" }

var zoneDir = "/etc/bind/zones/" // a var for tests

func zoneSum(zone string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(conf.Read(zone)))) }

func reloadDNS() { sh.C("podman", "exec", "openpanel_dns", "rndc", "reload").Quiet().Run() }

// lowerTTL runs first in a live transfer, others then ask for the new address sooner once it changes
func (t *transferJob) lowerTTL(domains []string) {
	t.restoreTTL() // left by a killed transfer
	var marks strings.Builder
	for _, d := range domains {
		zone := zoneDir + d + ".zone"
		if !conf.IsFile(zone) {
			continue
		}
		old := conf.Read(zone)
		low := dnszone.LowerTTL(old, liveTTL)
		if low == old || !cp(zone, zone+".pre-move") {
			continue
		}
		conf.WriteFileKeep(zone, dnszone.BumpSerial(low, time.Now()), false)
		marks.WriteString(d + " " + zoneSum(zone) + "\n")
	}
	if marks.Len() == 0 {
		return
	}
	os.MkdirAll(mailStateDir, 0o700)
	conf.WriteTmp(ttlFile(t.username), []byte(marks.String()), 0o600)
	reloadDNS()
	t.log(fmt.Sprintf("DNS records are kept by others for %d minutes at most from now on.", liveTTL/60))
}

// lowered tells if a zone is still as lowerTTL left it, one edited meanwhile keeps its edits
func lowered(account, domain string) bool {
	return slices.Contains(conf.Lines(ttlFile(account)), domain+" "+zoneSum(zoneDir+domain+".zone"))
}

// restoreTTL puts the zones back when the visitors stay here
func (t *transferJob) restoreTTL() {
	if !conf.IsFile(ttlFile(t.username)) {
		return
	}
	for _, l := range conf.Lines(ttlFile(t.username)) {
		d, _, _ := strings.Cut(l, " ")
		zone := zoneDir + d + ".zone"
		if lowered(t.username, d) && conf.IsFile(zone+".pre-move") {
			// one for the lower ttl and one for this, or secondary servers keep the lower one
			conf.WriteFileKeep(zone, dnszone.BumpSerial(dnszone.BumpSerial(conf.Read(zone+".pre-move"), time.Now()), time.Now()), false)
		}
		os.Remove(zone + ".pre-move")
	}
	os.Remove(ttlFile(t.username))
	reloadDNS()
}

// originalZone is the file with the zone's own ttl
func originalZone(account, domain string) string {
	if zone := zoneDir + domain + ".zone"; conf.IsFile(zone+".pre-move") && lowered(account, domain) {
		return zone + ".pre-move"
	}
	return zoneDir + domain + ".zone"
}

// switchDNS points this server's zones at the destination, the kept copy lets a cancelled move put them back
func (t *transferJob) switchDNS(domains []string) {
	re := regexp.MustCompile(`(^|[^0-9.])` + regexp.QuoteMeta(t.currentIP) + `($|[^0-9.])`)
	for _, d := range domains {
		zone := zoneDir + d + ".zone"
		if !conf.IsFile(zone) {
			continue
		}
		if originalZone(t.username, d) == zone {
			cp(zone, zone+".pre-move")
		}
		fmt.Println("[LIVE] Updating DNS zone for " + d + " locally")
		if t.currentIP != "" {
			conf.WriteFileKeep(zone, re.ReplaceAllString(conf.Read(zone), "${1}"+t.host+"${2}"), false)
		}
		t.updateZoneFile(zone)
		conf.WriteFileKeep(zone, dnszone.BumpSerial(conf.Read(zone), time.Now()), false)
	}
	os.Remove(ttlFile(t.username))
	reloadDNS()
}

func (t *transferJob) liveDomains() []string {
	var out []string
	for _, l := range text.Lines(sh.Opencli("domains-user", t.username).NoErr().Str()) {
		if f := text.Field(l, 1); strings.Contains(f, ".") {
			out = append(out, f)
		}
	}
	return out
}

// trTrustSource lets this server through the destination's firewall and takes the visitor's address from it
const trTrustSource = `[ -n "$IP" ] || exit 0
command -v csf >/dev/null && csf -a "$IP" "openpanel account transfer" >/dev/null 2>&1
f=${CADDYFILE:-/etc/openpanel/caddy/Caddyfile}
line=$(grep -m1 -E '^[[:space:]]*trusted_proxies static ' "$f") || exit 0
case " $line " in *" $IP "*) exit 0 ;; esac
cp "$f" "$f.pre-transfer"
sed -E "s/^([[:space:]]*trusted_proxies static )/\\1$IP /" "$f.pre-transfer" > "$f.new" && cat "$f.new" > "$f"
podman exec caddy caddy validate --config /etc/caddy/Caddyfile >/dev/null 2>&1 || cat "$f.pre-transfer" > "$f"
rm -f "$f.new" "$f.pre-transfer"
podman exec caddy caddy reload --config /etc/caddy/Caddyfile >/dev/null 2>&1
`

var phpContainerRe = regexp.MustCompile(`^php-fpm-[0-9.]+$`)

const (
	// php keeps logins in its container's /tmp by default, that isn't in any copied folder
	sessionsOut = `d=$(php -r 'if (ini_get("session.save_handler") === "files") echo preg_replace("/^.*;/", "", session_save_path()) ?: sys_get_temp_dir();' 2>/dev/null)
case "$d" in /var/www/html*|"") exit 0 ;; esac
cd "$d" && find . -maxdepth 1 -type f -name 'sess_*' -print0 | tar --null -cPf - --transform "s|^\\.|$d|" -T -`
	sessionsIn = `tar -xPf -`
)

// saveSessions keeps visitors logged in, it runs when no request is left here
func (t *transferJob) saveSessions(containers []string) string {
	dir, err := os.MkdirTemp("", "op-sessions-")
	if err != nil {
		return ""
	}
	for _, n := range containers {
		if !phpContainerRe.MatchString(n) {
			continue
		}
		if f, err := os.OpenFile(dir+"/"+n, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			podman.User(t.context, "exec", n, "sh", "-c", sessionsOut).Stdout(f).NoErr().Timeout(15 * time.Second).Run()
			f.Close()
		}
	}
	return dir
}

func (t *transferJob) restoreSessions(dir string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		f, err := os.Open(dir + "/" + e.Name())
		if err != nil {
			continue
		}
		if st, err := f.Stat(); err == nil && st.Size() > 0 {
			t.ssh(t.execThere(e.Name(), sessionsIn)).StdinReader(f).Quiet().Timeout(30 * time.Second).Run()
		}
		f.Close()
	}
}
