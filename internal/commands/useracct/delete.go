// ##############################################################################
// Script Name: internal/commands/useracct/delete.go
// Description: Delete user account and permanently remove all their data.
// Usage: opencli user-delete <username> [-y]
// Author: Stefan Pejcic
// Created: 01.10.2023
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

package useracct

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"opencli/internal/backupsv2"
	"opencli/internal/bandwidth"
	"opencli/internal/caddy"
	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/domainlock"
	"opencli/internal/domlog"
	"opencli/internal/ftplock"
	"opencli/internal/grant"
	"opencli/internal/mail"
	"opencli/internal/redis"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/text"
	"opencli/internal/waflog"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "user-delete",
		Desc:  "Delete user account and permanently remove all their data.",
		Usage: "opencli user-delete <username> [-y]",
		Run:   del,
	})
}

// isTTY tells if stdin is a terminal, read -p only shows its prompt then
func isTTY(f *os.File) bool {
	var t syscall.Termios
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return e == 0
}

var delSuspendedRe = rx.New(`^SUSPENDED_[0-9]{14}_`)

type delJob struct {
	username, userID, context string
}

func del(args []string) int {
	if len(args) < 1 || len(args) > 2 {
		fmt.Println("Usage: opencli user-delete <username> [-y]")
		return 1
	}
	username := args[0]
	skip := len(args) > 1 && args[1] == "-y"
	if username == "" {
		fmt.Println("ERROR: Username is required.")
		return 1
	}
	// only the prefix of a suspended account, "x_stefan" must not delete stefan
	username = delSuspendedRe.ReplaceAllString(username, "")

	// 1. -y
	if !skip {
		if isTTY(os.Stdin) {
			fmt.Fprintf(os.Stderr, "This will permanently delete user '%s' and all associated data. Confirm? [Y/n]: ", username)
		}
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		line = strings.ToLower(strings.TrimSuffix(line, "\n"))
		if !regexp.MustCompile(`^(yes|y| )`).MatchString(line) {
			fmt.Printf("Operation canceled for user '%s'.\n", username)
			return 0
		}
	}
	db.Require()
	j := &delJob{username: username}

	// 2. get docker context and user ID from database
	j.userInfo()
	retire := delBackups(j.username, j.context)

	// 3. in parallel: delete emails, delete ftp accounts, files of the domains, homedir, postfwd limits
	j.deleteEmails()
	var wg sync.WaitGroup
	for _, f := range []func(){j.deleteFTP, j.deleteDomains, j.deleteFiles} {
		wg.Add(1)
		go func(f func()) { defer wg.Done(); f() }(f)
	}
	j.deleteSystemUser() // NOT DETACHED TO TEST FOR https://github.com/stefanpejcic/OpenPanel/issues/1023
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Delete hourly email limits for the user
		sh.Opencli("email-ratelimit", "--delete-user="+username).Quiet().Run()
	}()

	// 4. wait for all of the above functions to finish
	wg.Wait()

	if err := j.deleteRows(); err != nil {
		cli.Fail("ERROR: The files of '%s' are deleted but the account is still in the database, run the same command again when the database works.", username)
	}

	retire()

	// only after the domains are gone, Caddy can't reload while one still imports it
	os.Remove("/etc/openpanel/caddy/deny/" + j.context + ".ips")

	// email history, waits for a log sync that could write the file back while the folder was being removed
	sh.Opencli("email-track", "clear", "--user="+username).Quiet().Run()
	os.RemoveAll(filepath.Join(conf.UsersDir, username))

	// 5. notify
	fmt.Printf("User %s deleted successfully.\n", username)
	sh.Opencli("sentinel", "--action=user_delete", "--title=User account deleted", "--message=User account '"+username+"' has been deleted.").Quiet().Background()

	// 6. refresh resellers usage
	delRefreshResellers()
	sh.Opencli("user-quota").Quiet().Background()
	return 0
}

func (j *delJob) userInfo() {
	esc := db.Escape(j.username)
	// exact name or SUSPENDED_<14 digit timestamp>_<name>, exact name first
	out, _ := db.Cmd(`
        SELECT id, server FROM users
        WHERE username='`+esc+`'
           OR (username REGEXP '^SUSPENDED_[0-9]{14}_' AND SUBSTRING(username, 26) = '`+esc+`')
        ORDER BY username='`+esc+`' DESC
        LIMIT 1;
    `, "-N").Out()
	f := strings.Fields(text.FirstLine(out))
	if len(f) > 0 {
		j.userID = f[0]
	}
	if len(f) > 1 {
		j.context = strings.Join(f[1:], " ")
	}
	if j.userID == "" {
		cli.Fail("ERROR: User '%s' not found in the database.", j.username)
	}
	if j.context == "" {
		cli.Fail("ERROR: Could not determine podman context for '%s'.", j.username)
	}
}

