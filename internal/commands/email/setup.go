// ##############################################################################
// Script Name: internal/commands/email/setup.go
// Description: Setup email addresses, forwarders, filters..
// Usage: opencli email-setup <COMMAND> <ATTRIBUTES>
// Author: Stefan Pejcic
// Created: 18.08.2024
// Last Modified: 29.12.2026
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
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/dnszone"
	"opencli/internal/podman"
	"opencli/internal/redis"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/text"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "email-setup",
		Desc:  "Setup email addresses, forwarders, filters..",
		Usage: "opencli email-setup <COMMAND> <ATTRIBUTES>",
		Docs:  "https://openpanel.com/docs/opencli/email/",
		Run:   setup,
	})
	cli.Register(&cli.Command{
		Name:   "email-setup-bg",
		Desc:   "Detached steps of email-setup.",
		Usage:  "opencli email-setup-bg <start-mailserver|chown|welcome|send-access> ARGS...",
		Hidden: true,
		Run:    setupBg,
	})
}

var (
	suFillNewRe = rx.New(`^\* ([^ ]+) \((  /  \) \[%\]| 0 / ~ \) \[0%\])$`)
	suFillOldRe = rx.New(`^\* ([^ ]+) \( ([^ ]+) / ([^ ]+) \) \[[0-9]+%\]$`)
	suDigitsRe  = rx.New(`^[0-9]+$`)
	suSubcmdRe  = rx.New(`^(add|del)$`)
)

// sa returns the nth arg or empty, like an unset $n
func sa(a []string, i int) string {
	if i < len(a) {
		return a[i]
	}
	return ""
}

// numfmt answers plain sizes itself, a mailbox list needs up to 3 per mailbox, the odd ones still go to numfmt
func numfmt(args ...string) (string, bool) {
	in := args[len(args)-1]
	n, err := strconv.ParseInt(in, 10, 64)
	ok := err == nil && n >= 0
	if args[0] == "--from=iec" {
		n, ok = text.FromIEC(in)
	}
	if ok && args[len(args)-2] == "--to=iec" {
		return text.IEC(n), true
	}
	if ok {
		return strconv.FormatInt(n, 10), true
	}
	out, err := sh.C("numfmt", args...).NoErr().Out()
	return out, err == nil
}

func suQuotaLimit(email string) string {
	for _, l := range strings.Split(conf.Read(suQuotas), "\n") {
		if strings.HasPrefix(l, email+":") {
			f := strings.Split(l, ":")
			if len(f) > 1 {
				return f[1]
			}
			return ""
		}
	}
	return ""
}

// suFill rewrites the quota column of accounts dovecot hasn't fully loaded yet
func suFill(in string) string {
	var out strings.Builder
	for _, line := range strings.SplitAfter(in, "\n") {
		if !strings.HasSuffix(line, "\n") {
			break
		}
		line = strings.TrimSuffix(line, "\n")
		if m := suFillNewRe.FindStringSubmatch(line); m != nil {
			limit, ok := numfmt("--from=iec", "--to=iec", suQuotaLimit(m[1]))
			if !ok {
				limit = ""
			}
			if limit == "" {
				limit = "~"
			}
			line = "* " + m[1] + " ( 0 / " + limit + " ) [0%]"
		} else if m := suFillOldRe.FindStringSubmatch(line); m != nil {
			// a changed quota also shows the old limit for a few seconds, the quotas file already has the new one
			email, used := m[1], m[2]
			if limit := suQuotaLimit(email); limit != "" {
				usedB, _ := numfmt("--from=iec", used)
				limitB, _ := numfmt("--from=iec", limit)
				if suDigitsRe.MatchString(usedB) && suDigitsRe.MatchString(limitB) {
					u, _ := strconv.ParseInt(usedB, 10, 64)
					l, _ := strconv.ParseInt(limitB, 10, 64)
					if l > 0 {
						h, _ := numfmt("--to=iec", limitB)
						line = fmt.Sprintf("* %s ( %s / %s ) [%d%%]", email, used, h, u*100/l)
					}
				}
			}
		}
		out.WriteString(line + "\n")
	}
	return out.String()
}

