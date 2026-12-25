// ##############################################################################
// Script Name: internal/commands/useracct/transfer_check.go
// Description: Checks user-transfer does on both servers before anything is copied.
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
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
	"opencli/internal/text"
)

const checkPct = 90

// trCheck prints key=value lines about the destination, values from the source come in front of it
const trCheck = `
near() { p=$1; while [ ! -e "$p" ]; do p=$(dirname "$p"); done; echo "$p"; }
space() { d=$(near "$2"); echo "$1=$(stat -c %d "$d") $(df -P -B1 "$d" | awk 'NR==2 {print $2, $4}') $(df -Pi "$d" | awk 'NR==2 {print $2+0, $4+0}')"; }
store=$(grep -E '^email_storage_location=' /etc/openpanel/openadmin/config/admin.ini 2>/dev/null | cut -d= -f2- | xargs)
echo "store=$store"
space home /home
case "$store" in /*) space mail "$store" ;; *) case "$SRC_STORE" in /*) space mail "$SRC_STORE" ;; *) space mail /home ;; esac ;; esac
{ [ -e "/home/$CONTEXT" ] || id -u "$CONTEXT" >/dev/null 2>&1; } && echo "taken=1"
[ -f /usr/local/mail/openmail/compose.yml ] && echo "mail_installed=1"
grep -E '^enabled_modules=' /etc/openpanel/openpanel/conf/openpanel.config 2>/dev/null | tr -d '" ' | cut -d= -f2- | tr , '\n' | grep -qx dns && echo "dns_on=1"
if ps=$(timeout 10 podman ps -a --format '{{.Names}} {{.State}}' 2>/dev/null); then
    echo "podman=1"
    echo "$ps" | while read -r name state _; do [ -n "$name" ] && echo "ct_$name=$state"; done
fi
echo "arch=$(uname -m)"
echo "cpus=$(nproc)"
echo "load=$(cut -d' ' -f3 /proc/loadavg)"
awk '$1=="MemTotal:" {print "ram_total=" $2*1024} $1=="MemAvailable:" {print "ram_free=" $2*1024}' /proc/meminfo
echo "end=1"
`

type trSpace struct {
	dev                             string
	total, free, inodes, inodesFree int64
}

type trNeeds struct {
	context, store, arch              string
	home, mail, homeFiles, mailFiles  int64
	addresses, domains, zones, ftp    int
	cpu                               float64
	ram                               int64
	planLimits                        string
	dedicatedIP, sizeUnknown          bool
	live, force                       bool
	takenDomains                      []string
	contextOwner, username, dstLimits string
	dstDomains                        int
}

