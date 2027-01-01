// ##############################################################################
// Script Name: internal/commands/useracct/restore.go
// Description: Restores a single OpenPanel user account from a full account .tar.gz backup.
// Usage: opencli user-restore --file <ARCHIVE> [--force] [--new-username=NAME] [--reseller=NAME] [--quiet] [--temp-dir=<PATH> ]
// Author: Stefan Pejcic
// Created: 01.10.2023
// Last Modified: 11.12.2026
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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/cli"
	"opencli/internal/commands/domainsadd"
	"opencli/internal/conf"
	"opencli/internal/crons"
	"opencli/internal/db"
	"opencli/internal/domainlock"
	"opencli/internal/ftplock"
	"opencli/internal/podman"
	"opencli/internal/pubip"
	"opencli/internal/reseller"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
	"opencli/internal/text"
	wm "opencli/internal/webmail"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "user-restore",
		Desc:  "Restores a single OpenPanel user account from a full account .tar.gz backup.",
		Usage: "opencli user-restore --file <ARCHIVE> [--force] [--new-username=NAME] [--reseller=NAME] [--quiet] [--temp-dir=<PATH> ]",
		Docs:  "https://openpanel.com/docs/opencli/user/",
		Run:   restore,
	})
}

const restoreMailContainer = "openadmin_mailserver"

type restoreJob struct {
	archive, work, newUsername, resellerName string
	domains                                  map[string]bool
	force, quiet                             bool
	logFile                                  string
	warnings                                 []string

	domainsAdded, domainsSkipped int
	ftpCreated, ftpSkipped       int
	emailsAdded, emailsSkipped   int
	systemUserStatus, planStatus string
	userID, newIP                string

	man                       map[string]string
	username, context         string
	origUsername, origContext string
	usernameExists            string
	resellerFile              string
	notRunning                int
	unlockReseller            func()
	srcSubUID, dstSubUID      string
	srcSubGID, dstSubGID      string
}

func (r *restoreJob) log(msg string) {
	line := "[" + time.Now().Format("2006-01-02 15:04:05") + "] " + msg + "\n"
	if !r.quiet {
		fmt.Print(line)
	}
	appendFile(r.logFile, line)
}

func (r *restoreJob) warn(msg string) {
	r.warnings = append(r.warnings, msg)
	r.log("WARNING: " + msg)
}

func (r *restoreJob) die(msg string) {
	r.log("FATAL ERROR: " + msg)
	cli.Exit(1)
}

func (r *restoreJob) slog(msg string) {
	fmt.Println(msg)
	appendFile(r.logFile, msg+"\n")
}

func restoreQ(q string) string {
	out, _ := db.Cmd(q, "-N", "-s").Out()
	return out
}

// mysqlRun pipes sql into mariadb like mysql_run without -D
func mysqlRun(sql string, flags ...string) {
	sh.C("mariadb", append([]string{"--defaults-extra-file=" + db.ConfigFile}, flags...)...).Stdin(sql).Run()
}