// runSetupCommand runs the setup command in the container, or straight against the config files if it's not up
func runSetupCommand(args []string, w io.Writer) int {
	// setup in the container makes the folder to delete from the address too, so this comes before both
	if bad := suBadAddress(args); bad != "" {
		suEprintf("Error: '%s' is not a valid email address, nothing was changed.\n", bad)
		return 1
	}
	if podman.CanExec(container) {
		rc := sh.Code(sh.C("podman", append([]string{"exec", container, "setup"}, args...)...).Stdout(w).Run())
		// 125 and up is podman failing to run it (container died mid exec), not setup saying no
		if rc < 125 {
			return rc
		}
	}
	suEprintf("Warning: '%s' is not running - writing directly to mailserver config files instead.\n", container)

	var rest []string
	if len(args) > 2 {
		rest = args[2:]
	}
	switch sa(args, 0) + " " + sa(args, 1) {
	case "email add":
		if rc := suEmailAdd(rest); rc != 0 {
			return rc
		}
		// account is on disk now, dms finds it by itself if it's only in its no-accounts restart loop, still no exec after that means the container is dead
		sh.Opencli("email-setup-bg", "start-mailserver").Quiet().Background()
		return 0
	case "email update":
		return suEmailUpdate(rest)
	case "email del":
		return suEmailDel(rest)
	case "email list":
		return suEmailList(w)
	case "quota set":
		return suQuotaSet(rest)
	case "quota del":
		return suQuotaDel(rest)
	}
	suEprintf("Error: '%s %s' requires the mailserver container to be running, and it currently is not.\n", sa(args, 0), sa(args, 1))
	return 1
}

// first line, second field to the end like `read -r _ owner`
func suOwner(who string) string {
	line := strings.SplitN(who, "\n", 2)[0]
	line = strings.TrimLeft(line, " \t")
	i := strings.IndexAny(line, " \t")
	if i < 0 {
		return ""
	}
	return strings.Trim(line[i:], " \t")
}

type suState struct {
	user, domain, owner, opUID string
}

func (s *suState) lookup(email string) {
	if i := strings.LastIndex(email, "@"); i >= 0 {
		s.user = email[:i]
	} else {
		s.user = email
	}
	if i := strings.Index(email, "@"); i >= 0 {
		s.domain = email[i+1:]
	} else {
		s.domain = email
	}
	who, _ := sh.Opencli("domains-whoowns", s.domain, "--context").Out()
	// whoowns exits 0 and prints its errors, which suOwner would otherwise read as a username
	if !strings.Contains(who, "not found in the database") && !strings.HasPrefix(who, "Error") {
		s.owner = suOwner(who)
	}
	if s.owner != "" {
		var st syscall.Stat_t
		if err := syscall.Stat("/home/"+s.owner, &st); err != nil {
			fmt.Fprintf(os.Stderr, "stat: cannot statx '/home/%s': No such file or directory\n", s.owner)
		} else {
			s.opUID = strconv.Itoa(int(st.Uid))
		}
	}
}

func (s *suState) reloadEmailsFile() {
	if s.owner == "" {
		return
	}
	// a failed list must not wipe the file
	allEmails, err := sh.Opencli("email-setup", "email", "list").NoErr().Out()
	if err != nil {
		return
	}
	s.saveEmailsFile(allEmails)
}