func checkGB(n int64) string {
	if n < 1<<30 {
		return fmt.Sprintf("%.0fM", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1fG", float64(n)/(1<<30))
}

func parseSpace(s string) trSpace {
	f := strings.Fields(s)
	if len(f) != 5 {
		return trSpace{}
	}
	n := func(i int) int64 { v, _ := strconv.ParseInt(f[i], 10, 64); return v }
	return trSpace{f[0], n(1), n(2), n(3), n(4)}
}

// evalTransfer splits what's wrong into what stops the transfer and what is only a warning
func evalTransfer(n trNeeds, dst map[string]string) (blockers, warnings []string) {
	block := func(f string, a ...any) { blockers = append(blockers, fmt.Sprintf(f, a...)) }
	warn := func(f string, a ...any) { warnings = append(warnings, fmt.Sprintf(f, a...)) }

	switch {
	case n.contextOwner != "" && n.contextOwner != n.username:
		block("System user %s belongs to the account %s on the destination, the transfer would write over its files.", n.context, n.contextOwner)
	case dst["taken"] == "1" && !n.force:
		block("System user or folder /home/%s already exists on the destination. Remove it there first if it's a leftover, or use --force to write over it.", n.context)
	}
	if len(n.takenDomains) > 0 {
		list := strings.Join(n.takenDomains, ", ")
		if n.live {
			block("Domains already on the destination under another account: %s.", list)
		} else {
			warn("Domains already on the destination under another account, they will be left out: %s.", list)
		}
	}

	space := func(what string, need, files int64, s trSpace) {
		if s.total <= 0 {
			warn("Free disk space for %s could not be read on the destination.", what)
			return
		}
		if need > s.free {
			block("Not enough disk space on the destination for %s: it needs %s and %s is free.", what, checkGB(need), checkGB(s.free))
		} else if pct := (s.total - s.free + need) * 100 / s.total; pct >= checkPct {
			warn("The destination's disk for %s will be %d%% full after the transfer.", what, pct)
		}
		if s.inodes > 0 && files > s.inodesFree {
			block("Not enough free inodes on the destination for %s: it has %d files and %d inodes are free.", what, files, s.inodesFree)
		}
	}
	home, mail := parseSpace(dst["home"]), parseSpace(dst["mail"])
	switch {
	case n.force && dst["taken"] == "1":
		// files that are already there get replaced, so the size says nothing about the space needed
	case n.sizeUnknown:
		warn("The account's size could not be counted, free disk space on the destination was not checked.")
	case n.mail > 0 && home.dev != mail.dev:
		space("the account's files", n.home, n.homeFiles, home)
		space("the account's email", n.mail, n.mailFiles, mail)
	default:
		space("the account", n.home+n.mail, n.homeFiles+n.mailFiles, home)
	}

	total, _ := strconv.ParseInt(dst["ram_total"], 10, 64)
	free, _ := strconv.ParseInt(dst["ram_free"], 10, 64)
	if n.ram > 0 && total > 0 {
		if pct := (total - free + n.ram) * 100 / total; pct >= checkPct {
			warn("The account uses %s of RAM on average and the destination has %s free, RAM there would be %d%% used.", checkGB(n.ram), checkGB(free), pct)
		}
	}
	cpus, _ := strconv.ParseFloat(dst["cpus"], 64)
	load, _ := strconv.ParseFloat(dst["load"], 64)
	if n.cpu > 0 && cpus > 0 && load+n.cpu > cpus {
		warn("The account uses %.1f CPU cores on average and the destination has %.0f with a load of %.1f.", n.cpu, cpus, load)
	}
	if n.arch != dst["arch"] {
		warn("The destination has a different processor (%s, here %s), programs and images copied with the account may not run there.", dst["arch"], n.arch)
	}
	if n.dedicatedIP {
		warn("The account has a dedicated IP address on this server, assign it another one on the destination if it needs it.")
	}
	if n.dstLimits != "" && n.dstLimits != n.planLimits {
		warn("The plan with the same name has other limits on the destination, the account gets those.")
	}
	if n.addresses > 0 && strings.HasPrefix(n.store, "/") != strings.HasPrefix(dst["store"], "/") {
		warn("Email is stored in a different place on the destination, the mail server there won't see the copied messages until you move them.")
	}

	if dst["podman"] != "1" {
		block("Podman doesn't answer on the destination, the account's containers can't start there.")
		return
	}
	down := func(c string) bool { return dst["ct_"+c] != "running" }
	if n.domains > 0 && down("caddy") {
		warn("The web server (Caddy) isn't running on the destination, %d domain(s) of the account need it.", n.domains)
	}
	if n.addresses > 0 && down("openadmin_mailserver") {
		state := "isn't running"
		if dst["mail_installed"] != "1" {
			state = "isn't installed"
		}
		warn("The mail server %s on the destination, %d email address(es) of the account need it.", state, n.addresses)
	}
	if n.zones > 0 {
		if dst["dns_on"] != "1" {
			warn("The DNS module is off on the destination, %d zone(s) of the account need it.", n.zones)
		} else if n.dstDomains > 0 && down("openpanel_dns") {
			warn("The DNS server isn't running on the destination, %d zone(s) of the account need it.", n.zones)
		}
	}
	if dst["ct_openadmin_ftp"] != "" && n.ftp > 0 && down("openadmin_ftp") {
		warn("The FTP server isn't running on the destination, %d FTP account(s) need it.", n.ftp)
	}
	return
}

// averageStats is the mean cores and RAM of docker-collect_stats samples, users can edit that file so odd values are dropped
func averageStats(raw string) (float64, int64) {
	var cpu, ram float64
	n := 0
	for _, l := range strings.Split(raw, "\n") {
		var s struct {
			Memory struct {
				Used struct{ Bytes float64 }
			}
			CPU struct {
				Usage struct{ Human string }
			}
		}
		if json.Unmarshal([]byte(l), &s) != nil {
			continue
		}
		cores, err := strconv.ParseFloat(strings.TrimSuffix(s.CPU.Usage.Human, " cores"), 64)
		b := s.Memory.Used.Bytes
		if err != nil || !(cores >= 0 && cores < 1e5) || !(b >= 0 && b < 1e15) {
			continue
		}
		cpu, ram, n = cpu+cores, ram+b, n+1
	}
	if n == 0 {
		return 0, 0
	}
	return cpu / float64(n), int64(ram / float64(n))
}

// duTotal is du's grand total, du also fails when a file disappears while it counts so only the number matters
func (t *transferJob) duTotal(unit string, args ...string) (int64, bool) {
	all := append([]string{"-sc", unit}, args...)
	c := sh.LowPrio("du", all...)
	if t.noThrottle {
		c = sh.C("du", all...)
	}
	lines := text.Lines(c.NoErr().Str())
	if len(lines) == 0 {
		return 0, false
	}
	f := strings.Fields(lines[len(lines)-1])
	if len(f) == 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(f[0], 10, 64)
	return n, err == nil
}

func (t *transferJob) needs() trNeeds {
	home := "/home/" + t.context
	n := trNeeds{context: t.context, username: t.username, live: t.live, force: t.force, arch: sh.Str("uname", "-m")}
	if n.arch == "" {
		n.arch = runtime.GOARCH
	}
	store, _ := conf.Raw(conf.AdminINI, "email_storage_location")
	n.store = text.Xargs(store)

	var domains []string
	for _, d := range strings.Split(t.q("SELECT d.domain_url FROM domains d JOIN users u ON d.user_id = u.id WHERE u.username = '"+t.username+"';"), "\n") {
		if d != "" {
			domains = append(domains, d)
		}
	}
	n.domains = len(domains)

	// the same files rsyncFiles copies
	args := []string{"--exclude=" + home + "/docker-data", home}
	if conf.IsDir(home + "/docker-data/volumes") {
		args = append(args, home+"/docker-data/volumes")
	}
	var mailDirs []string
	for _, d := range domains {
		if conf.IsFile("/etc/bind/zones/" + d + ".zone") {
			n.zones++
		}
		if dir := strings.TrimSuffix(n.store, "/") + "/" + d; strings.HasPrefix(n.store, "/") && conf.IsDir(dir) {
			mailDirs = append(mailDirs, dir)
		}
	}
	ok := true
	count := func(dst *int64, unit string, args []string) {
		v, good := t.duTotal(unit, args...)
		*dst, ok = v, ok && good
	}
	count(&n.home, "-B1", args)
	count(&n.homeFiles, "--inodes", args)
	if len(mailDirs) > 0 {
		count(&n.mail, "-B1", mailDirs)
		count(&n.mailFiles, "--inodes", mailDirs)
	}
	n.sizeUnknown = !ok

	if len(domains) > 0 {
		re := regexp.MustCompile("(?i)^[^|: ]+@(" + mailDomainAlt(domains) + ")[|: ]")
		for _, f := range []string{"postfix-accounts.cf", "postfix-virtual.cf"} {
			if p := "/usr/local/mail/openmail/docker-data/dms/config/" + f; conf.IsFile(p) {
				n.addresses += len(grepLines(p, re))
			}
		}
	}
	if p := "/etc/openpanel/ftp/users/" + t.context + "/users.list"; conf.IsFile(p) {
		n.ftp = len(grepLines(p, regexp.MustCompile(`\|`)))
	}
	n.dedicatedIP = conf.IsFile(conf.UsersDir + "/" + t.username + "/ip.json")
	if raw, err := tenantfs.Read(home, home+"/resource_usage.txt"); err == nil {
		n.cpu, n.ram = averageStats(string(raw))
	}
	return n
}

const planLimitsSQL = "SELECT CONCAT_WS('|', disk_limit, inodes_limit, domains_limit, websites_limit, email_limit, ftp_limit, db_limit, cpu, ram) FROM plans WHERE name = "

// checkDestination runs before the first change on the destination
func (t *transferJob) checkDestination() {
	t.log("Checking disk space and services on " + t.host + " ...")
	n := t.needs()
	remote := func(sql string) string {
		out, err := t.ssh("mariadb --defaults-extra-file=" + db.ConfigFile + " -D " + db.Database + " -sN").Stdin(sql + "\n").Out()
		if err != nil {
			t.log("[✘] ERROR: Unable to check the database on the remote server. Is mariadb running?")
			cli.Exit(1)
		}
		return strings.TrimSpace(out)
	}
	esc := func(s string) string { return strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(s) }

	n.contextOwner = text.FirstLine(remote("SELECT username FROM users WHERE server = '" + esc(t.context) + "' ORDER BY username = '" + esc(t.username) + "' LIMIT 1;"))
	there := map[string]bool{}
	for _, d := range strings.Split(remote("SELECT d.domain_url FROM domains d JOIN users u ON d.user_id = u.id WHERE u.username <> '"+esc(t.username)+"';"), "\n") {
		if d != "" {
			there[d] = true
		}
	}
	n.dstDomains = len(there)
	for _, d := range strings.Split(t.q("SELECT d.domain_url FROM domains d JOIN users u ON d.user_id = u.id WHERE u.username = '"+t.username+"';"), "\n") {
		if d != "" && there[d] {
			n.takenDomains = append(n.takenDomains, d)
		}
	}
	plan := t.q("SELECT p.name FROM plans p JOIN users u ON u.plan_id = p.id WHERE u.username = '" + t.username + "';")
	n.planLimits = t.q(planLimitsSQL + "'" + esc(plan) + "' LIMIT 1;")
	n.dstLimits = remote(planLimitsSQL + "'" + esc(plan) + "' LIMIT 1;")

	out := t.ssh("bash", "-s").Stdin("CONTEXT=" + bashQuote(t.context) + "\nSRC_STORE=" + bashQuote(n.store) + "\n" + trCheck).NoErr().Str()
	dst := map[string]string{}
	for _, l := range text.Lines(out) {
		if k, v, ok := strings.Cut(l, "="); ok {
			dst[k] = v
		}
	}
	if dst["end"] != "1" {
		t.log("[✘] ERROR: Could not check the destination server, nothing was copied.")
		cli.Exit(1)
	}
	blockers, warnings := evalTransfer(n, dst)
	for _, w := range warnings {
		t.log("[!] Warning: " + w)
	}
	for _, b := range blockers {
		t.log("[✘] ERROR: " + b)
	}
	if len(blockers) > 0 {
		t.log("Nothing was copied.")
		cli.Exit(1)
	}
	// OpenAdmin and scripts have nobody to ask, there the warnings stay in the log
	if st, err := os.Stdin.Stat(); len(warnings) == 0 || t.yes || err != nil || st.Mode()&os.ModeCharDevice == 0 || !sh.OK("test", "-t", "1") {
		return
	}
	fmt.Print("Transfer the account anyway? [y/N]: ")
	l, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(l)); a != "y" && a != "yes" {
		t.log("Transfer cancelled, nothing was copied.")
		cli.Exit(1)
	}
}