func restore(args []string) int {
	start := time.Now()
	r := &restoreJob{systemUserStatus: "created", planStatus: "imported", man: map[string]string{}}
	for i := 0; i < len(args); {
		a := args[i]
		switch {
		case a == "--file":
			r.archive = cli.Arg(args, i+1)
			i += 2
		case a == "--force":
			r.force = true
			i++
		case a == "--quiet":
			r.quiet = true
			i++
		case strings.HasPrefix(a, "--temp-dir="):
			r.work = a[strings.IndexByte(a, '=')+1:]
			i++
		case strings.HasPrefix(a, "--new-username="):
			r.newUsername = a[strings.IndexByte(a, '=')+1:]
			i++
		case a == "--new-username":
			r.newUsername = cli.Arg(args, i+1)
			i += 2
		case strings.HasPrefix(a, "--reseller="):
			r.resellerName = a[strings.IndexByte(a, '=')+1:]
			i++
		default:
			cli.Fail("[ERROR] Unknown option: %s", a)
		}
	}
	if r.archive == "" {
		cli.Fail("Usage: opencli user-restore --file <ARCHIVE> [--force] [--new-username=NAME] [--reseller=NAME] [--temp-dir=/home/] [--quiet]")
	}
	if !conf.IsFile(r.archive) {
		cli.Fail("[ERROR] Archive not found: %s", r.archive)
	}
	if abs, err := filepath.Abs(r.archive); err == nil {
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			r.archive = real
		}
	}
	if r.work == "" {
		w, err := os.MkdirTemp("/tmp", "oprestore.")
		if err != nil {
			cli.Fail("[ERROR] Failed to create temporary directory")
		}
		r.work = w
	} else {
		if os.MkdirAll(r.work, 0o755) != nil {
			cli.Fail("[ERROR] Cannot create WORK dir: %s", r.work)
		}
		if dirHasEntries(r.work) {
			cli.Fail("[ERROR] WORK dir not empty: %s - remove the --temp-dir= flag to use /tmp/ instead OR create a new subdirectory (e.g. --temp-dir=/home/restore_process)", r.work)
		}
	}
	db.Require()
	editionKey, _ := conf.Raw(conf.Panel, "key")
	defer os.RemoveAll(r.work)

	timestamp := time.Now().Format("2006-01-02_15-04-05")
	os.MkdirAll("/var/log/openpanel/admin/imports", 0o755)
	r.logFile = "/var/log/openpanel/admin/imports/openpanel-import_" + timestamp + ".log"

	fmt.Println("Import started, log file: " + r.logFile)
	r.log("Log file: " + r.logFile)
	r.log("PID: " + strconv.Itoa(os.Getpid()))
	r.log("Archive: " + r.archive)
	// OpenAdmin shows this log only to this reseller
	if r.resellerName != "" {
		r.log("Reseller: " + r.resellerName)
	}

	r.checkDiskExtract()

	r.log("Extracting archive ...")
	lf, _ := os.OpenFile(r.logFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	full, err := r.extract(lf)
	lf.Close()
	if full {
		r.die("The archive is much bigger than it says and was filling the disk, extraction stopped.")
	}
	if err != nil {
		r.die("Failed to extract archive.")
	}

	r.sanitizeWork()
	if !conf.IsFile(r.work + "/manifest.env") {
		r.die("manifest.env missing from archive.")
	}
	r.parseManifest()
	m := r.man
	r.username, r.context = m["USERNAME"], m["CONTEXT"]
	if r.username == "" || r.context == "" {
		r.die("Invalid manifest: USERNAME/CONTEXT empty.")
	}
	// these go into SQL, paths and useradd, same rule as user-add
	if !addUsernameRe.MatchString(r.username) {
		r.die("Invalid manifest: bad USERNAME.")
	}
	if !addUsernameRe.MatchString(r.context) {
		r.die("Invalid manifest: bad CONTEXT.")
	}
	if m["SOURCE_UID"] != "" && !text.IsInt(m["SOURCE_UID"]) {
		r.die("Invalid manifest: bad SOURCE_UID.")
	}
	if m["SOURCE_GID"] != "" && !text.IsInt(m["SOURCE_GID"]) {
		r.die("Invalid manifest: bad SOURCE_GID.")
	}
	if !regexp.MustCompile(`^[0-9.]*$`).MatchString(m["BACKUP_FORMAT_VERSION"]) {
		r.die("Invalid manifest: bad BACKUP_FORMAT_VERSION.")
	}

	r.origUsername, r.origContext = r.username, r.context
	if r.newUsername != "" {
		if !addUsernameRe.MatchString(r.newUsername) {
			r.die("Invalid --new-username.")
		}
		r.username, r.context = r.newUsername, r.newUsername
		r.log("Username remapped: " + r.origUsername + " → " + r.username + "  |  Context: " + r.origContext + " → " + r.context)
	}

	r.newIP = pubip.Get()
	r.log("Restoring '" + r.username + "' (context: " + r.context + ")  format v" + m["BACKUP_FORMAT_VERSION"])

	unlock, busy := cli.LockAccounts("user-restore", []string{r.username}, false)
	if busy != "" {
		r.die(busy)
	}
	defer unlock()
	r.checkContextFree()

	// Pre-flight
	r.usernameExists = restoreQ("SELECT COUNT(*) FROM users WHERE username='" + r.username + "';")
	if text.Atoi(r.usernameExists) > 0 {
		if !r.force {
			r.die("Username '" + r.username + "' already exists. Re-run with --force to overwrite.")
		}
		r.warn("Username '" + r.username + "' exists — overwriting because --force was given.")
	}
	if editionKey == "" {
		count := restoreQ("SELECT COUNT(*) FROM users;")
		if text.Atoi(count) >= 3 && text.Atoi(r.usernameExists) == 0 {
			r.die("Community edition limit: 3 accounts. Upgrade to Enterprise for more.")
		}
		// --force drops this account's domains first, and domains owned by someone else get skipped later
		if conf.IsFile(r.work + "/db/domains.list") {
			other := restoreQ("SELECT d.domain_url FROM domains d JOIN users u ON d.user_id = u.id WHERE u.username <> '" + db.Escape(r.username) + "';")
			set := map[string]bool{}
			otherCount := 0
			for _, l := range strings.Split(other, "\n") {
				set[l] = true
				if l != "" {
					otherCount++
				}
			}
			newCount := 0
			for _, l := range conf.Lines(r.work + "/db/domains.list") {
				d := text.Field(l, 1)
				if d != "" && !set[d] {
					newCount++
				}
			}
			if otherCount+newCount > 50 {
				r.die(fmt.Sprintf("Community edition limit: 50 domains. This restore would bring the server to %d. Upgrade to Enterprise for more.", otherCount+newCount))
			}
		}
	}

	// a reseller restore has to fit the reseller's limits before anything is created
	if r.resellerName != "" {
		ok := sh.C("sqlite3", "/etc/openpanel/openadmin/users.db", "SELECT COUNT(*) FROM user WHERE username='"+addEscape(r.resellerName)+"' AND role='reseller';").NoErr().Str()
		if text.Atoi(ok) < 1 {
			r.die("User '" + r.resellerName + "' is not a reseller.")
		}
		if r.force {
			r.die("Resellers can't overwrite existing accounts with --force.")
		}
		// the next restore or new account of the reseller waits until this one counts
		r.unlockReseller = conf.Lock(reseller.AccountsLock(r.resellerName))
		r.resellerFile = reseller.LimitsFile(r.resellerName)
		accounts := restoreQ("SELECT COUNT(*) FROM users WHERE owner='" + db.Escape(r.resellerName) + "';")
		max, _ := jqRaw(r.resellerFile, "max_accounts", "0")
		if text.IsInt(max) && text.Atoi(max) > 0 && text.Atoi(accounts) >= text.Atoi(max) {
			r.die("Reseller '" + r.resellerName + "' has reached the maximum account limit (" + max + ").")
		}
		if reseller.OverDisk(r.resellerFile) {
			r.die("Reseller '" + r.resellerName + "' has reached the maximum disk usage limit.")
		}
		plan := ""
		if p := r.archivePlan(); p != nil {
			plan = p.name
		}
		planID := ""
		if plan != "" {
			planID = restoreQ("SELECT id FROM plans WHERE name='" + db.Escape(plan) + "' LIMIT 1;")
		}
		if planID == "" {
			r.die("Plan '" + plan + "' from the backup doesn't exist on this server, resellers can only restore onto plans that are assigned to them.")
		}
		if !reseller.PlanAllowed(r.resellerFile, planID) {
			r.die("Plan '" + plan + "' is not assigned to reseller '" + r.resellerName + "'.")
		}
		r.log("Reseller '" + r.resellerName + "' limits ok, plan '" + plan + "' is allowed.")
	}

	r.restoreSystemUser()
	r.keepPorts()
	r.restoreHome()
	r.freePorts()
	r.restoreDatabase()
	if r.unlockReseller != nil {
		r.unlockReseller()
	}
	r.restoreStaticConfig()
	r.restoreDomains()
	r.restoreExternalMail()
	r.restoreFTP()
	r.restoreEmail()
	r.suspendServices()
	r.restoreDocker()
	r.stopSuspendedApps()

	// 9) Reload services + quotas
	if d := r.work + "/caddy/stats/" + r.origUsername; conf.IsDir(d) {
		os.MkdirAll("/var/log/caddy/stats/", 0o755)
		cpAContents(d, "/var/log/caddy/stats/"+r.username)
	}
	r.log("Reloading services ...")
	// only what isn't running, podman-compose up recreates running ones when the compose file was edited since and drops every site
	podman.EnsureRunning("openpanel", "/root", "openpanel", 30)
	podman.EnsureRunning("openpanel_dns", "/root", "bind9", 30)
	podman.EnsureRunning("caddy", "/root", "caddy", 30)
	sh.C("podman", "exec", "caddy", "caddy", "reload").Quiet().Run()
	r.log("Recalculating quotas ...")
	sh.Opencli("user-quota", "--update", r.username).Quiet().Run()

	// Summary
	elapsed := int64(time.Since(start) / time.Second)
	h, mi, s := elapsed/3600, elapsed%3600/60, elapsed%60
	homeSize := duField("-sh", "/home/"+r.context)
	containers := "none"
	if f := r.work + "/docker/containers.txt"; conf.IsFile(f) {
		var parts []string
		for _, l := range text.Lines(conf.Read(f)) {
			p := strings.Split(l, ":")
			if len(p) > 1 {
				parts = append(parts, p[1])
			} else {
				parts = append(parts, p[0])
			}
		}
		containers = text.Xargs(strings.Join(parts, "\n"))
		if containers == "" {
			containers = "none"
		}
	}
	r.slog("")
	r.slog("══════════════════════════════════════════════════════════")
	r.slog("  RESTORE COMPLETE — " + r.username)
	r.slog("══════════════════════════════════════════════════════════")
	r.slog(fmt.Sprintf("  %-24s %s", "Archive:", filepath.Base(r.archive)))
	r.slog(fmt.Sprintf("  %-24s %dh %dm %ds", "Time taken:", h, mi, s))
	if r.newUsername != "" {
		r.slog(fmt.Sprintf("  %-24s %s  →  %s", "Username:", r.origUsername, r.username))
		r.slog(fmt.Sprintf("  %-24s %s  →  %s", "Context:", r.origContext, r.context))
	}
	r.slog("")
	r.slog("  Restored:")
	r.slog(fmt.Sprintf("    %-22s %s", "System user:", r.context+"  ["+r.systemUserStatus+"]"))
	r.slog(fmt.Sprintf("    %-22s %s", "Home directory:", "/home/"+r.context+"/  ("+homeSize+")"))
	r.slog(fmt.Sprintf("    %-22s %s", "Plan:", `"`+m["PLAN_NAME"]+`"  [`+r.planStatus+"]"))
	r.slog(fmt.Sprintf("    %-22s %s", "DB user ID:", r.userID))
	r.slog(fmt.Sprintf("    %-22s %d added, %d skipped", "Domains:", r.domainsAdded, r.domainsSkipped))
	r.slog(fmt.Sprintf("    %-22s %d created, %d skipped", "FTP accounts:", r.ftpCreated, r.ftpSkipped))
	r.slog(fmt.Sprintf("    %-22s %d added, %d skipped", "Email accounts:", r.emailsAdded, r.emailsSkipped))
	r.slog(fmt.Sprintf("    %-22s %s", "Containers:", containers))
	r.slog("")
	r.slog(fmt.Sprintf("  Warnings: %d", len(r.warnings)))
	if len(r.warnings) > 0 {
		for _, w := range r.warnings {
			r.slog("    [!] " + w)
		}
	} else {
		r.slog("    none")
	}
	r.slog("══════════════════════════════════════════════════════════")
	r.slog("")
	r.log(fmt.Sprintf("Elapsed time: %dh %dm %ds", h, mi, s))
	done := "User account '" + r.username + "' has been successfully restored from backup file '" + filepath.Base(r.archive) + "'"
	if r.notRunning > 0 {
		done = fmt.Sprintf("User account '%s' was restored from backup file '%s', but %d container(s) are not running, see %s", r.username, filepath.Base(r.archive), r.notRunning, r.logFile)
		r.log(fmt.Sprintf("WARNING: Import for user %s is done, but %d container(s) are not running, see the warnings above.", r.username, r.notRunning))
	} else {
		r.log("SUCCESS: Import for user " + r.username + " completed successfully.")
	}

	sh.Opencli("sentinel", "--action=user_create", "--title=User account '"+r.username+"' restored from OpenPanel backup", "--message="+done).Quiet().Background()
	return 0
}

// checkDiskExtract wants room for the fully uncompressed archive
func (r *restoreJob) checkDiskExtract() {
	r.log("Checking disk space for extraction ...")
	var size int64
	if st, err := os.Stat(r.archive); err == nil {
		size = st.Size()
	}
	compressed := size / 1024
	estimated := compressed * 3
	lines := strings.Split(sh.C("gzip", "-l", r.archive).NoErr().Str(), "\n")
	if len(lines) > 1 {
		g := text.Field(lines[1], 2)
		if n, err := strconv.ParseInt(g, 10, 64); err == nil && text.IsInt(g) && n > 0 {
			estimated = n / 1024
			// gzip stores the uncompressed size mod 2^32, so if it looks smaller than the compressed archive the field wrapped and can't be trusted
			if estimated < compressed {
				estimated = compressed * 3
			}
		}
	}
	free, ok := freeKB(r.work)
	if !ok {
		r.warn("Cannot read free space at " + r.work + " — disk space check skipped.")
		return
	}
	r.log(fmt.Sprintf("  Estimated extracted size (~%d MB)", estimated/1024))
	r.log(fmt.Sprintf("  Free at %s  (~%d MB)", r.work, free/1024))
	if free < estimated {
		r.die(fmt.Sprintf("Not enough disk space to extract archive. Estimated ~%d MB needed, ~%d MB free at %s. Aborting.", estimated/1024, free/1024, r.work))
	}
}