// deleteDomains ends the logins and removes what every domain has outside of the home, the database is left for last
func (j *delJob) deleteDomains() {
	// one per row, GROUP_CONCAT cuts a long list in the middle of a name
	var domains []string
	for _, r := range db.Rows("SELECT domain_url FROM domains WHERE user_id='" + j.userID + "';") {
		if r[0] != "" {
			domains = append(domains, r[0])
		}
	}

	// tokens and passkeys first and on their own, the tables may not exist yet and that must not stop the delete
	for _, t := range []string{"mcp_tokens", "user_passkeys"} {
		db.Cmd("DELETE FROM " + t + " WHERE user_id='" + j.userID + "';").NoErr().Run()
	}
	j.endSessions()

	// delete domain files, emails and reload Caddy
	os.RemoveAll("/var/log/caddy/stats/" + j.username) // goaccess reports
	if len(domains) == 0 {
		return
	}
	storage, _ := conf.Raw(conf.AdminINI, "email_storage_location")
	storage = text.Xargs(storage)
	var paths []string
	waflog.Purge(domains...)
	for _, d := range domains {
		domainlock.Forget(d)
		if strings.HasPrefix(storage, "/") && storage != "user_dir" {
			paths = append(paths, storage+"/"+d)
		}
		paths = append(paths,
			"/etc/openpanel/caddy/domains/"+d+".conf",
			"/etc/openpanel/caddy/suspended_domains/"+d+".conf",
			"/etc/bind/zones/"+d+".zone",
		)
		named := "/etc/bind/named.conf.local"
		unlock := conf.Lock(named)
		if strings.Contains(conf.Read(named), `zone "`+d+`"`) {
			start, err1 := regexp.Compile(`zone "` + regexp.QuoteMeta(d) + `" IN {`)
			end := regexp.MustCompile(`};`)
			if err1 == nil {
				in := false
				var keep []string
				for _, l := range conf.Lines(named) {
					if !in && start.MatchString(l) {
						in = true
						continue
					}
					if in {
						if end.MatchString(l) {
							in = false
						}
						continue
					}
					keep = append(keep, l)
				}
				out := strings.Join(keep, "\n")
				if len(keep) > 0 {
					out += "\n"
				}
				conf.WriteFileKeep(named, out, false)
			}
		}
		unlock()
	}
	for _, p := range paths {
		os.RemoveAll(p)
	}
	// reload webserver and dns; the domain logs go only after the reload, until then Caddy still writes to them
	caddy.Reload(90 * time.Second)
	domlog.Remove(domains...)
	for _, d := range domains {
		mail.RemoveDKIM(d)
	}
	// same for custom certs, a reload that read the old config fails without them
	for _, d := range domains {
		os.RemoveAll("/etc/openpanel/caddy/ssl/custom/" + d)
	}
	sh.C("podman", "exec", "openpanel_dns", "rndc", "reconfig").Quiet().Background()
}

func (j *delJob) endSessions() {
	redis.DropUserSessions(j.userID)
	grant.RevokeLogins(j.username)
	redis.DropUserCache(j.userID, j.username)
	// the account is gone, so drop every cached key under its name, otherwise a new user with the same name sees the old data
	redis.DropPattern("openpanel_cache_*:"+j.username, "openpanel_cache_*:"+j.username+":*")
}

// deleteRows is the last step, until then an interrupted delete can be started again. One transaction, a half deleted account has no way back
func (j *delJob) deleteRows() error {
	id := j.userID
	err := db.Cmd("START TRANSACTION; " +
		"DELETE FROM sites WHERE domain_id IN (SELECT domain_id FROM domains WHERE user_id='" + id + "'); " +
		"DELETE FROM domains WHERE user_id='" + id + "'; " +
		"DELETE FROM users WHERE id='" + id + "'; COMMIT;").Run()
	// again, whoever had the panel open could have filled them meanwhile
	j.endSessions()
	return err
}

// field2 is `read -r _ x _`, the second whitespace separated word
func field2(l string) (string, string) {
	f := strings.Fields(l)
	a, b := "", ""
	if len(f) > 1 {
		a = f[1]
	}
	if len(f) > 2 {
		b = strings.Join(f[2:], " ")
	}
	return a, b
}