// saveEmailsFile takes the list of all mailboxes, a bulk change reads it once for all accounts
func (s *suState) saveEmailsFile(allEmails string) {
	// the panel keeps its files by username, the owner here is the context
	name := db.NameOf(s.owner)
	file := conf.UsersDir + "/" + name + "/emails.yml"
	domains, _ := sh.Opencli("domains-user", name).Out()
	// a suspended account isn't found by its name
	if !slices.Contains(strings.Fields(domains), s.domain) {
		var list []string
		for _, r := range db.Rows("SELECT d.domain_url FROM domains d JOIN users u ON u.id = d.user_id WHERE u.server = '" + db.Escape(s.owner) + "'") {
			list = append(list, r[0])
		}
		if len(list) == 0 {
			return
		}
		domains = strings.Join(list, "\n")
	}
	var b strings.Builder
	for _, d := range strings.Split(domains, "\n") {
		for _, l := range grepAt(allEmails, d) {
			b.WriteString(l + "\n")
		}
	}
	os.WriteFile(file, []byte(b.String()), 0o644)
	// the panel memoizes the list from this file for 1h (GetEmailList), drop it so /emails shows the change now
	redis.DropKey("openpanel_cache_email_list:" + name)
}

func setup(args []string) int {
	if len(args) < 1 {
		fmt.Println("Usage: opencli email-setup <command> [<args>...]")
		fmt.Println("Docs: https://openpanel.com/docs/opencli/email/")
		return 1
	}
	emailGate()

	// --send-welcome is ours, keep it away from the mailserver's setup
	sendWelcome := false
	var a []string
	for _, x := range args {
		if x == "--send-welcome" {
			sendWelcome = true
		} else {
			a = append(a, x)
		}
	}
	a1, a2, a3 := sa(a, 0), sa(a, 1), sa(a, 2)
	pair := a1 + " " + a2

	// only domains of OpenPanel users: their mailboxes get the user's uid, anything else ends up
	// with a root owned maildir dovecot can't write to (stefanpejcic/OpenPanel#1495)
	if pair == "email add" && suEmailRe.MatchString(strings.ToLower(a3)) {
		pre := &suState{}
		pre.lookup(strings.ToLower(a3))
		if pre.owner == "" {
			suEprintf("Error: domain '%s' does not belong to any OpenPanel user, email accounts can only be created for domains added in OpenPanel.\n", pre.domain)
			return 1
		}
	}

	var rc int
	if pair == "email list" {
		// stdout goes through the quota fixer, so run it into a buffer first
		var buf strings.Builder
		if list := fastEmailList(); list != "" {
			buf.WriteString(list)
		} else {
			rc = runSetupCommand(a, &buf)
		}
		fmt.Print(suFill(buf.String()))
	} else {
		rc = runSetupCommand(a, os.Stdout)
	}

	// also when the address was already on the list, it may be from before this check
	if pair == "email restrict" && a3 == "add" && strings.EqualFold(sa(a, 3), "send") && podman.CanExec(container) {
		suEnforceSendList()
	}

	// the access maps are texthash so postfix only rereads them on reload
	if pair == "email restrict" && (a3 == "add" || a3 == "del") && rc == 0 && podman.CanExec(container) {
		sh.C("podman", "exec", container, "postfix", "reload").Quiet().Run()
	}

	// a mailserver still in its no-accounts restart loop can take a moment to show the line, so look again before giving up
	saved := false
	if pair == "email add" && rc == 0 {
		for i := 0; i < 10 && !saved; i++ {
			if i > 0 {
				time.Sleep(time.Second)
			}
			saved = suAccountSaved(strings.ToLower(a3))
		}
		if !saved {
			suEprintf("Error: '%s' was not saved to the mailserver accounts file.\n", a3)
			rc = 1
		}
	}

	st := &suState{}
	if rc == 0 && (a1 == "email" && suAddUpdDel(a2) || a1 == "quota" && (a2 == "set" || a2 == "del")) {
		target := a3
		// 'email del -y|-n <email>': the address comes after the flag
		if pair == "email del" && regexp.MustCompile(`^-[yYnN]$`).MatchString(a3) {
			target = sa(a, 3)
		}
		// docker-mailserver stores 'Name@domain' as 'name@domain'
		target = strings.ToLower(target)
		if suEmailRe.MatchString(target) {
			st.lookup(target)
			if (a2 == "add" || a2 == "update") && st.opUID != "" && suDigitsRe.MatchString(st.opUID) {
				suSetUID(target, st.opUID)
				sh.Opencli("email-setup-bg", "chown", st.opUID, st.domain, st.user).Quiet().Background()
			}
			// reload the cached user file so the OpenPanel UI picks up email/quota add/del changes
			if a2 != "update" && sa(a, 4) != "--wait" {
				st.reloadEmailsFile()
			}
		}
	}

	// dms copies the dkim keys into /etc/opendkim only when the container starts, so new keys signed nothing until a mailserver restart
	if rc == 0 && pair == "config dkim" && podman.CanExec(container) && !dkimLoad() {
		suEprintf("Warning: the DKIM key was saved, but the running mailserver did not load it. Restart the mailserver to start signing with it.\n")
	}

	// a key made for one domain goes into its zone when this server hosts it, domains-add sets the env and adds it itself
	if rc == 0 && pair == "config dkim" && a3 == "domain" && os.Getenv("OPENCLI_DKIM_SKIP_ZONE") == "" {
		suAddDKIMToZone(strings.ToLower(sa(a, 3)))
	}

	// catch-all rules leave out every mailbox and alias, so they follow those
	if rc == 0 && (a1 == "email" || a1 == "alias") && suSubcmdRe.MatchString(a2) {
		// the account is saved by now and the panels read any stdout as a failed add
		sh.Opencli("email-default_sync").NoOut().Run()
	}

	if sendWelcome && a1 == "email" && a2 == "add" && rc == 0 && suEmailRe.MatchString(a3) {
		// panel treats any stdout as failure, so this runs detached and silent
		sh.Opencli("email-setup-bg", "welcome", a3, st.opUID).Quiet().Background()
	}
	return rc
}