// sanitizeWork drops device nodes, fifos, sockets and symlinks outside homedir/ from a hand-made archive, restore copies everything else into /etc, /var or the mailserver
func (r *restoreJob) sanitizeWork() {
	removed := 0
	filepath.WalkDir(r.work, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		t := d.Type()
		inHome := strings.HasPrefix(p, r.work+"/homedir/")
		if t&(fs.ModeDevice|fs.ModeCharDevice|fs.ModeNamedPipe|fs.ModeSocket) != 0 || (t&fs.ModeSymlink != 0 && !inHome) {
			if os.Remove(p) == nil {
				removed++
			}
			return nil
		}
		// the files that go into /etc and /var are root's, not of an id from the other server
		if !inHome && p != r.work && p != r.work+"/homedir" {
			os.Lchown(p, 0, 0)
			if i, err := d.Info(); err == nil {
				os.Chmod(p, i.Mode().Perm()&^0o022)
			}
		}
		return nil
	})
	if removed > 0 {
		r.warn(fmt.Sprintf("Removed %d device node(s), fifo(s), socket(s) or symlink(s) from the archive.", removed))
	}
}

// parseManifest reads the archive's manifest literally, it can come from a reseller so it's never sourced
func (r *restoreJob) parseManifest() {
	kv := regexp.MustCompile(`^([A-Z_]+)=(.*)$`)
	q := regexp.MustCompile(`^"(.*)"$`)
	for _, l := range strings.Split(strings.TrimSuffix(conf.Read(r.work+"/manifest.env"), "\n"), "\n") {
		mm := kv.FindStringSubmatch(l)
		if mm == nil {
			continue
		}
		v := mm[2]
		if qm := q.FindStringSubmatch(v); qm != nil {
			v = qm[1]
		}
		switch mm[1] {
		case "BACKUP_FORMAT_VERSION", "USERNAME", "CONTEXT", "PLAN_NAME", "PLAN_FEATURE_SET", "SOURCE_UID", "SOURCE_GID", "SOURCE_IP", "CREATED_AT":
			r.man[mm[1]] = v
		}
	}
}

// 1) System user
func (r *restoreJob) restoreSystemUser() {
	pw := r.work + "/system/passwd.user"
	gr := r.work + "/system/group.user"
	sf := r.work + "/system/shadow.user"
	if !nonEmptyFile(pw) {
		r.warn("No system user data in backup — creating '" + r.context + "' fresh (backup was generated via OpenPanel UI).")
		if sysUID(r.context) != "" {
			r.systemUserStatus = "already existed"
		} else {
			sh.C("useradd", "-m", "-d", "/home/"+r.context, "-s", "/bin/bash", r.context).Run()
			sh.C("usermod", "-L", r.context).Run()
			r.systemUserStatus = "created fresh (UID " + statUID("/home/"+r.context) + ")"
		}
		return
	}

	r.log("Restoring system user (" + r.context + ") ...")
	if conf.IsFile(gr) {
		for _, l := range readLines(gr) {
			f := strings.SplitN(l, ":", 4)
			for len(f) < 3 {
				f = append(f, "")
			}
			group, gid := f[0], f[2]
			if group == "" {
				continue
			}
			// only the account's own group, and never with a system gid (0 would be root's group)
			if group != r.origContext || !text.IsInt(gid) || text.Atoi(gid) < 1000 {
				continue
			}
			if !sh.C("getent", "group", r.context).Quiet().OK() {
				sh.C("groupadd", "-g", gid, r.context).NoErr().Run()
			}
		}
	}

	used := map[string]bool{}
	for _, l := range conf.Lines("/etc/passwd") {
		if f := strings.Split(l, ":"); len(f) > 2 {
			used[f[2]] = true
		}
	}
	freeUID := func(u string) string {
		n := text.Atoi(u)
		for used[strconv.Itoa(n)] {
			n++
		}
		return strconv.Itoa(n)
	}

	shells := regexp.MustCompile(`^(/bin/bash|/bin/sh|/usr/bin/bash|/usr/sbin/nologin|/sbin/nologin|/bin/false)$`)
	for _, l := range readLines(pw) {
		f := strings.SplitN(l, ":", 7)
		for len(f) < 7 {
			f = append(f, "")
		}
		user, uid, comment, shell := f[0], f[2], f[4], f[6]
		if user != r.origContext {
			continue
		}
		home := "/home/" + r.context
		if sysUID(r.context) != "" {
			r.log("System user " + r.context + " already exists — skipping creation.")
			r.systemUserStatus = "already existed"
			continue
		}
		// uid/shell/comment come from the archive: no system ids, only a normal login shell, plain comment
		if !text.IsInt(uid) || text.Atoi(uid) < 1000 {
			uid = "1000"
		}
		if !shells.MatchString(shell) {
			shell = "/bin/bash"
		}
		comment = regexp.MustCompile(`[^a-zA-Z0-9 ._-]`).ReplaceAllString(comment, "")
		free := freeUID(uid)
		// only the account's own group, another account can have the archive's gid here
		group := []string{}
		if sh.C("getent", "group", r.context).Quiet().OK() {
			group = []string{"-g", r.context}
		}
		sh.C("useradd", append(group, "-u", free, "-c", comment, "-d", home, "-s", shell, r.context)...).Run()
		if free != uid {
			r.warn("UID remapped for " + r.context + ": " + uid + " → " + free)
		}
		r.systemUserStatus = "created (UID " + free + ")"
	}

	// accounts have no system login, a password hash from the archive would give whoever made it one
	if conf.IsFile(sf) {
		r.log("System password from the archive is not restored, the account stays locked like a new one.")
	}
	sh.C("usermod", "-L", r.context).NoErr().Run()
	r.srcSubUID, r.dstSubUID = r.restoreSubID("subuid")
	r.srcSubGID, r.dstSubGID = r.restoreSubID("subgid")
}

// restoreSubID reuses the source subuid/subgid range when nobody else has it, volume files are owned by ids from it
func (r *restoreJob) restoreSubID(f string) (string, string) {
	line := text.FirstLine(conf.Read(r.work + "/system/" + f + ".user"))
	if line == "" {
		return "", ""
	}
	p := strings.SplitN(line, ":", 3)
	for len(p) < 3 {
		p = append(p, "")
	}
	start, count := p[1], p[2]
	src := start + ":" + count
	etc := "/etc/" + f
	// a range over real ids (0 is root) would let the account's containers run as those users on the host
	if !restoreSubIDOK(start, count) {
		r.warn(f + " range " + start + ":" + count + " from the archive is not allowed, file owners in the home directory will be remapped.")
		start, count = "", ""
	}
	if start != "" && !hasLine(etc, r.context+":"+start+":"+count) {
		s, c := text.Atoi(start), text.Atoi(count)
		end := s + c - 1
		overlap := false
		for _, l := range conf.Lines(etc) {
			q := strings.Split(l, ":")
			for len(q) < 3 {
				q = append(q, "")
			}
			if q[0] != r.context && text.Atoi(q[1]) <= end && text.Atoi(q[1])+text.Atoi(q[2])-1 >= s {
				overlap = true
			}
		}
		if !overlap && r.systemUserStatus != "already existed" {
			var keep []string
			for _, l := range conf.Lines(etc) {
				if !strings.HasPrefix(l, r.context+":") {
					keep = append(keep, l)
				}
			}
			conf.WriteFileKeep(etc, linesText(keep), false)
			appendFile(etc, r.context+":"+start+":"+count+"\n")
		} else {
			r.warn(f + " range " + start + ":" + count + " is not free here, file owners in the home directory will be remapped.")
		}
	}
	dst := ""
	for _, l := range conf.Lines(etc) {
		q := strings.Split(l, ":")
		if q[0] == r.context {
			for len(q) < 3 {
				q = append(q, "")
			}
			dst = q[1] + ":" + q[2]
			break
		}
	}
	return src, dst
}

// restoreSubIDOK wants a range that starts above every real uid/gid and has a sane size, like useradd hands out
func restoreSubIDOK(start, count string) bool {
	if !text.IsInt(start) || !text.IsInt(count) {
		return false
	}
	s, err1 := strconv.ParseInt(start, 10, 64)
	c, err2 := strconv.ParseInt(count, 10, 64)
	if err1 != nil || err2 != nil || s < 100000 || c < 1 || c > 1<<20 || s+c > 1<<32-2 {
		return false
	}
	for _, file := range []string{"/etc/passwd", "/etc/group"} {
		for _, l := range conf.Lines(file) {
			q := strings.Split(l, ":")
			if len(q) > 2 && text.IsInt(q[2]) {
				if id, _ := strconv.ParseInt(q[2], 10, 64); id >= s && id < s+c {
					return false
				}
			}
		}
	}
	return true
}

func hasLine(path, line string) bool {
	for _, l := range conf.Lines(path) {
		if l == line {
			return true
		}
	}
	return false
}