func sortUniq(in []string) []string {
	// printf '%s\n' of an empty array still prints one empty line
	if len(in) == 0 {
		return []string{""}
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// notForeign drops addresses whose domain another account has now, the saved lists can be older than that
func notForeign(addresses []string, foreign map[string]bool) []string {
	return slices.DeleteFunc(addresses, func(a string) bool {
		return foreign[strings.ToLower(a[strings.LastIndex(a, "@")+1:])]
	})
}

func (j *delJob) deleteEmails() {
	core := conf.UsersDir + "/" + j.username
	foreign := map[string]bool{}
	for _, r := range db.Rows("SELECT domain_url FROM domains WHERE user_id <> '" + j.userID + "'") {
		foreign[strings.ToLower(r[0])] = true
	}
	// forwarding a suspension turned off comes back first, or the alias would return after it's deleted
	for _, r := range db.Rows("SELECT domain_url FROM domains WHERE user_id = '" + j.userID + "'") {
		domainlock.Forget(r[0])
	}
	var domains, emails []string
	if conf.IsFile(core + "/emails.yml") {
		for _, l := range conf.Lines(core + "/emails.yml") {
			if e, _ := field2(l); e != "" {
				emails = append(emails, e)
				d := e
				if i := strings.IndexByte(e, '@'); i >= 0 {
					d = e[i+1:]
				}
				if d != "" {
					domains = append(domains, d)
				}
			}
		}
	}

	// emails.yml is only rewritten when /emails is opened, so also catch live mailboxes on the user's domains
	dbDomains, _ := db.Cmd("SELECT domain_url FROM domains WHERE user_id='"+j.userID+"';", "-N").NoErr().Out()
	if dbDomains != "" {
		own := map[string]bool{}
		for _, d := range strings.Split(strings.ToLower(dbDomains), "\n") {
			own[d] = true
		}
		list := sh.Opencli("email-setup", "email", "list").NoErr().Str()
		for _, l := range text.Lines(list) {
			f := strings.Fields(l)
			if len(f) < 2 || f[0] != "*" {
				continue
			}
			p := strings.Split(strings.ToLower(f[1]), "@")
			if len(p) > 1 && own[p[1]] {
				if !strings.Contains(" "+strings.Join(emails, " ")+" ", " "+f[1]+" ") {
					emails = append(emails, f[1])
				}
			}
		}
		for _, d := range strings.Split(dbDomains, "\n") {
			if d != "" {
				domains = append(domains, d)
			}
		}
	}

	emails = notForeign(emails, foreign)
	// not backgrounded, a detached del got lost and left the mailboxes behind
	if len(emails) > 0 {
		sh.Opencli(append([]string{"email-setup", "email", "del", "-y"}, emails...)...).Quiet().Run()
	}
	domains = sortUniq(domains)

	if aliasesFile := core + "/aliases.yml"; conf.IsFile(aliasesFile) {
		var aliases []string
		for _, l := range conf.Lines(aliasesFile) {
			if e, _ := field2(l); e != "" {
				aliases = append(aliases, e)
				d := e
				if i := strings.IndexByte(e, '@'); i >= 0 {
					d = e[i+1:]
				}
				if d != "" {
					domains = append(domains, d)
				}
			}
		}
		if aliases = notForeign(aliases, foreign); len(aliases) > 0 {
			sh.Opencli(append([]string{"email-setup", "alias", "del"}, aliases...)...).Quiet().Background()
		}
	}
	domains = notForeign(sortUniq(domains), foreign)

	// regex aliases (default email address / catch-all)
	regexFile := "/usr/local/mail/openmail/docker-data/dms/config/postfix-regex.cf"
	if conf.IsFile(regexFile) && len(domains) > 0 {
		unlock := conf.Lock(regexFile)
		var keep []string
		changed := false
		for _, l := range conf.Lines(regexFile) {
			f := strings.Fields(l)
			if len(f) == 0 {
				continue
			}
			pattern := f[0]
			target := strings.TrimSpace(strings.TrimPrefix(strings.TrimLeft(l, " \t"), pattern))
			matched := false
			for _, d := range domains {
				if strings.ToLower(pattern) == "/*@"+strings.ToLower(d)+"/" {
					matched = true
					break
				}
			}
			if matched {
				changed = true
			} else {
				keep = append(keep, pattern+" "+target)
			}
		}
		if changed {
			out := ""
			for _, k := range keep {
				out += k + "\n"
			}
			tmp := regexFile + ".opencli-tmp"
			changed = os.WriteFile(tmp, []byte(out), 0o600) == nil && os.Rename(tmp, regexFile) == nil
		}
		unlock()
		if changed {
			sh.Opencli("email-default_sync").Run()
		}
	}
}

func (j *delJob) deleteFTP() {
	dir := "/etc/openpanel/ftp/users/" + j.context
	if conf.IsDir(dir) {
		ftplock.Set(j.context, true) // ends open connections
		if conf.IsFile(dir + "/users.list") {
			for _, l := range conf.Lines(dir + "/users.list") {
				u, _, _ := strings.Cut(l, "|")
				u = strings.TrimLeft(u, " \t")
				if u != "" {
					sh.C("podman", "exec", "openadmin_ftp", "deluser", u).Run()
				}
			}
		}
		os.RemoveAll(dir)
		sh.Opencli("ftp-users").Quiet().Run()
	}
	if sh.C("podman", "exec", "openadmin_ftp", "getent", "group", j.context).Quiet().OK() {
		sh.C("podman", "exec", "openadmin_ftp", "delgroup", j.context).Quiet().Run()
	}
}

func (j *delJob) deleteFiles() {
	if conf.IsDir("/home/" + j.context) {
		os.RemoveAll("/home/" + j.context)
	}
	os.RemoveAll(filepath.Join(conf.UsersDir, j.context))
	// differs from the context after user-rename
	if j.username != "" {
		os.RemoveAll(filepath.Join(conf.UsersDir, j.username))
	}
}

func (j *delJob) deleteSystemUser() {
	ctx := j.context
	uid := sysUID(ctx)

	fsAgent(ctx, false)
	// stop the user's systemd and podman first, with linger on they'd keep /run/user/<uid> alive
	sh.C("loginctl", "disable-linger", ctx).NoErr().Run()
	if text.IsInt(uid) {
		sh.C("systemctl", "stop", "user@"+uid+".service").NoErr().Run()
	}

	// kill by both real and effective/saved uid, then loop until gone
	sh.C("pkill", "-9", "-u", ctx).NoErr().Run()
	for i := 0; i < 10; i++ {
		if !sh.C("pgrep", "-u", ctx).Quiet().OK() {
			break
		}
		sh.C("pkill", "-9", "-u", ctx).NoErr().Run()
		time.Sleep(250 * time.Millisecond)
	}

	// last resort: still processes? force with loginctl / kill by name lookup
	if sh.C("pgrep", "-u", ctx).Quiet().OK() {
		sh.C("loginctl", "terminate-user", ctx).NoErr().Run()
		time.Sleep(time.Second)
		sh.C("pkill", "-9", "-u", ctx).NoErr().Run()
	}

	if sh.Has("userdel") {
		sh.C("userdel", "-f", "-r", ctx).Run() // -f forces even if logged in / process running
	} else if sh.Has("deluser") {
		sh.C("deluser", "--remove-home", ctx).Run()
	}

	if text.IsInt(uid) && text.Atoi(uid) >= 1000 {
		// the port speed filters are keyed by uid, an account that reuses it would get this one's limit
		bandwidth.Remove(text.Atoi(uid))
		// a new account that gets this uid would inherit the old podman network state from here and its containers wouldn't start
		os.RemoveAll("/run/user/" + uid)
		// drop the Delegate= slice override add.sh created, so an account that reuses this uid doesn't inherit it
		os.RemoveAll("/etc/systemd/system/user-" + uid + ".slice.d")
	}
	// if the stop timed out or the pkill above hit the user manager, user@<uid> stays failed and the server shows degraded
	if text.IsInt(uid) {
		sh.C("systemctl", "reset-failed", "user@"+uid+".service", "user-runtime-dir@"+uid+".service").NoErr().Run()
	}
}

func delRefreshResellers() {
	// todo: optimize, this checks all resellers instead of just the account owner
	files, _ := filepath.Glob("/etc/openpanel/openadmin/resellers/*.json")
	for _, f := range files {
		if !conf.IsFile(f) {
			continue
		}
		r := strings.TrimSuffix(filepath.Base(f), ".json")
		n, err := db.Cmd("SELECT COUNT(*) FROM users WHERE owner='"+db.Escape(r)+"';", "-N").Out()
		if err == nil {
			jqSetNumber(f, "current_accounts", n)
		}
	}
}

// delBackups stops a running backup of the account. Its backups stay at the destination, retire puts the key where a new account with that name can't use it
func delBackups(username, ctx string) (retire func()) {
	if ctx == "" {
		return func() {}
	}
	f := strings.SplitN(db.Value("SELECT CONCAT(IFNULL(u.owner,''), '|', IFNULL(p.name,'')) FROM users u LEFT JOIN plans p ON p.id = u.plan_id WHERE u.server = '"+db.Escape(ctx)+"' LIMIT 1"), "|", 2)
	a := backupsv2.KitAccount{Username: username, Context: ctx, Owner: f[0]}
	if len(f) > 1 {
		a.Plan = f[1]
	}
	if a.Owner == "root" {
		a.Owner = ""
	}
	k, err := backupsv2.Handoff(a, time.Minute)
	if err != nil {
		k, err = backupsv2.MakeKit(a)
	}
	return func() {
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: the backup key of '%s' could not be read: %v\n", username, err)
			k = backupsv2.Kit{Account: a}
		}
		if err := backupsv2.Retire(k); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: the backup key of '%s' is still in place: %v\n", username, err)
		}
	}
}