const suSendCheck = "check_sender_access texthash:/tmp/docker-mailserver/postfix-send-access.cf"

// suWithSendCheck puts the list of suspended senders first in a postfix restriction, before anything that permits
func suWithSendCheck(cur string) string {
	cur = strings.TrimSpace(cur)
	if cur == "" || strings.Contains(cur, suSendCheck) {
		return cur
	}
	return suSendCheck + ", " + cur
}

// suEnforceSendList makes ports 465 and 587 check the suspended senders too: dms does that only when its container is
// created with a list there, on a running one it adds the check for port 25 alone. The change stays over a restart
func suEnforceSendList() bool {
	for _, name := range []string{"dms_smtpd_sender_restrictions", "mua_sender_restrictions"} {
		cur, _ := srvExec("postconf", "-h", name).NoErr().Out()
		cur = strings.TrimSpace(cur)
		if cur == "" {
			continue
		}
		if val := suWithSendCheck(cur); val != cur {
			if !srvExec("postconf", "-e", name+"="+val).Quiet().OK() || !srvExec("postfix", "reload").Quiet().OK() {
				suEprintf("Warning: suspended addresses can still send, the mailserver did not take the change.\n")
				return false
			}
		}
		return true
	}
	suEprintf("Warning: suspended addresses can still send, the mailserver has no restrictions for senders.\n")
	return false
}

func suAddUpdDel(s string) bool { return s == "add" || s == "update" || s == "del" }

// suSetUID keeps the first two fields of the account line and sets the uid as the third
func suSetUID(email, uid string) {
	set := func(l string) (string, bool) {
		if !strings.HasPrefix(l, email+"|") {
			return l, true
		}
		return suUIDLine(l, uid), true
	}
	if suAccountsOnHost() {
		suEdit(suAccounts, set)
		return
	}
	suEditInContainer(suAccountsInContainer, set)
}