// remapIDs maps owners from the source uid/gid and subuid/subgid ranges to the ones on this server
func (r *restoreJob) remapIDs(path string) {
	if !conf.Exists(path) {
		return
	}
	newUID, newGID := sysUID(r.context), sysGID(r.context)
	if newUID == "" {
		return
	}
	srcUID := r.man["SOURCE_UID"]
	srcGID := r.man["SOURCE_GID"]
	if srcGID == "" {
		srcGID = srcUID
	}
	r.log("Remapping file owners in " + path + " ...")
	pair := func(s string) (int, int) {
		if s == "" {
			s = "0:0"
		}
		a, b, _ := strings.Cut(s, ":")
		return text.Atoi(a), text.Atoi(b)
	}
	su, sc := pair(r.srcSubUID)
	du, _ := pair(r.dstSubUID)
	sg, gc := pair(r.srcSubGID)
	dg, _ := pair(r.dstSubGID)
	SU, SG, NU, NG := text.Atoi(srcUID), text.Atoi(srcGID), text.Atoi(newUID), text.Atoi(newGID)
	mu := func(u int) int {
		if u == SU {
			return NU
		}
		if sc != 0 && du != 0 && u >= su && u < su+sc {
			return u - su + du
		}
		// root or any id this account doesn't own, the file becomes the account's
		return NU
	}
	mg := func(g int) int {
		if g == SG {
			return NG
		}
		if gc != 0 && dg != 0 && g >= sg && g < sg+gc {
			return g - sg + dg
		}
		return NG
	}
	filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		st, err := os.Lstat(p)
		if err != nil {
			return nil
		}
		s := st.Sys().(*syscall.Stat_t)
		u, g := mu(int(s.Uid)), mg(int(s.Gid))
		// setuid files from an archive have no business on this server, setgid stays on folders for html_data
		if st.Mode().IsRegular() && st.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
			os.Chmod(p, st.Mode()&(fs.ModePerm|fs.ModeSticky))
		}
		if u != int(s.Uid) || g != int(s.Gid) {
			if st.Mode()&fs.ModeSymlink != 0 {
				os.Lchown(p, u, g)
			} else {
				os.Chown(p, u, g)
				if st.IsDir() && st.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
					os.Chmod(p, st.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky))
				}
			}
		}
		return nil
	})
}

// 2) Home directory
func (r *restoreJob) restoreHome() {
	if !conf.IsDir(r.work + "/homedir") {
		r.warn("No homedir/ in archive — skipping file restore.")
		return
	}
	r.log("Checking disk space for home directory restore ...")
	used, err := strconv.ParseInt(duField("-sk", r.work+"/homedir"), 10, 64)
	os.MkdirAll("/home", 0o755)
	if err == nil && used > 0 {
		if free, ok := freeKB("/home"); ok {
			r.log(fmt.Sprintf("  Home directory size (~%d MB)", used/1024))
			r.log(fmt.Sprintf("  Free at /home  (~%d MB)", free/1024))
			if free < used {
				r.die(fmt.Sprintf("Not enough disk space at /home. Needed ~%d MB, free ~%d MB. Aborting to avoid a partial restore.", used/1024, free/1024))
			}
		} else {
			r.warn("Cannot read free space at /home — disk space check skipped.")
		}
	} else {
		r.warn("Cannot determine home directory size — disk space check skipped.")
	}

	compose := podman.ComposeFile(r.context)
	if r.systemUserStatus == "already existed" && conf.IsFile(compose) {
		r.log("Stopping existing containers for " + r.context + " ...")
		podman.ComposeUser(r.context, "-f", compose, "down").Quiet().Run()
		sh.C("systemctl", "--user", "-M", r.context+"@", "stop", "podman.socket", "podman.service").Quiet().Run()
	}

	r.log("Restoring /home/" + r.context + " ...")
	lf, _ := os.OpenFile(r.logFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	a := exec.Command("tar", "-C", r.work, "--numeric-owner", "--acls", "--xattrs", "--transform", "s,^homedir,"+r.context+",", "-cf", "-", "homedir")
	a.Stderr = os.Stderr
	b := exec.Command("tar", "-C", "/home", "--numeric-owner", "--acls", "--xattrs", "--xattrs-exclude=security.*", "--xattrs-exclude=trusted.*", "-xf", "-")
	b.Stderr = lf
	ra, rb := pipe2(a, b)
	lf.Close()
	if ra != 0 || rb != 0 {
		r.die("Failed to restore home directory.")
	}
	home := "/home/" + r.context
	// an uploaded archive could carry a setuid binary owned by root or another system user, never keep those
	if hs, err := os.Stat(home); err == nil {
		dev := hs.Sys().(*syscall.Stat_t).Dev
		filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			st, err := os.Lstat(p)
			if err != nil {
				return nil
			}
			s := st.Sys().(*syscall.Stat_t)
			if s.Dev != dev {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if st.Mode()&fs.ModeSymlink == 0 && st.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 && (s.Uid < 1000 || s.Gid < 1000) {
				os.Chmod(p, st.Mode()&(fs.ModePerm|fs.ModeSticky))
			}
			return nil
		})
	}

	if r.origContext != r.context {
		if err := renameRestoredHome(home, r.origContext, r.context); err != nil {
			r.warn("Could not change all files of '" + r.origContext + "' to the new username, its containers may not start: " + err.Error())
		}
	}
	cleanRestoredHome(home, r.context)
	r.remapIDs(home)
	tenantfs.LockDockerData(r.context)
	tenantfs.LockSockets(r.context)
}

// keepPorts saves the ports an overwritten account has here, its domains that stay already use them in Caddy
func (r *restoreJob) keepPorts() {
	prev := "/run/openpanel_ports_" + r.context
	os.Remove(prev)
	if env := "/home/" + r.context + "/.env"; restoreRegular(env) {
		os.WriteFile(prev, []byte(conf.Read(env)), 0o600)
	}
}

// freePorts runs before the domains are added, domains-add writes the ports from .env in their Caddy files
func (r *restoreJob) freePorts() {
	if !restoreRegular("/home/" + r.context + "/.env") {
		return
	}
	out, err := sh.C("bash", "-s").Stdin("CONTEXT=" + bashQuote(r.context) + "\n" + trPorts).Out()
	if err != nil {
		r.warn("Could not check if the ports of the account are free, its containers may not start.")
	}
	for _, l := range text.Lines(out) {
		if f := strings.Fields(l); len(f) == 2 {
			r.log("Port " + f[0] + " from the archive is changed to " + f[1] + ".")
		}
	}
}

// 3) Panel DB: the archive's rows are parsed as values and written again, its SQL never runs as written
func (r *restoreJob) restoreDatabase() {
	r.log("Restoring panel DB rows ...")
	userSQL := r.work + "/db/user.sql"
	planSQL := r.work + "/db/plan.sql"

	plan := r.archivePlan()
	planName := ""
	if plan != nil {
		planName = plan.name
	}
	r.man["PLAN_NAME"] = planName
	planID := ""
	if planName != "" {
		planID = restoreQ("SELECT id FROM plans WHERE name='" + db.Escape(planName) + "' LIMIT 1;")
	}
	if planID != "" {
		r.log("Plan '" + planName + "' exists (ID: " + planID + ") — reusing.")
		r.planStatus = "reused (ID " + planID + ")"
	} else if plan != nil && r.resellerName == "" {
		allowed := tableCols("plans")
		delete(allowed, "id")
		mysqlRun("USE `" + db.Database + "`;\n" + buildInsert("plans", plan.cols, nullWords(plan.row), allowed, nil) + "\n")
		planID = restoreQ("SELECT id FROM plans WHERE name='" + db.Escape(planName) + "' LIMIT 1;")
		r.log("Plan '" + planName + "' imported (ID: " + planID + ").")
		r.planStatus = "imported (ID " + planID + ")"
	} else if conf.IsFile(planSQL) {
		r.warn("plan.sql in the archive could not be read, the account gets no plan.")
	}

	if conf.IsFile(userSQL) {
		ins, err := parseInserts(conf.Read(userSQL))
		if err != nil || len(ins) == 0 || !strings.EqualFold(ins[0].table, "users") || len(ins[0].rows) == 0 {
			r.die("user.sql in the archive is not a plain INSERT INTO users, refusing to import it.")
		}
		pid := sqlVal{null: true}
		if planID != "" {
			pid = sqlVal{num: true, s: planID}
		}
		allowed := tableCols("users")
		delete(allowed, "id")
		// one row, and its name, context and plan always come from this restore, not from the archive
		set := map[string]sqlVal{"username": {s: r.username}, "server": {s: r.context}, "plan_id": pid}
		if planName != "" {
			set["plan"] = sqlVal{s: planName}
		}
		q := buildInsert("users", ins[0].cols, nullWords(ins[0].rows[0]), allowed, set)

		if text.Atoi(r.usernameExists) > 0 && r.force {
			if old := restoreQ("SELECT id FROM users WHERE username='" + db.Escape(r.username) + "';"); text.IsInt(old) {
				restoreQ("DELETE FROM sites WHERE domain_id IN (SELECT domain_id FROM domains WHERE user_id=" + old + ");")
				restoreQ("DELETE FROM domains WHERE user_id=" + old + ";")
				db.Cmd("DELETE FROM mcp_tokens WHERE user_id="+old+";", "-N", "-s").NoErr().Run()
				db.Cmd("DELETE FROM user_passkeys WHERE user_id="+old+";", "-N", "-s").NoErr().Run()
				restoreQ("DELETE FROM users WHERE id=" + old + ";")
			}
		}
		mysqlRun("USE `" + db.Database + "`;\n" + q + "\n")
	}

	r.userID = restoreQ("SELECT id FROM users WHERE username='" + db.Escape(r.username) + "';")
	if !text.IsInt(r.userID) {
		r.die("Failed to import user row for '" + r.username + "'.")
	}
	r.log("User row ready (ID: " + r.userID + ").")

	// the backup's owner is from the old server, a reseller restore always belongs to the reseller
	if r.resellerName != "" {
		restoreQ("UPDATE users SET owner='" + db.Escape(r.resellerName) + "' WHERE id=" + r.userID + ";")
		n := restoreQ("SELECT COUNT(*) FROM users WHERE owner='" + db.Escape(r.resellerName) + "';")
		if n == "" {
			n = "0"
		}
		jqSetNumber(r.resellerFile, "current_accounts", n)
		r.log("Owner set to reseller '" + r.resellerName + "'.")
	}

	// the archive's .env has the branding of whoever owned the account on the old server
	if !reseller.SyncAccount(r.username) {
		r.warn("Could not set the owner's branding in the account's .env.")
	}

	// mcp tokens / passkeys: the table definitions in the archive are ignored, rows only go into tables this server has
	for _, t := range []string{"mcp_tokens", "user_passkeys"} {
		rows := r.work + "/db/" + t + ".rows.sql"
		if !nonEmptyFile(rows) {
			continue
		}
		allowed := tableCols(t)
		if len(allowed) == 0 {
			r.warn("Table " + t + " doesn't exist here, its rows from the archive are skipped.")
			continue
		}
		delete(allowed, "id")
		ins, err := parseInserts(conf.Read(rows))
		if err != nil {
			r.warn(t + ".rows.sql in the archive is not plain INSERT rows, skipped.")
			continue
		}
		var sql strings.Builder
		n := 0
		for _, in := range ins {
			if !strings.EqualFold(in.table, t) {
				continue
			}
			for _, row := range in.rows {
				q := buildInsert(t, in.cols, row, allowed, map[string]sqlVal{"user_id": {num: true, s: r.userID}})
				sql.WriteString(strings.Replace(q, "INSERT INTO", "INSERT IGNORE INTO", 1) + "\n")
				n++
			}
		}
		if n > 0 {
			mysqlRun("USE `" + db.Database + "`;\n" + sql.String())
			r.log(fmt.Sprintf("Restored %d row(s) into %s.", n, t))
		}
	}
}

// tableCols lists a panel table's columns in lower case, empty when it doesn't exist
func tableCols(t string) map[string]bool {
	out := map[string]bool{}
	for _, c := range strings.Split(restoreQ("SELECT LOWER(column_name) FROM information_schema.columns WHERE table_schema='"+db.Escape(db.Database)+"' AND table_name='"+db.Escape(t)+"';"), "\n") {
		if c = strings.TrimSpace(c); sqlIdentRe.MatchString(c) {
			out[c] = true
		}
	}
	return out
}

type archivePlan struct {
	name string
	cols []string
	row  []sqlVal
}

// archivePlan is the first row of plan.sql, nil when the file is missing or isn't a plain INSERT INTO plans
func (r *restoreJob) archivePlan() *archivePlan {
	f := r.work + "/db/plan.sql"
	if !conf.IsFile(f) {
		return nil
	}
	ins, err := parseInserts(conf.Read(f))
	if err != nil || len(ins) == 0 || !strings.EqualFold(ins[0].table, "plans") || len(ins[0].rows) == 0 {
		return nil
	}
	p := &archivePlan{cols: ins[0].cols, row: ins[0].rows[0]}
	for i, c := range p.cols {
		if strings.EqualFold(c, "name") && !p.row[i].null {
			p.name = p.row[i].s
		}
	}
	if p.name == "" {
		return nil
	}
	return p
}

// readLinesAll counts the last line even without a newline
func readLinesAll(path string) []string {
	return conf.Lines(path)
}

var featureTxtRe = rx.New(`^[A-Za-z0-9_.-]+\.txt$`)

// 4) Feature set + core config
func (r *restoreJob) restoreStaticConfig() {
	fdir := "/etc/openpanel/openpanel/features"
	// a feature set is for all accounts on the plan, only an administrator can bring one
	if fs, _ := filepath.Glob(r.work + "/features/*.txt"); len(fs) > 0 && r.resellerName == "" {
		os.MkdirAll(fdir, 0o755)
		for _, f := range fs {
			bn := filepath.Base(f)
			if !restoreRegular(f) || !featureTxtRe.MatchString(bn) {
				continue
			}
			if conf.IsFile(fdir + "/" + bn) {
				r.log("Feature set " + bn + " present — keeping.")
			} else {
				cpA(f, fdir+"/")
				r.log("Feature set " + bn + " installed.")
			}
		}
	}
	if conf.IsDir(r.work+"/core") && dirHasEntries(r.work+"/core") {
		// the admin's autologin token and custom message are set on this server, never taken from an archive
		for _, n := range []string{"logintoken.txt", "custom_message.html"} {
			os.RemoveAll(r.work + "/core/" + n)
		}
		if f := r.work + "/core/ip.json"; conf.Exists(f) && !r.dedicatedIPOK(f) {
			os.Remove(f)
			r.warn("The dedicated IP address from the archive is not free on this server, the account uses the shared one.")
		}
		os.MkdirAll(conf.UsersDir+"/"+r.username, 0o755)
		cpAContents(r.work+"/core", conf.UsersDir+"/"+r.username)
		r.log("Core config restored.")
	}
}