// suUIDLine is email|hash, then the uid
func suUIDLine(l, uid string) string {
	f := strings.Split(l, "|")
	if len(f) < 2 {
		f = append(f, "")
	}
	return f[0] + "|" + f[1] + "|" + uid
}

// the mailserver sees its config dir as /tmp/docker-mailserver
const suAccountsInContainer = "/tmp/docker-mailserver/postfix-accounts.cf"

// false in the openpanel container until it's recreated with the /usr/local/mail/openmail mount opencli license adds
func suAccountsOnHost() bool { return conf.IsDir(suConfigDir) }

// suAccountSaved looks for the account line on disk, or inside the mailserver when the panel container has no mount
func suAccountSaved(email string) bool {
	if suAccountsOnHost() {
		return suHasKey(suAccounts, email, "|", true)
	}
	out, err := sh.C("podman", "exec", container, "cat", suAccountsInContainer).Timeout(10 * time.Second).NoErr().Raw()
	if err != nil {
		return false
	}
	p := strings.ToLower(email) + "|"
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.ToLower(l), p) {
			return true
		}
	}
	return false
}

// suEditInContainer is suEdit for a file only the mailserver can reach, written back in place so its owner and mode stay
func suEditInContainer(file string, fn func(l string) (string, bool)) {
	in, err := sh.C("podman", "exec", container, "cat", file).Timeout(10 * time.Second).NoErr().Raw()
	if err != nil {
		suEprintf("Warning: could not read %s in %s.\n", file, container)
		return
	}
	var out strings.Builder
	for _, l := range strings.SplitAfter(in, "\n") {
		if l == "" {
			continue
		}
		nl, t := "", l
		if strings.HasSuffix(l, "\n") {
			nl, t = "\n", strings.TrimSuffix(l, "\n")
		}
		if n, keep := fn(t); keep {
			out.WriteString(n + nl)
		}
	}
	if out.String() == in {
		return
	}
	script := `t=$(mktemp) && cat > "$t" && cat "$t" > "$1"; rc=$?; rm -f "$t"; exit $rc`
	if sh.C("podman", "exec", "-i", container, "sh", "-c", script, "sh", file).Stdin(out.String()).Timeout(10*time.Second).Quiet().Run() != nil {
		suEprintf("Warning: could not write %s in %s.\n", file, container)
	}
}

var (
	suZoneDir = "/etc/bind/zones/"
	suDKIMDir = mailDir + "/docker-data/dms/config/opendkim/keys/"
	suDKIMRe  = rx.New(`^mail\._domainkey[[:space:]]+IN`)
)

func suBumpSerial(zone string, now time.Time) string { return dnszone.BumpSerial(zone, now) }

// suAddDKIMToZone appends mail.txt to the domain's own zone file, leaves zones that already have a mail._domainkey record alone
func suAddDKIMToZone(domain string) {
	if domain == "" || strings.ContainsAny(domain, `/\`) || strings.Contains(domain, "..") {
		return
	}
	zone := suZoneDir + domain + ".zone"
	key := suDKIMDir + domain + "/mail.txt"
	if !conf.IsFile(zone) || !conf.IsFile(key) || strings.Contains(conf.Read(zone), "mail._domainkey") {
		return
	}
	lines := strings.Split(conf.Read(key), "\n")
	for i, l := range lines {
		lines[i] = suDKIMRe.ReplaceAllLiteralString(l, "mail._domainkey\t14400\tIN")
	}
	// the serial goes up with the record, or secondary DNS servers keep the zone without it
	text := suBumpSerial(conf.Read(zone), time.Now().UTC()) + "\n" + strings.Join(lines, "\n") + "\n"
	if conf.WriteFileKeep(zone, text, false) != nil {
		return
	}
	if podman.IsRunning("openpanel_dns") {
		sh.C("podman", "exec", "openpanel_dns", "rndc", "reload", domain).Quiet().Run()
	}
	fmt.Println("DKIM record mail._domainkey was added to the DNS zone of " + domain)
}