// 5) Domains, skipped if already owned
func (r *restoreJob) restoreDomains() {
	list := r.work + "/db/domains.list"
	if !conf.IsFile(list) {
		r.log("No domains in archive.")
		return
	}
	r.log("Restoring domains ...")
	for _, d := range []string{"/etc/openpanel/caddy/domains/", "/var/log/caddy/domlogs/", "/var/log/caddy/coraza_waf/", "/etc/bind/zones/", "/etc/openpanel/caddy/ssl/acme-v02.api.letsencrypt.org-directory/", "/etc/openpanel/caddy/ssl/custom/", "/var/log/caddy/stats/"} {
		os.MkdirAll(d, 0o755)
	}

	if err := domainsadd.ForgetOnions(r.context); err != nil {
		r.warn("The Tor configuration of the account could not be read: " + err.Error())
	}

	w := r.work
	srcIP := r.man["SOURCE_IP"]
	for _, l := range readLines(list) {
		f := strings.FieldsFunc(l, func(c rune) bool { return c == ' ' || c == '\t' })
		if len(f) == 0 {
			continue
		}
		domain := f[0]
		docroot, php := "", ""
		if len(f) > 1 {
			docroot = f[1]
		}
		if len(f) > 2 {
			php = strings.Join(f[2:], " ")
		}
		owner := whoOwns(sh.Opencli("domains-whoowns", domain).NoErr().Str(), domain)
		if owner != "" {
			r.warn("Domain '" + domain + "' exists (owner: " + owner + ") — skipped.")
			r.domainsSkipped++
			continue
		}
		lf, _ := os.OpenFile(r.logFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
		// domains-add writes the Caddy file itself, the archive's copy could carry any directive
		err := sh.Opencli("domains-add", domain, r.username, "--docroot", docroot, "--php_version", php, "--skip_vhost", "--skip_containers", "--skip_dns", "--skip-sentinel", "--keep-permissions", "--with-www").Stdout(lf).Stderr(lf).Run()
		lf.Close()
		if err != nil {
			r.warn("opencli domains-add failed for '" + domain + "' — skipping assets.")
			r.domainsSkipped++
			continue
		}
		r.domainsAdded++
		if r.domains == nil {
			r.domains = map[string]bool{}
		}
		r.domains[domain] = true

		if s := w + "/caddy/domlogs/" + domain + ".log"; restoreRegular(s) {
			os.MkdirAll("/var/log/caddy/domlogs/"+domain, 0o755)
			cpA(s, "/var/log/caddy/domlogs/"+domain+"/access.log")
		}
		if s := w + "/caddy/waf/" + domain + ".log"; restoreRegular(s) {
			cpA(s, "/var/log/caddy/coraza_waf/")
		}
		if s := w + "/caddy/ssl/acme/" + domain; conf.IsDir(s) {
			restoreCopyFiles(s, "/etc/openpanel/caddy/ssl/acme-v02.api.letsencrypt.org-directory/"+domain, 0o600)
		}
		if s := w + "/caddy/ssl/custom/" + domain; conf.IsDir(s) && strings.Contains(conf.Read(w+"/caddy/domains/"+domain+".conf"), "/custom/"+domain+"/fullchain.pem") {
			dst := "/etc/openpanel/caddy/ssl/custom/" + domain
			if restoreRegular(s+"/fullchain.pem") && restoreRegular(s+"/key.pem") {
				os.MkdirAll(dst, 0o755)
				restoreCopyFile(s+"/fullchain.pem", dst+"/fullchain.pem", 0o644)
				restoreCopyFile(s+"/key.pem", dst+"/key.pem", 0o600)
				if sh.Opencli("domains-ssl", domain, "custom-restored").Quiet().Run() != nil {
					os.Remove(dst + "/fullchain.pem")
					os.Remove(dst + "/key.pem")
					r.warn("Custom SSL of '" + domain + "' from the archive is not a valid certificate and key pair, the domain uses AutoSSL.")
				}
			}
		}
		r.restoreWAF(domain)
		if s := w + "/caddy/suspended/" + domain + ".conf"; restoreRegular(s) {
			sh.Opencli("domains-suspend", domain).Quiet().Run()
		}
		if s := w + "/bind/zones/" + domain + ".zone"; restoreRegular(s) {
			zone := "/etc/bind/zones/" + domain + ".zone"
			// $INCLUDE would make bind read and serve any file on the server
			var keep []string
			for _, l := range readLinesAll(s) {
				t := strings.ToUpper(strings.TrimSpace(l))
				if strings.HasPrefix(t, "$INCLUDE") || strings.HasPrefix(t, "$GENERATE") {
					r.warn("Dropped '" + strings.TrimSpace(l) + "' from the zone of " + domain + ".")
					continue
				}
				keep = append(keep, l)
			}
			os.Remove(zone)
			os.WriteFile(zone, []byte(linesText(keep)), 0o644)
			if srcIP != "" && r.newIP != "" && srcIP != r.newIP {
				sedFile(zone, subRe(regexp.MustCompile(regexp.QuoteMeta(srcIP)), r.newIP, true))
			}
			named := "/etc/bind/named.conf.local"
			unlock := conf.Lock(named)
			if !strings.Contains(conf.Read(named), `"`+domain+`"`) {
				appendFile(named, `zone "`+domain+`" IN { type master; file "/etc/bind/zones/`+domain+`.zone"; };`+"\n")
			}
			unlock()
		}
		r.log("Domain restored: " + domain)
	}

	// blocked IPs are rebuilt from the addresses alone, the archive's file is imported into every Caddy site of the account
	if f := r.work + "/caddy/blocked.ips"; restoreRegular(f) && len(r.domains) > 0 {
		var ips []string
		for _, m := range regexp.MustCompile(`(?:remote|client)_ip\s+([0-9A-Fa-f./:]+)`).FindAllStringSubmatch(conf.Read(f), -1) {
			ips = append(ips, m[1])
		}
		if len(ips) > 0 {
			sh.Opencli("user-block_ip", r.username, "--list="+strings.Join(ips, " ")).Quiet().Run()
			r.log("Blocked IPs restored.")
		}
	}

	podman.EnsureRunning("openpanel_dns", "/root", "bind9", 30)
	sh.C("podman", "exec", "openpanel_dns", "rndc", "reconfig").Quiet().Run()

	// Sites table
	sites := w + "/db/sites.sql"
	if !conf.IsFile(sites) {
		return
	}
	rows, err := parseTuples(conf.Read(sites))
	if err != nil {
		r.warn("sites.sql in the archive is not plain rows, sites are skipped.")
		return
	}
	for _, f := range rows {
		if len(f) < 10 {
			continue
		}
		col := func(i int) sqlVal { return f[i] }
		domainURL := col(9).s
		did, _ := db.Cmd("SELECT domain_id FROM domains WHERE domain_url='"+db.Escape(domainURL)+"' AND user_id="+r.userID+";", "-N", "-s").NoErr().Out()
		if !text.IsInt(did) {
			r.log("WARNING: Site '" + col(0).s + "' — could not resolve destination domain_id, skipped.")
			continue
		}
		v := func(x sqlVal) string {
			if x.null || x.s == "" || x.s == "NULL" {
				return "NULL"
			}
			return sqlQuote(x.s)
		}
		if n := col(0).s; !restoreSiteOK(n, domainURL, col(7), col(8), col(5)) {
			r.warn("Site '" + n + "' from the archive is not valid for this account, skipped.")
			continue
		}
		ports := "NULL"
		if p := col(6); !p.null && text.IsInt(p.s) {
			ports = p.s
		}
		restoreQ("INSERT INTO sites (site_name,domain_id,admin_email,version,type,ports,path,container) VALUES (" + sqlQuote(col(0).s) + "," + did + "," + v(col(2)) + "," + v(col(3)) + "," + v(col(5)) + "," + ports + "," + v(col(7)) + "," + v(col(8)) + ");")
	}
}

var (
	restoreFTPLocalRe  = rx.New(`^[a-z0-9._-]+$`)
	restoreFTPDirRe    = rx.New(`^/var/www/html/[A-Za-z0-9._/-]*$`)
	restoreMailLocalRe = rx.New(`^[A-Za-z0-9._%+-]*$`)
	restoreMailRegexRe = rx.New(`^\^?[A-Za-z0-9._%+*\\-]*$`)
	restoreDKIMSelRe   = rx.New(`^[A-Za-z0-9_-]+$`)
	// ftp-add makes the salt with base64, so it can have a +
	restoreFTPHashRe = rx.New(`^\$[0-9a-z]+\$[A-Za-z0-9./$=+]+$`)
)

// mailKeyOK is an address (or @domain) on one of the domains this restore added
func (r *restoreJob) mailKeyOK(k string) bool {
	at := strings.LastIndex(k, "@")
	if at < 0 || !r.domains[k[at+1:]] {
		return false
	}
	return restoreMailLocalRe.MatchString(k[:at])
}

// mailLineOK checks the key of a mailserver config line: an address, or for postfix-regex.cf a /regex/ that can only match the account's own domain
func (r *restoreJob) mailLineOK(l string) bool {
	key := strings.FieldsFunc(l, func(c rune) bool { return c == ' ' || c == '\t' || c == '|' })
	if len(key) == 0 || strings.ContainsAny(l, "\r") {
		return false
	}
	k := key[0]
	if strings.HasPrefix(k, "/") {
		for d := range r.domains {
			if k == "/*@"+d+"/" { // default address
				return true
			}
			tail := "@" + strings.ReplaceAll(d, ".", `\.`) + "/"
			if strings.HasSuffix(k, tail) && restoreMailRegexRe.MatchString(strings.TrimSuffix(strings.TrimPrefix(k, "/"), tail)) {
				return true
			}
		}
		return false
	}
	k, _, _ = strings.Cut(k, ":")
	return r.mailKeyOK(k)
}

// dkimLineOK keeps KeyTable, SigningTable and TrustedHosts lines that only name a restored domain and its own key folder
func (r *restoreJob) dkimLineOK(table, l string) bool {
	f := strings.Fields(l)
	if len(f) == 0 {
		return false
	}
	for d := range r.domains {
		switch table {
		case "TrustedHosts":
			if len(f) == 1 && (f[0] == d || f[0] == "*."+d) {
				return true
			}
		case "SigningTable":
			if len(f) == 2 && (f[0] == "*@"+d || f[0] == d) && restoreDKIMSelRe.MatchString(strings.TrimSuffix(f[1], "._domainkey."+d)) && strings.HasSuffix(f[1], "._domainkey."+d) {
				return true
			}
		case "KeyTable":
			if len(f) != 2 || !strings.HasSuffix(f[0], "._domainkey."+d) {
				continue
			}
			sel := strings.TrimSuffix(f[0], "._domainkey."+d)
			p := strings.SplitN(f[1], ":", 3)
			if restoreDKIMSelRe.MatchString(sel) && len(p) == 3 && p[0] == d && p[1] == sel && strings.HasPrefix(p[2], "/etc/opendkim/keys/"+d+"/") && !strings.Contains(p[2], "..") {
				return true
			}
		}
	}
	return false
}

// restoreRegular is a regular file in the extracted archive, links and specials don't count
func restoreRegular(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode().IsRegular()
}

// restoreCopyFile writes src as a new file at dst with mode, whatever sat at dst is replaced, not written through
func restoreCopyFile(src, dst string, mode fs.FileMode) error {
	if !restoreRegular(src) {
		return errors.New("not a regular file")
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	os.Remove(dst)
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// restoreCopyFiles copies only the regular files of src into dst, no subfolders
func restoreCopyFiles(src, dst string, mode fs.FileMode) {
	ents, err := os.ReadDir(src)
	if err != nil {
		return
	}
	os.MkdirAll(dst, 0o700)
	for _, e := range ents {
		if e.Type().IsRegular() {
			restoreCopyFile(src+"/"+e.Name(), dst+"/"+e.Name(), mode)
		}
	}
}

// whoOwns is the owner in domains-whoowns output
func whoOwns(out, domain string) string {
	re, err := regexp.Compile("Owner of '" + domain + "': ")
	if err != nil {
		re = regexp.MustCompile(regexp.QuoteMeta("Owner of '" + domain + "': "))
	}
	var res []string
	for _, l := range text.Lines(out) {
		p := re.Split(l, 3)
		if len(p) > 1 {
			res = append(res, p[1])
		} else {
			res = append(res, "")
		}
	}
	return strings.TrimRight(strings.Join(res, "\n"), "\n")
}

// 6) FTP
func (r *restoreJob) restoreFTP() {
	ldir := "/etc/openpanel/ftp/users/" + r.context
	if !conf.IsDir(r.work+"/ftp") || !dirHasEntries(r.work+"/ftp") {
		r.log("No FTP in archive.")
		return
	}
	r.log("Restoring FTP accounts ...")
	src := r.work + "/ftp/users.list"
	if !restoreRegular(src) {
		r.log("No users.list — skipping container step.")
		return
	}
	if !podman.IsRunning("openadmin_ftp") {
		podman.EnsureRunning("openadmin_ftp", "/root", "openadmin_ftp", 30)
		time.Sleep(2 * time.Second)
	}
	gid := statUID("/home/" + r.context)
	if !text.IsInt(gid) {
		r.warn("Cannot get GID for " + r.context + " — FTP container step skipped.")
		return
	}
	if !sh.C("podman", "exec", "openadmin_ftp", "getent", "group", gid).Quiet().OK() {
		sh.C("podman", "exec", "openadmin_ftp", "addgroup", "-g", gid, r.context).NoErr().Run()
	}
	os.MkdirAll(ldir, 0o755)
	htmlRoot := tenantfs.Volume(r.context, "html_data")
	var kept []string

	for _, l := range readLines(src) {
		f := strings.SplitN(l, "|", 6)
		for len(f) < 6 {
			f = append(f, "")
		}
		// a backup of a suspended account has its logins locked, unsuspend opens them
		fu, hp, dir := f[0], ftplock.Hash(f[1], false), f[2]
		if fu == "" {
			continue
		}
		// same rules as ftp-add, and only for domains this restore added
		at := strings.LastIndex(fu, "@")
		if at < 1 || !restoreFTPLocalRe.MatchString(fu[:at]) || !r.domains[fu[at+1:]] || !restoreFTPDirRe.MatchString(dir) ||
			strings.Contains(dir, "..") || strings.Contains(dir, "//") || !restoreFTPHashRe.MatchString(hp) {
			r.warn("FTP account '" + fu + "' from the archive is not valid for this account, skipped.")
			r.ftpSkipped++
			continue
		}
		if sh.C("podman", "exec", "openadmin_ftp", "id", fu).Quiet().OK() {
			r.log("[skip] FTP user '" + fu + "' exists.")
			r.ftpSkipped++
			continue
		}
		nd := htmlRoot + "/" + strings.TrimPrefix(dir, "/var/www/html/")
		nd = strings.TrimSuffix(nd, "/")
		// a folder that came back from the archive keeps its modes, only a missing one gets the FTP defaults
		if _, err := os.Lstat(nd); os.IsNotExist(err) {
			if tenantfs.Mkdir(htmlRoot, nd) != nil {
				r.warn("FTP folder " + dir + " is not a real folder inside /var/www/html/, '" + fu + "' skipped.")
				r.ftpSkipped++
				continue
			}
			tenantfs.ChownR(htmlRoot, nd, gid+":"+gid)
			tenantfs.ChmodR(htmlRoot, nd, "2775")
		} else if _, err := tenantfs.Resolve(htmlRoot, nd); err != nil {
			r.warn("FTP folder " + dir + " is not a real folder inside /var/www/html/, '" + fu + "' skipped.")
			r.ftpSkipped++
			continue
		}
		sh.C("podman", "exec", "openadmin_ftp", "useradd", "-d", nd, "-s", "/sbin/nologin", "-g", r.context, "-M", fu, "--badname").NoErr().Run()
		if !ftplock.Locked(f[1]) || strings.HasPrefix(r.username, "SUSPENDED_") {
			hp = f[1]
		}
		sh.C("podman", "exec", "openadmin_ftp", "usermod", "-p", hp, fu).Run()
		kept = append(kept, restoreFTPLine(fu, hp, dir, gid, f[5]))
		r.log("FTP user restored: " + fu)
		r.ftpCreated++
	}
	if len(kept) > 0 {
		appendFile(ldir+"/users.list", linesText(kept))
		sh.Opencli("ftp-users").Quiet().Run()
	}

	r.log("Setting +rx permissions for FTP paths")
	tenantfs.HomeForFTP(r.context)
}

// 7) Email, existing mailboxes are skipped
// stopSuspendedApps runs after the containers are back, the websites are suspended already
func (r *restoreJob) stopSuspendedApps() {
	files, _ := filepath.Glob(r.work + "/caddy/suspended/*.conf")
	for _, f := range files {
		domain := strings.TrimSuffix(filepath.Base(f), ".conf")
		if !r.domains[domain] {
			continue
		}
		// not running in the archive, but it was only off with the website
		if old := domainlock.Read(strings.TrimSuffix(f, ".conf") + ".json"); len(old.Stopped) > 0 {
			st := domainlock.Load(domain)
			st.Stopped, st.Context = old.Stopped, r.context
			domainlock.Save(domain, st)
		}
		sh.Opencli("domains-suspend", domain).Quiet().Run()
	}
}

// suspendServices needs the restored FTP accounts and mailboxes
func (r *restoreJob) suspendServices() {
	files, _ := filepath.Glob(r.work + "/caddy/suspended/*.json")
	for _, f := range files {
		domain := strings.TrimSuffix(filepath.Base(f), ".json")
		if st := domainlock.Read(f); restoreRegular(f) && len(st.Services) > 0 && r.mailKeyOK("x@"+domain) {
			if sh.Opencli("domains-suspend", domain, "--only="+strings.Join(st.Services, ","), "--by="+st.By, "--comment="+st.Comment).Quiet().Run() != nil {
				r.warn("Email or FTP of '" + domain + "' was suspended in the archive and could not be suspended here.")
			}
		}
	}
}

func (r *restoreJob) restoreEmail() {
	ed := r.work + "/emails"
	dms := "/usr/local/mail/openmail/docker-data/dms/config"
	postfwdDst := "/usr/local/mail/openmail/postfwd/postfwd.cf"

	// DKIM keys, only for domains this restore added, and only table lines that are about those domains and their own key
	if conf.IsDir(ed+"/dkim") && dirHasEntries(ed+"/dkim") {
		os.MkdirAll(dms+"/opendkim/keys", 0o755)
		for d := range r.domains {
			src, dst := ed+"/dkim/"+d, dms+"/opendkim/keys/"+d
			if conf.IsDir(src) {
				if _, err := os.Lstat(dst); os.IsNotExist(err) {
					restoreCopyFiles(src, dst, 0o600)
				}
			}
		}
		for _, t := range []string{"KeyTable", "SigningTable", "TrustedHosts"} {
			if !nonEmptyFile(ed + "/dkim_" + t) {
				continue
			}
			dst := dms + "/opendkim/" + t
			appendFile(dst, "")
			for _, l := range readLines(ed + "/dkim_" + t) {
				if r.dkimLineOK(t, l) && !hasLine(dst, l) {
					appendFile(dst, l+"\n")
				}
			}
		}
		r.log("DKIM keys restored.")
	}

	asrc := ed + "/postfix-accounts.cf"
	if !nonEmptyFile(asrc) {
		r.log("No postfix-accounts.cf in archive — skipping email merge.")
		return
	}
	if !podman.IsRunning(restoreMailContainer) {
		// a container wedged in a transitional state won't clear with a plain compose-up, force it out first
		if podman.State(restoreMailContainer) != "" {
			sh.Quiet("podman", "kill", restoreMailContainer)
			sh.Quiet("podman", "rm", "-f", restoreMailContainer)
			sh.Quiet("podman", "rm", "-f", "--storage", restoreMailContainer)
		}
		if conf.IsFile("/usr/local/mail/openmail/compose.yml") {
			sh.C("podman-compose", "up", "-d", "mailserver", wm.Service()).Dir("/usr/local/mail/openmail").Timeout(30 * time.Second).Quiet().Run()
		}
		time.Sleep(2 * time.Second)
	}
	mnt := sh.C("podman", "inspect", restoreMailContainer, "--format", `{{ range .Mounts }}{{ if eq .Destination "/tmp/docker-mailserver" }}{{ .Source }}{{ end }}{{ end }}`).NoErr().Str()

	// merge a simple line-based config file, skipping lines whose key (up to first |/space) already exists
	mergeCF := func(src, dst, label string, val *rx.Regexp) {
		if !nonEmptyFile(src) {
			return
		}
		defer conf.Lock(dst)()
		appendFile(dst, "")
		have := mailKeys(readLines(dst))
		added, skipped := 0, 0
		for _, l := range readLines(src) {
			if l == "" {
				continue
			}
			key := mailKey(l)
			if !r.mailLineOK(l) || !val.MatchString(l) {
				skipped++
				continue
			}
			if have[key] {
				skipped++
			} else {
				have[key] = true
				appendFile(dst, l+"\n")
				added++
			}
		}
		r.log(fmt.Sprintf("%s: %d added, %d skipped.", label, added, skipped))
	}

	cfg := mnt
	if cfg == "" {
		cfg = dms
	}
	adst := cfg + "/postfix-accounts.cf"
	r.log("Merging email accounts ...")
	unlock := conf.Lock(adst)
	have := mailKeys(readLines(adst))
	for _, l := range readLines(asrc) {
		addr, hash, _ := strings.Cut(l, "|")
		if addr == "" {
			continue
		}
		// email|hash|uid, the uid is the account's here. A : in the hash would start the next field of dovecot's file
		hash, _, _ = strings.Cut(hash, "|")
		if !r.mailKeyOK(addr) || !restoreMailHashRe.MatchString(hash) {
			r.warn("Mailbox '" + addr + "' from the archive is not on a restored domain, skipped.")
			r.emailsSkipped++
			continue
		}
		if have[mailKey(l)] {
			r.log("[skip] Mailbox '" + addr + "' exists.")
			r.emailsSkipped++
			continue
		}
		have[mailKey(l)] = true
		// the domain is suspended again when everything is back
		appendFile(adst, addr+"|"+domainlock.Hash(hash, false)+"|"+sysUID(r.context)+"\n")
		r.emailsAdded++
		r.log("Mailbox restored: " + addr)
	}
	unlock()

	mergeCF(ed+"/postfix-regex.cf", cfg+"/postfix-regex.cf", "aliases (postfix-regex.cf)", restoreMailVals["postfix-regex"])
	mergeCF(ed+"/dovecot-quotas.cf", cfg+"/dovecot-quotas.cf", "quotas (dovecot-quotas.cf)", restoreMailVals["dovecot-quotas"])
	mergeCF(ed+"/postfix-receive-access.cf", cfg+"/postfix-receive-access.cf", "receive-access (postfix-receive-access.cf)", restoreMailVals["postfix-receive-access"])
	mergeCF(ed+"/postfix-send-access.cf", cfg+"/postfix-send-access.cf", "send-access (postfix-send-access.cf)", restoreMailVals["postfix-send-access"])
	mergeCF(ed+"/postfix-virtual.cf", cfg+"/postfix-virtual.cf", "catch-all (postfix-virtual.cf)", restoreMailVals["postfix-virtual"])
	sh.Opencli("email-default_sync").Run()

	// postfwd rules are made again from the plan, the archive's rules could exempt anyone from the limits
	if nonEmptyFile(ed+"/postfwd.cf") && conf.IsFile(postfwdDst) {
		sh.Opencli("email-ratelimit", "--username="+r.username).Quiet().Run()
		r.log("postfwd.cf: rate limit rules recreated for " + r.username + ".")
	}
	if r.emailsAdded > 0 {
		if !sh.C("podman", "exec", restoreMailContainer, "postfix", "reload").Quiet().OK() {
			sh.C("podman", "restart", restoreMailContainer).Quiet().Run()
		}
	}
}

// 8) Podman
func (r *restoreJob) restoreDocker() {
	if conf.IsDir("/home/" + r.context + "/.config/containers") {
		if uid := statUID("/home/" + r.context); uid != "" {
			// context resolution is dynamic based on /home/$CONTEXT's owner uid, nothing to register anymore, just make sure the user's rootless podman.socket is enabled and running (mirrors user-add)
			sh.C("loginctl", "enable-linger", r.context).Quiet().Run()
			fsAgent(r.context, true)
			// enable-linger doesn't block until the user's systemd instance is actually up, and `systemctl --user` fails before user@<uid>.service is active, so wait for it first
			for w := 0; w < 30; w++ {
				if sh.C("systemctl", "is-active", "user@"+uid+".service").Quiet().OK() {
					break
				}
				time.Sleep(time.Second)
			}
			uc := func(a ...string) *sh.Cmd {
				return sh.C("systemctl", append([]string{"--user", "-M", r.context + "@"}, a...)...).Quiet()
			}
			uc("daemon-reload").Run()
			uc("reset-failed", "podman.socket").Run()
			uc("enable", "--now", "podman.socket").Run()
			if !uc("is-active", "podman.socket").OK() {
				time.Sleep(2 * time.Second)
				uc("start", "podman.socket").Run()
			}
			if !uc("is-active", "podman.socket").OK() {
				r.warn("podman.socket did not come up for '" + r.context + "' (user@" + uid + ".service may not have started in time) — containers below may fail to start.")
			}
		}
	}
	// an archive from before docker-crons, on a server that doesn't have it yet the account keeps its cron container
	if crons.Scheduled() && !sh.Opencli("docker-crons", "migrate", r.context).Quiet().OK() {
		r.warn("The cron jobs still run in the account's own cron container, see why with: opencli docker-crons migrate " + r.context)
	}
	f := r.work + "/docker/containers.txt"
	if !conf.IsFile(f) || !conf.IsFile(podman.ComposeFile(r.context)) {
		return
	}
	first := text.FirstLine(conf.Read(f))
	// the account name in there is from the other server, it can be someone else's here
	_, containers, _ := strings.Cut(first, ":")
	ctx := r.context
	if text.Xargs(containers) == "no containers" {
		return
	}
	names := slices.DeleteFunc(strings.Fields(containers), func(n string) bool { return !restoreContainerRe.MatchString(n) })
	if !crons.HasService(conf.Read(podman.ComposeFile(ctx))) {
		names = slices.DeleteFunc(names, func(n string) bool { return n == "cron" })
	}
	// every .onion domain was skipped, Tor would have nothing to do
	if !domainsadd.HasOnions(ctx) {
		names = slices.DeleteFunc(names, func(n string) bool { return n == "tor" })
	}
	if len(names) == 0 {
		return
	}
	cf := podman.ComposeFile(ctx)
	r.log(fmt.Sprintf("Starting %d container(s) for %s ...", len(names), ctx))
	podman.ComposeUser(ctx, "-f", cf, "down").Quiet().Run()
	podman.ComposeUser(ctx, append([]string{"-f", cf, "up", "-d"}, names...)...).Quiet().Run()

	// compose up pulls missing images and skips a service quietly when it can't (no network, image gone), so check what actually runs
	started := 0
	answers := podman.User(ctx, "ps", "-q").Quiet().OK()
	for _, n := range names {
		running := false
		for w := 0; w < 10 && !running; w++ {
			if running = podman.User(ctx, "inspect", "-f", "{{.State.Running}}", n).NoErr().Str() == "true"; !running {
				time.Sleep(time.Second)
			}
		}
		if running {
			started++
			continue
		}
		// a container that was created has its image, podman knows why it didn't start
		state, err := podman.User(ctx, "inspect", "-f", "{{.State.Error}}", n).NoErr().Out()
		why, then := restoreNotRunning(answers, err == nil, strings.TrimSpace(state), composeServiceImage(cf, "/home/"+ctx+"/.env", n))
		r.warn(fmt.Sprintf("Container '%s' is not running (%s). %s, start it with: cd /home/%s && opencli podman %s compose up -d %s", n, why, then, ctx, ctx, n))
	}
	r.notRunning = len(names) - started
	r.log(fmt.Sprintf("Started %d of %d container(s) for %s.", started, len(names), ctx))
}

func restoreNotRunning(answers, created bool, state, image string) (why, then string) {
	switch {
	case !answers:
		return "Podman of the account doesn't answer", "Once that is fixed"
	case created && state != "":
		return strings.Join(strings.Fields(state), " "), "Once that is fixed"
	case created || image == "":
		return "it did not start", "Once that is fixed"
	}
	return "image " + image + " is not available, the backup doesn't include images and pulling it failed", "Once the image is available"
}

// composeServiceImage is the image of the service whose key or container_name is name, ${VAR} and ${VAR:-default} filled in from the account's .env
func composeServiceImage(composeFile, envFile, name string) string {
	env := map[string]string{}
	for _, l := range conf.Lines(envFile) {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && !strings.HasPrefix(k, "#") {
			env[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	expand := func(v string) string {
		return regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`).ReplaceAllStringFunc(v, func(m string) string {
			sm := regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`).FindStringSubmatch(m)
			if val := env[sm[1]]; val != "" {
				return val
			}
			return sm[3]
		})
	}
	inServices, key, cname, image := false, "", "", ""
	match := func() bool { return image != "" && (expand(key) == name || expand(cname) == name) }
	for _, l := range conf.Lines(composeFile) {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(l) - len(strings.TrimLeft(l, " "))
		if indent == 0 {
			if inServices && match() {
				return expand(image)
			}
			inServices, key, cname, image = trimmed == "services:", "", "", ""
			continue
		}
		if !inServices {
			continue
		}
		if indent <= 4 && strings.HasSuffix(trimmed, ":") {
			if match() {
				return expand(image)
			}
			key, cname, image = strings.TrimSuffix(trimmed, ":"), "", ""
			continue
		}
		if v, ok := strings.CutPrefix(trimmed, "container_name:"); ok {
			cname = strings.Trim(strings.TrimSpace(v), `"'`)
		} else if v, ok := strings.CutPrefix(trimmed, "image:"); ok && image == "" {
			image = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	if inServices && match() {
		return expand(image)
	}
	return ""
}

// mailKey is the address or pattern a line of a mailserver file starts with
func mailKey(l string) string {
	if i := strings.IndexAny(l, "| \t"); i >= 0 {
		l = l[:i]
	}
	return strings.ToLower(l)
}

func mailKeys(lines []string) map[string]bool {
	keys := map[string]bool{}
	for _, l := range lines {
		keys[mailKey(l)] = true
	}
	delete(keys, "")
	return keys
}
