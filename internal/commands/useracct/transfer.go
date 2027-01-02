// ##############################################################################
// Script Name: internal/commands/useracct/transfer.go
// Description: Transfers a single user account from this server to another.
// Usage: opencli user-transfer --account <OPENPANEL_USER> --host <DESTINATION_IP> --username <DESTINATION_SSH_USERNAME> --password <DESTINATION_SSH_PASSWORD> [--port <SSH_PORT>] [--force] [--live-transfer] [--no-throttle] [--mail-only] [--undo] [-y]
// Author: Stefan Pejcic
// Created: 28.06.2025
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
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/dbcopy"
	"opencli/internal/domainlock"
	"opencli/internal/podman"
	"opencli/internal/pubip"
	"opencli/internal/requirement"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/text"
	"opencli/internal/waflog"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "user-transfer",
		Desc:  "Transfers a single user account from this server to another.",
		Usage: "opencli user-transfer --account <OPENPANEL_USER> --host <DESTINATION_IP> --username <DESTINATION_SSH_USERNAME> --password <DESTINATION_SSH_PASSWORD> [--port <SSH_PORT>] [--force] [--live-transfer] [--no-throttle] [--mail-only] [--undo] [-y]",
		Run:   transfer,
	})
}

type transferJob struct {
	skippedDomains                                         []string
	username, host, user, port, pass, identity, knownHosts string
	force, live, noThrottle, yes, mailOnly, undo           bool
	start                                                  time.Time
	logFile                                                string
	rsyncCmd, sshCmd, bulkCmd, bulkSSH                     []string
	ctlDir                                                 string
	speed                                                  *trSpeed
	homeTree                                               *trNode
	homeCopied                                             bool
	mailBefore, dumpDBs, dumpVolumes                       []string
	currentIP, remoteKey, keyValue                         string
	context, planID                                        string
	finalSync, startMail                                   bool
	nameservers                                            []string
}

// bashHeredoc expands an unquoted heredoc body: \$ \` \\ escapes, line continuations and $VAR/${VAR} from vars
func bashHeredoc(tpl string, vars map[string]string) string {
	s := strings.ReplaceAll(strings.TrimPrefix(tpl, "\n"), "´", "`")
	var b strings.Builder
	isName := func(c byte) bool {
		return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && strings.IndexByte("$`\\", s[i+1]) >= 0:
			b.WriteByte(s[i+1])
			i++
		case c == '\\' && i+1 < len(s) && s[i+1] == '\n':
			i++
		case c == '$' && i+1 < len(s) && s[i+1] == '{':
			end := strings.IndexByte(s[i:], '}')
			b.WriteString(vars[s[i+2:i+end]])
			i += end
		case c == '$' && i+1 < len(s) && isName(s[i+1]) && !(s[i+1] >= '0' && s[i+1] <= '9'):
			j := i + 1
			for j < len(s) && isName(s[j]) {
				j++
			}
			b.WriteString(vars[s[i+1:j]])
			i = j - 1
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// bashQuote is printf %q for the plain text the notification uses
func bashQuote(s string) string {
	if s == "" {
		return "''"
	}
	var b strings.Builder
	for i, r := range s {
		switch {
		case strings.ContainsRune(" \t'\"\\|&;()<>!{}*[?]^$`", r), (r == '~' || r == '#') && i == 0:
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (t *transferJob) log(msg string) {
	line := "[" + time.Now().Format("2006-01-02 15:04:05") + "] " + msg + "\n"
	fmt.Print(line)
	appendFile(t.logFile, line)
}

// logpipe logs every line of r with two spaces in front, a last line without newline is dropped
func (t *transferJob) logpipe(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			return
		}
		t.log("  " + strings.TrimSuffix(l, "\n"))
	}
}

// runLogged runs c with stdout and stderr through logpipe, like `cmd 2>&1 | logpipe`
func (t *transferJob) runLogged(c *sh.Cmd) {
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() { t.logpipe(pr); close(done) }()
	c.Stdout(pw).Stderr(pw).Run()
	pw.Close()
	<-done
}

// a master's opencli asks the whole cluster, it found the domain on this server and the import skipped it
func (t *transferJob) ssh(args ...string) *sh.Cmd {
	if len(args) > 0 {
		args = append([]string{"export OPENCLI_CLUSTER_LOCAL=1;"}, args...)
	}
	return sh.C(t.sshCmd[0], append(append([]string{}, t.sshCmd[1:]...), args...)...).StdinReader(os.Stdin)
}

// rsync runs at low priority so the copy doesn't slow the sites still on this server, --no-throttle skips that
func (t *transferJob) rsync(args ...string) *sh.Cmd {
	all := append(append([]string{}, t.rsyncCmd[1:]...), args...)
	if t.noThrottle {
		return sh.C(t.rsyncCmd[0], all...).StdinReader(os.Stdin)
	}
	return sh.LowPrio(t.rsyncCmd[0], all...).StdinReader(os.Stdin)
}

func (t *transferJob) remote(path string) string { return t.user + "@" + t.host + ":" + path }

func (t *transferJob) q(sql string) string {
	out, _ := db.Cmd(sql, "-N", "-s").Out()
	return out
}

var transferUserRe = rx.New(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func transfer(args []string) int {
	t := &transferJob{user: "root", port: "22", start: time.Now()}
	os.Setenv("OPENCLI_CLUSTER_LOCAL", "1")
	for i := 0; i < len(args); {
		a := args[i]
		val := cli.Arg(args, i+1)
		switch a {
		case "-h", "--host":
			t.host = val
		case "-u", "--username":
			t.user = val
		case "--account":
			t.username = val
		case "--password":
			t.pass = val
		case "--port":
			t.port = val
		case "--identity":
			t.identity = val
		case "--known-hosts":
			t.knownHosts = val
		case "--force":
			t.force = true
			i++
			continue
		case "--live-transfer":
			t.live = true
			i++
			continue
		case "--undo":
			t.undo = true
			i++
			continue
		case "--mail-only":
			t.mailOnly = true
			i++
			continue
		case "-y", "--yes":
			t.yes = true
			i++
			continue
		case "--no-throttle":
			t.noThrottle = true
			i++
			continue
		default:
			cli.Fail("[ERROR] Unknown option: %s", a)
		}
		// shift 2 without a value looped forever, a missing value just ends parsing now
		i += 2
	}
	if t.host == "" && !t.undo || t.username == "" {
		cli.Fail("Usage: opencli user-transfer --account <OPENPANEL_USER> --host <DESTINATION_IP> --username <OPENPANEL_USERNAME> --password <DESTINATION_SSH_PASSWORD> [--live-transfer]")
	}
	// the name goes into SQL and commands on the other server
	if !transferUserRe.MatchString(t.username) {
		cli.Fail("[ERROR] Invalid account name: %s", t.username)
	}
	os.Setenv("SSHPASS", t.pass)

	timestamp := time.Now().Format("2006-01-02_15-04-05")
	logDir := "/var/log/openpanel/admin/transfers"
	os.MkdirAll(logDir, 0o755)
	t.logFile = logDir + "/" + filepath.Base(t.username) + "_" + t.host + "_" + timestamp + ".log"
	fmt.Println("Import started, log file: " + t.logFile)

	var lines []string
	for _, l := range conf.Lines(conf.Panel) {
		if strings.HasPrefix(l, "key=") {
			lines = append(lines, l[4:])
		}
	}
	t.keyValue = strings.Join(lines, "\n")

	// MAIN
	db.Require()
	if t.undo {
		return t.undoRun()
	}
	sh.C("ssh-keygen", "-f", "/root/.ssh/known_hosts", "-R", t.host).NoOut().Run()
	defer t.closeConnection()
	t.formatCommands() // creates rsync and sshpass commands, installs sshpass if missing
	t.log("Log file: " + t.logFile)
	t.log("PID: " + strconv.Itoa(os.Getpid()))

	if t.mailOnly {
		return t.mailOnlyRun()
	}
	os.Remove(switchedFile(t.username))
	t.restoreTTL()
	// a killed transfer can leave the account half switched
	if t.context = t.q("SELECT server FROM users WHERE username = '" + t.username + "';"); t.context != "" {
		t.undoCutover()
	}
	t.serverIPv4()
	t.usersCountOnDestination()

	if text.Atoi(t.usernameExists()) > 0 {
		if !t.force {
			t.log("[✘] Error: Username '" + t.username + "' is already taken on destination server.")
			return 1
		}
		t.log("[!] Warning: Username '" + t.username + "' is already taken on destination server but will be overwritten due to the --force flag.")
	}
	t.domainsLimitOnDestination()
	t.resolveContext()
	t.speed = t.newSpeed()
	defer t.speed.close()
	t.checkDestination()
	if t.live {
		t.lowerTTL(t.liveDomains())
		defer t.restoreTTL() // does nothing once the dns is switched
	}
	t.speed.start()

	t.exportMySQL()
	t.runLogged(t.ssh("bash", "-s").Stdin(t.importMySQLScript()))
	if text.Atoi(t.usernameExists()) < 1 {
		t.log("[✘] ERROR: User " + t.username + " was not created in the destination panel database, aborting.")
		return 1
	}
	t.copyFeatureSet()
	t.copyUserAccount()
	t.remoteNameservers()
	t.dumpDBs, t.dumpVolumes = t.runningDatabases()
	// listed before the copy, what comes in after this is new email for --mail-only
	t.mailBefore = t.mailSnapshot(t.domainList())
	t.rsyncFiles()
	t.log("Importing sites ...")
	t.runLogged(t.ssh("bash", "-s").Stdin(bashHeredoc(trImportSites, map[string]string{"mysql_database": db.Database, "USERNAME": t.username})))
	t.setupRemotePodman()
	if t.live && len(t.skippedDomains) > 0 {
		t.log("[✘] ERROR: The account keeps running on this server, some of its domains are taken on " + t.host + ": " + strings.Join(t.skippedDomains, ", "))
		return 1
	}
	t.restoreFTP()
	// .env came with this server's reseller settings, older versions there don't know the command
	t.ssh("opencli admin sync-account " + t.username + " >/dev/null 2>&1").Run()
	t.ssh("systemctl daemon-reload").Run()
	t.ssh("opencli user-quota --update " + t.username + " >/dev/null 2>&1").Run()
	t.ssh("mkdir -p /var/log/caddy/stats/ /var/log/caddy/domlogs/ /var/log/caddy/coraza_waf/ /etc/openpanel/caddy/domains/ /etc/bind/zones/ /etc/openpanel/caddy/ssl/certs/ /etc/openpanel/caddy/ssl/acme-v02.api.letsencrypt.org-directory/ /etc/openpanel/caddy/ssl/custom/ /etc/openpanel/openpanel/core/users/").Run()

	// https://github.com/stefanpejcic/opencli/issues/159
	if t.keyValue != "" {
		t.syncMail()
	}

	// logs and stuff
	core := conf.UsersDir + "/" + t.username
	t.rsync(core+"/", t.remote(core)).Run()

	t.storeContainers() // export running containers on source and copy to dest

	if t.live {
		domains := t.liveDomains()
		mail := t.mailSnapshot(domains)
		t.goLive(domains)
		t.switchDNS(domains)
		// the destination has newer data by now, so a problem with email can't end the transfer as failed
		if t.keyValue != "" && t.copyMaildirs(domains) {
			t.saveMailState(mail)
		}
	} else {
		t.startServicesThere()
		t.importDatabases()
		t.restoreContainers()
	}
	os.Remove("/tmp/" + t.context + "_uid_map.txt")
	t.restartServicesOnTarget()
	t.suspendServicesThere()
	if t.live && t.keyValue != "" {
		t.forwardMail(t.domainList())
	}
	// the account's quota is set already, this only refreshes the report for everyone there
	t.log("Recalculating disk and inodes usage on " + t.host + " in the background ...")
	t.ssh("nohup opencli user-quota >/dev/null 2>&1 </dev/null &").Stdin("").Quiet().Run()
	t.notifyDestination()

	elapsed := int64(time.Since(t.start) / time.Second)
	t.log(fmt.Sprintf("Elapsed time: %dh %dm %ds", elapsed/3600, elapsed%3600/60, elapsed%60))
	if len(t.skippedDomains) > 0 {
		t.log("[✘] ERROR: User " + t.username + " was transferred without these domains: " + strings.Join(t.skippedDomains, ", "))
		return 1
	}
	t.log("SUCCESS: Transfer process for user " + t.username + " completed.")
	return 0
}

// suspendServicesThere needs the copied FTP accounts and mailboxes, their passwords went over locked
func (t *transferJob) suspendServicesThere() {
	for _, d := range t.domainList() {
		st := domainlock.Load(d)
		if len(st.Services) == 0 && len(st.Stopped) == 0 || slices.Contains(t.skippedDomains, d) {
			continue
		}
		if len(st.Services) == 0 {
			t.copyState(d)
			continue
		}
		cmd := "opencli domains-suspend " + bashQuote(d) + " --only=" + strings.Join(st.Services, ",") + " --by=" + st.By + " --comment=" + bashQuote(st.Comment)
		if !t.ssh(cmd).Stdin("").Quiet().OK() {
			t.log("[!] Warning: email or FTP of " + d + " is suspended here and could not be marked as suspended on " + t.host + ".")
		} else if len(st.Stopped) > 0 {
			t.copyState(d)
		}
	}
}

// copyState keeps what was stopped with the website, unsuspending it there starts it
func (t *transferJob) copyState(domain string) {
	f := domainlock.Dir + domain + ".json"
	t.rsync(f, t.remote(f)).Quiet().Run()
}

func (t *transferJob) formatCommands() {
	requirement.Command("rsync")
	ssh := []string{"ssh", "-p", t.port}
	known := "/dev/null"
	switch {
	case t.pass != "":
		// a password goes through sshpass for rsync and ssh
		requirement.Command("sshpass")
	case t.identity != "":
		ssh = append(ssh, "-i", t.identity, "-o", "IdentitiesOnly=yes")
		if t.knownHosts != "" {
			known = t.knownHosts
		}
	}
	strict := "no"
	if known != "/dev/null" {
		// the host key came from the destination itself over the cluster's pinned connection
		strict = "yes"
	}
	ssh = append(ssh, "-o", "StrictHostKeyChecking="+strict, "-o", "UserKnownHostsFile="+known, "-o", "LogLevel=ERROR")
	pass := func(cmd ...string) []string {
		if t.pass != "" {
			return append([]string{"sshpass", "-e"}, cmd...)
		}
		return cmd
	}
	dest := t.user + "@" + t.host
	t.bulkSSH = append(pass(ssh...), dest)
	t.bulkCmd = pass("rsync", "-aHAX", "--numeric-ids", "-e", strings.Join(ssh, " "))
	// commands and small files share one connection, without it they just open their own
	if dir, err := os.MkdirTemp("/run", "op-transfer-"); err == nil {
		t.ctlDir = dir
		shared := append(append([]string{}, ssh...), "-o", "ControlPath="+dir+"/s")
		master := append(pass(append(append([]string{}, shared...), "-o", "ControlMaster=yes", "-o", "ControlPersist=120")...), dest, "true")
		sh.C(master[0], master[1:]...).Quiet().StdinReader(nil).Timeout(60 * time.Second).Run()
		ssh = shared
	}
	t.sshCmd = append(pass(ssh...), dest)
	t.rsyncCmd = pass("rsync", "-azHAX", "--numeric-ids", "-e", strings.Join(ssh, " "))

	// csf
	sh.C("csf", "-ta", t.host).Quiet().Run()

	t.log("Testing SSH connection to " + t.user + "@" + t.host + "...")
	if t.ssh("echo 'SSH connection established, starting transfer process..'").Quiet().OK() {
		t.log("SSH connection established, starting transfer process..")
		if !t.ssh(requirement.RemoteRsync).Quiet().OK() {
			t.log("[✘] rsync is missing on " + t.host + " and could not be installed there.")
			cli.Exit(1)
		}
		return
	}
	t.log("[✘] SSH connection to " + t.host + " failed. Please check credentials or SSH keys.")
	t.log("Command attempted:")
	t.log(strings.Join(t.sshCmd, " ") + " echo 'SSH connection established, starting transfer process..'")
	cli.Exit(1)
}

func (t *transferJob) serverIPv4() {
	t.currentIP = pubip.Get()
	ip := t.currentIP
	valid := regexp.MustCompile(`^([0-9]{1,3}\.){3}[0-9]{1,3}$`).MatchString(ip) &&
		!regexp.MustCompile(`^10\.`).MatchString(ip) &&
		!regexp.MustCompile(`^172\.(1[6-9]|2[0-9]|3[0-1])\.`).MatchString(ip) &&
		!regexp.MustCompile(`^192\.168\.`).MatchString(ip)
	if !valid {
		t.log("Invalid or private IPv4 address: " + ip + ". OpenPanel requires a public IPv4 address to bind Nginx configuration files.")
	}
}

func (t *transferJob) remoteSQL(sql string) string {
	return "mariadb --defaults-extra-file=" + db.ConfigFile + " -D " + db.Database + " -e \"" + sql + "\" -sN"
}

func (t *transferJob) usersCountOnDestination() {
	key, err := t.ssh("grep '^key=' " + conf.Panel + " | cut -d'=' -f2-").Stdin("").Out()
	if err != nil {
		t.log("[✘] ERROR: Unable to read the license from remote server.")
		cli.Exit(1)
	}
	t.remoteKey = key
	count, err := t.ssh(t.remoteSQL("SELECT COUNT(*) FROM users")).Out()
	if err != nil {
		t.log("[✘] ERROR: Unable to check users from remote server. Is OpenPanel installed?")
		cli.Exit(1)
	}
	// limit is skipped only when both servers have a key
	if !(t.keyValue != "" && t.remoteKey != "") && text.Atoi(count) > 2 {
		t.log("[✘] ERROR: OpenPanel Community edition has a limit of 3 user accounts - which should be enough for private use.")
		t.log("If you require more than 3 accounts, please consider purchasing the Enterprise version that allows unlimited number of users and domains/websites.")
		cli.Exit(1)
	}
}

// destination's license decides here, --force drops the account's domains there first
func (t *transferJob) domainsLimitOnDestination() {
	if t.remoteKey != "" {
		return
	}
	other, err := t.ssh(t.remoteSQL("SELECT d.domain_url FROM domains d JOIN users u ON d.user_id = u.id WHERE u.username <> '" + t.username + "'")).Stdin("").Out()
	if err != nil {
		t.log("[✘] ERROR: Unable to check domains on remote server. Is mariadb running?")
		cli.Exit(1)
	}
	local := t.q("SELECT d.domain_url FROM domains d JOIN users u ON d.user_id = u.id WHERE u.username = '" + t.username + "';")
	set := map[string]bool{}
	otherCount := 0
	for _, l := range strings.Split(other, "\n") {
		set[l] = true
		if l != "" {
			otherCount++
		}
	}
	newCount := 0
	for _, l := range strings.Split(local, "\n") {
		if l != "" && !set[l] {
			newCount++
		}
	}
	if otherCount+newCount > 50 {
		t.log(fmt.Sprintf("[✘] ERROR: OpenPanel Community edition on the destination has a limit of 50 domains, this transfer would bring it to %d.", otherCount+newCount))
		t.log("If you require more than 50 domains, please consider purchasing the Enterprise version that allows unlimited number of users and domains/websites.")
		cli.Exit(1)
	}
}

// "context" is the users.server column (system user / home dir / docker context / ftp context), not necessarily the same as the username
func (t *transferJob) resolveContext() {
	t.context = t.q("SELECT server FROM users WHERE username = '" + t.username + "';")
	if t.context == "" {
		t.log("[✘] ERROR: Could not resolve context (server) for user '" + t.username + "'. Aborting.")
		cli.Exit(1)
	}
	t.log("Resolved context for " + t.username + ": " + t.context)
}

// usernameExists ran in a $() subshell, so on failure the logged line is what came back
func (t *transferJob) usernameExists() string {
	out, err := t.ssh(t.remoteSQL("SELECT COUNT(*) FROM users WHERE username = '" + t.username + "'")).Out()
	if err != nil {
		msg := "[" + time.Now().Format("2006-01-02 15:04:05") + "] [✘] Error: Unable to check username existence in the database. Is mariadb running?"
		appendFile(t.logFile, msg+"\n")
		return msg
	}
	return out
}

func (t *transferJob) exportMySQL() {
	tmp := fmt.Sprintf("/tmp/export_%s_%d", t.username, rand.Intn(32768))
	os.MkdirAll(tmp, 0o700) // has the password hash and 2FA secret
	defer os.RemoveAll(tmp)

	userID := t.q("SELECT id FROM users WHERE username = '" + t.username + "';")
	if userID == "" {
		t.log("[ERROR] No user found with username '" + t.username + "'")
		cli.Exit(1)
	}
	t.planID = t.q("SELECT plan_id FROM users WHERE id = " + userID + ";")

	planTSV, _ := db.Cmd(`
  SELECT name, description, domains_limit, websites_limit, email_limit, ftp_limit,
         disk_limit, inodes_limit, db_limit, cpu, ram, bandwidth, feature_set,
         max_email_quota, max_hourly_email
  FROM plans WHERE id = `+t.planID+`;`, "-N", "-s").Raw()
	os.WriteFile(tmp+"/plan.tsv", []byte(planTSV), 0o600)
	os.WriteFile(tmp+"/plan_"+t.username+"_autoinc.sql", []byte(awkInsert(planTSV,
		"INSERT INTO plans (name, description, domains_limit, websites_limit, email_limit, ftp_limit, disk_limit, inodes_limit, db_limit, cpu, ram, bandwidth, feature_set, max_email_quota, max_hourly_email) VALUES",
		"('%s', '%s', %s, %s, %s, %s, '%s', %s, %s, '%s', '%s', %s, '%s', '%s', %s),\n", 15)), 0o600)

	userTSV, _ := db.Cmd(`
  SELECT username, password, email, owner, user_domains, twofa_enabled, otp_secret,
         plan, registered_date, server, plan_id
  FROM users WHERE id = `+userID+`;`, "-N", "-s").Raw()
	os.WriteFile(tmp+"/user.tsv", []byte(userTSV), 0o600)
	os.WriteFile(tmp+"/user_"+t.username+"_autoinc.sql", []byte(awkInsert(userTSV,
		"INSERT INTO users (username, password, email, owner, user_domains, twofa_enabled, otp_secret, plan, registered_date, server, plan_id) VALUES",
		"('%s', '%s', '%s', '%s', '%s', %s, '%s', '%s', '%s', '%s', %s),\n", 11)), 0o600)

	// sites as tsv, domain_url included so the destination can resolve its own domain_id
	sites, _ := db.Cmd(`
  SELECT s.site_name, d.domain_url, s.admin_email, s.version, s.type, s.ports, s.path, s.container
  FROM sites s JOIN domains d ON s.domain_id = d.domain_id
  WHERE d.user_id = `+userID+`;`, "-N", "-s").Raw()
	sitesFile := tmp + "/sites_" + t.username + ".tsv"
	os.WriteFile(sitesFile, []byte(sites), 0o600)

	// per-user tables the panel only creates on first use, ship the ddl too so a fresh destination has them
	exportUserTables(tmp, userID, t.q, func(q string) string {
		out, _ := db.Cmd(q, "-N", "-s", "-r").Raw()
		return out
	})

	dst := t.remote("/tmp/user_import_" + t.username + "/")
	t.ssh("mkdir -p -m 700 /tmp/user_import_" + t.username + "/").Run()
	glob := func(p string) []string {
		m, _ := filepath.Glob(p)
		if len(m) == 0 {
			return []string{p}
		}
		return m
	}
	files := append(glob(tmp+"/*.ddl"), glob(tmp+"/*.rows.sql")...)
	t.rsync(append(files, dst)...).NoErr().Run()
	t.rsync(tmp+"/plan_"+t.username+"_autoinc.sql", dst).Run()
	t.rsync(tmp+"/user_"+t.username+"_autoinc.sql", dst).Run()
	if nonEmptyFile(sitesFile) {
		t.rsync(sitesFile, dst).Run()
	}
}

func (t *transferJob) importMySQLScript() string {
	return bashHeredoc(trImportMySQL, map[string]string{"mysql_database": db.Database, "USERNAME": t.username, "FORCE": map[bool]string{true: "1", false: "0"}[t.force]})
}

func (t *transferJob) copyFeatureSet() {
	fs := t.q("SELECT feature_set FROM plans WHERE id = " + t.planID + ";")
	file := fs + ".txt"
	dir := "/etc/openpanel/openpanel/features"
	t.log("Listing features on remote server ...")
	remoteFiles := t.ssh("ls -1 \"" + dir + "\" 2>/dev/null").Str()
	for _, l := range strings.Split(remoteFiles, "\n") {
		if l == file {
			t.log("Feature set '" + file + "' already exists on remote server")
			return
		}
	}
	t.log("Copying feature set '" + file + "' to remote server")
	t.rsync(dir+"/"+file, t.remote(dir+"/")).Run()
}

func (t *transferJob) copyUserAccount() {
	ctx := t.context
	tmp, _ := os.MkdirTemp("", "tmp.")
	t.log("Creating system user (" + ctx + ") on remote server ...")
	captureSystemUser(ctx, tmp)
	if !conf.Exists("/etc/shadow") {
		fmt.Fprintln(os.Stderr, "grep: /etc/shadow: No such file or directory")
	}
	// per-account dir on the destination, bulk transfers run two of these at once
	t.rsync(tmp+"/passwd.user", tmp+"/group.user", tmp+"/shadow.user", tmp+"/subuid.user", tmp+"/subgid.user", t.remote("/root/transfer_"+ctx+"/")).Run()
	os.RemoveAll(tmp)

	t.ssh().Stdin(bashHeredoc(trCopyUser, map[string]string{"CONTEXT": ctx})).Run()

	if !t.ssh("id -u " + ctx).Quiet().OK() {
		t.log("[✘] ERROR: System user " + ctx + " could not be created on " + t.host + ", aborting.")
		cli.Exit(1)
	}

	// Fetch the UID map file locally and remove it from the remote side
	if f, err := os.OpenFile("/tmp/"+ctx+"_uid_map.txt", os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600); err == nil {
		t.ssh("cat /root/" + ctx + "_uid_map.txt").Stdout(f).Run()
		f.Close()
	}
	t.ssh("rm -f /root/" + ctx + "_uid_map.txt").Run()
}

func (t *transferJob) remoteNameservers() {
	if !t.live {
		return
	}
	cfg := "/etc/openpanel/openpanel/conf/openpanel.config"
	fmt.Println("Checking NS configuration on remote server...")
	if !t.ssh("[ -f '" + cfg + "' ]").OK() {
		fmt.Println("[ERROR] Configuration file not found on remote: " + cfg)
		cli.Exit(1)
	}
	ns := func(k string) string { return t.ssh("grep '^" + k + "=' '" + cfg + "' | cut -d'=' -f2").Str() }
	// the account's reseller can have their own there
	if own := strings.Fields(t.ssh("opencli admin nameservers " + t.username + " 2>/dev/null").Str()); len(own) >= 2 && !slices.ContainsFunc(own, func(n string) bool { return !strings.Contains(n, ".") }) {
		t.nameservers = own
		fmt.Println("[INFO] Remote NS of the account's reseller: " + strings.Join(own, " "))
		return
	}
	ns1, ns2, ns3, ns4 := ns("ns1"), ns("ns2"), ns("ns3"), ns("ns4")
	if ns1 == "" || ns2 == "" {
		fmt.Println("[ERROR] ns1 and ns2 are not set on remote serverm - Live transfer will not forward DNS!")
		return
	}
	t.nameservers = []string{ns1, ns2}
	if ns3 != "" {
		t.nameservers = append(t.nameservers, ns3)
	}
	if ns4 != "" {
		t.nameservers = append(t.nameservers, ns4)
	}
	fmt.Println("[INFO] Remote NS: " + strings.Join(t.nameservers, " "))
}

func (t *transferJob) updateZoneFile(zone string) {
	// without nameservers from the destination this would just strip every NS record
	if len(t.nameservers) == 0 {
		return
	}
	if !conf.IsFile(zone) {
		fmt.Println("[WARNING] Zone file not found: " + zone)
		return
	}
	fmt.Println("[INFO] Updating NS records in: " + zone)
	nsRe := regexp.MustCompile(`^[^;].*IN[[:space:]]*NS[[:space:]]*`)
	var out []string
	for _, l := range conf.Lines(zone) {
		if !nsRe.MatchString(l) {
			out = append(out, l)
		}
	}
	for _, n := range t.nameservers {
		out = append(out, "@ IN NS "+n+".")
	}
	conf.WriteInPlace(zone, linesText(out))
}

// portSed turns trPorts' "old new" lines into one sed script, through a placeholder since a new port can be another one's old
func portSed(out string) string {
	var s []string
	for _, l := range text.Lines(out) {
		f := strings.Fields(l)
		if len(f) != 2 || text.Atoi(f[0]) < 1 || text.Atoi(f[1]) < 1 {
			continue
		}
		s = append(s, `s/127\.0\.0\.1:`+f[0]+`\b/127.0.0.1:@`+f[1]+`@/g`)
	}
	if len(s) == 0 {
		return ""
	}
	return strings.Join(s, ";") + `;s/127\.0\.0\.1:@([0-9]+)@/127.0.0.1:\1/g`
}

func subIDLine(user string) string {
	for _, l := range conf.Lines("/etc/subuid") {
		if strings.HasPrefix(l, user+":") {
			return l
		}
	}
	return "-"
}

func (t *transferJob) rsyncFiles() {
	ctx := t.context
	t.log("Syncing files for user " + t.username + " (context: " + ctx + ") ...")
	t.ssh("cp /home/" + ctx + "/.env /run/openpanel_ports_" + ctx + " || rm -f /run/openpanel_ports_" + ctx).Quiet().Run()
	skel := []string{"--include=/docker-data/volumes/", "--exclude=/docker-data/*", "--exclude=/sockets"}
	for _, v := range dbcopy.Volumes {
		if t.dumped(v) {
			skel = append([]string{"--exclude=/docker-data/volumes/" + ctx + v}, skel...)
			t.homeTree.drop("docker-data", "volumes", ctx+v)
		}
	}
	t.prewarm(t.homeTree, "/home/"+ctx, "/home/"+ctx, map[string]bool{"sockets": true}, skel)
	t.homeTree = nil
	out, err := t.rsyncHome().Combined()
	t.log(out)
	if err != nil {
		t.log("[ERROR] Rsync failed! Output:")
		t.log(out)
		cli.Exit(1)
	}
	t.homeCopied = true
	t.fixOwners()

	// accounts made before 2.1.0 bring a sockets folder every local user can write to
	t.ssh("find /home/" + t.context + "/sockets -maxdepth 0 -type d -exec chmod go-w {} +").Quiet().Run()

	ports := portSed(t.ssh("bash", "-s").Stdin("CONTEXT=" + bashQuote(ctx) + "\n" + trPorts).Str())
	if ports != "" {
		t.log("Some ports of the account are taken on " + t.host + ", it gets free ones there.")
	}
	if stats := "/var/log/caddy/stats/" + t.username; conf.IsDir(stats) {
		t.rsync(stats, t.remote("/var/log/caddy/stats/")).Run()
	}
	if b := "/etc/openpanel/caddy/deny/" + ctx + ".ips"; conf.IsFile(b) {
		t.ssh("mkdir -p /etc/openpanel/caddy/deny/").Run()
		t.rsync(b, t.remote("/etc/openpanel/caddy/deny/")).Run()
	}

	all := sh.Opencli("domains-user", t.username, "--docroot", "--php_version").Str()
	if strings.Contains(all, "No domains found for user '"+t.username+"'") {
		t.log("No domains found for user " + t.username + ". Skipping.")
		return
	}
	dkim := "/usr/local/mail/openmail/docker-data/dms/config/opendkim"
	for _, l := range strings.Split(all, "\n") {
		f := strings.FieldsFunc(l, func(c rune) bool { return c == ' ' || c == '\t' })
		for len(f) < 3 {
			f = append(f, "")
		}
		domain, docroot, php := f[0], f[1], strings.Join(f[2:], " ")
		owner := whoOwns(t.ssh("opencli domains-whoowns "+domain).Stdin("").Str(), domain)
		if owner != "" && owner != t.username && !strings.HasSuffix(owner, "_"+t.username) {
			t.log("[✘] ERROR: Domain " + domain + " belongs to " + owner + " on the destination server, it was not transferred.")
			t.skippedDomains = append(t.skippedDomains, domain)
			continue
		}
		if owner == "" {
			// add domain on remote
			lf, _ := os.OpenFile(t.logFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
			err := t.ssh("opencli domains-add " + domain + " " + t.username + " --docroot " + docroot + " --php_version " + php + " --skip_caddy --skip_vhost --skip_containers --skip_dns --keep-permissions --with-www").Stdin("").Stdout(lf).Stderr(lf).Run()
			lf.Close()
			if err != nil {
				t.log("[✘] ERROR: Failed to import domain " + domain)
				// one without its Tor keys can't work there, the rest of the account can
				if strings.HasSuffix(domain, ".onion") {
					t.skippedDomains = append(t.skippedDomains, domain)
					continue
				}
				cli.Exit(1)
			}
			if c := "/etc/openpanel/caddy/domains/" + domain + ".conf"; conf.IsFile(c) {
				t.rsync(c, t.remote("/etc/openpanel/caddy/domains/")).Run()
				if ports != "" {
					t.ssh("sed -i -E " + bashQuote(ports) + " " + c).Run()
				}
			}
			if c := "/var/log/caddy/domlogs/" + domain; conf.IsFile(c) {
				t.rsync(c, t.remote("/var/log/caddy/domlogs/")).Run()
			}
			// the domain's entries go over as its own log, the other server reads that whatever version it runs
			if tmp, err := os.MkdirTemp("", "waf"); err == nil {
				if ok, _ := waflog.Extract(domain, tmp+"/"+domain+".log"); ok {
					t.rsync(tmp+"/"+domain+".log", t.remote("/var/log/caddy/coraza_waf/")).Run()
				}
				os.RemoveAll(tmp)
			}
			if c := "/etc/openpanel/caddy/suspended_domains/" + domain + ".conf"; conf.IsFile(c) {
				t.ssh("mkdir -p /etc/openpanel/caddy/suspended_domains/").Run()
				t.rsync(c, t.remote("/etc/openpanel/caddy/suspended_domains/")).Run()
				if ports != "" {
					t.ssh("sed -i -E " + bashQuote(ports) + " " + c).Run()
				}
			}
			if c := "/etc/bind/zones/" + domain + ".zone"; conf.IsFile(c) {
				t.rsync(originalZone(t.username, domain), t.remote(c)).Run()
				t.ssh("sed -i 's/" + t.currentIP + "/" + t.host + "/g' /etc/bind/zones/" + domain + ".zone").Run()
				t.ssh().Stdin(bashHeredoc(trNamedZone, map[string]string{"domain": domain})).Quiet().Run()
			}
			if c := "/etc/openpanel/caddy/ssl/acme-v02.api.letsencrypt.org-directory/" + domain; conf.IsDir(c) {
				t.rsync(c, t.remote("/etc/openpanel/caddy/ssl/acme-v02.api.letsencrypt.org-directory/")).Run()
			}
			if c := "/etc/openpanel/caddy/ssl/custom/" + domain; conf.IsDir(c) {
				t.rsync(c, t.remote("/etc/openpanel/caddy/ssl/custom/")).Run()
			}
		}
		if conf.IsDir(dkim + "/keys/" + domain) {
			t.ssh("mkdir -p " + dkim + "/keys/").Run()
			t.rsync(dkim+"/keys/"+domain, t.remote(dkim+"/keys/")).Run()
			// keys alone aren't used until the domain is listed in the opendkim tables
			for _, table := range []string{"KeyTable", "SigningTable", "TrustedHosts"} {
				if !conf.IsFile(dkim + "/" + table) {
					continue
				}
				for _, line := range dkimLines(dkim+"/"+table, domain) {
					dst := dkim + "/" + table
					t.ssh("touch " + dst + "; grep -qxF '" + line + "' " + dst + " || echo '" + line + "' >> " + dst).Stdin("").Run()
				}
			}
		}
	}
	// the caddy files are copied as they are, a domain and its www name in both would stop caddy there
	t.ssh("opencli domains-add-bg www-pairs").Stdin("").Quiet().Run()
	t.ssh(remoteUp("/root", "openpanel_dns:bind9") + "podman exec openpanel_dns rndc reconfig >/dev/null 2>&1").Run()
}

// rsyncHome is the whole home folder, after the first pass without .env since its ports may have been changed there
func (t *transferJob) rsyncHome() *sh.Cmd {
	ctx := t.context
	args := []string{}
	if t.homeCopied {
		args = append(args, "--exclude=/"+ctx+"/.env")
	}
	for _, v := range dbcopy.Volumes {
		// the last live copy has its own, stricter pass for these
		if t.finalSync || t.dumped(v) {
			args = append(args, "--exclude=/"+ctx+"/docker-data/volumes/"+ctx+v)
		}
	}
	return t.bulk(append(args, "--include=/"+ctx+"/docker-data/volumes/", "--exclude=/"+ctx+"/docker-data/*", "--exclude=/"+ctx+"/sockets/*/*.sock", "--exclude=/"+ctx+"/sockets/*/*.pid", "/home/"+ctx, t.remote("/home/"))...)
}

// fixOwners is needed after every copy when the account got another uid there
func (t *transferJob) fixOwners() {
	ctx := t.context
	mapping := "/tmp/" + ctx + "_uid_map.txt"
	if conf.IsFile(mapping) {
		var ml []string
		for _, l := range conf.Lines(mapping) {
			if strings.HasPrefix(l, ctx+":") {
				ml = append(ml, l)
			}
		}
		if line := strings.Join(ml, "\n"); line != "" {
			f := strings.SplitN(text.FirstLine(line), ":", 6)
			for len(f) < 5 {
				f = append(f, "")
			}
			oldUID, newUID, gid, oldGID := f[1], f[2], f[3], f[4]
			if oldUID != newUID || gid != oldGID {
				t.log("UID changed for " + ctx + " (from " + oldUID + " to " + newUID + "), performing chown on remote host ...")
				// files of services inside the containers belong to the subuid range, with the same range there they are already right
				all := "chown -R " + newUID + ":" + gid + " /home/" + ctx + "; [ -f /home/" + ctx + "/backup.env ] && chown -h root:root /home/" + ctx + "/backup.env; [ -f /home/" + ctx + "/.env ] && chgrp -h 33 /home/" + ctx + "/.env && chmod 640 /home/" + ctx + "/.env"
				own := "chown -R --from=" + oldUID + " " + newUID + " /home/" + ctx + "; chown -R --from=:" + oldGID + " :" + gid + " /home/" + ctx
				t.ssh(`if [ "$(grep '^` + ctx + `:' /etc/subuid)" = '` + subIDLine(ctx) + `' ]; then ` + own + "; else " + all + "; fi").Run()
			}
		}
	} else {
		t.log("[WARNING] UID mapping file not found for " + ctx)
	}
}

func (t *transferJob) closeConnection() {
	if t.ctlDir == "" {
		return
	}
	args := append(append([]string{}, t.sshCmd[1:len(t.sshCmd)-1]...), "-O", "exit", t.sshCmd[len(t.sshCmd)-1])
	sh.C(t.sshCmd[0], args...).Quiet().StdinReader(nil).Timeout(10 * time.Second).Run()
	os.RemoveAll(t.ctlDir)
}

// mailOnlyRun is for an account that's already on the destination, the cluster runs it until the source copy is deleted
func (t *transferJob) mailOnlyRun() int {
	t.context = text.FirstLine(t.q("SELECT server FROM users WHERE username = '" + t.username + "' OR username LIKE 'SUSPENDED\\_%\\_" + strings.ReplaceAll(t.username, "_", `\_`) + "' LIMIT 1;"))
	if t.context == "" {
		t.log("[✘] ERROR: No account '" + t.username + "' on this server.")
		return 1
	}
	if text.Atoi(t.usernameExists()) < 1 {
		t.log("[✘] ERROR: Account '" + t.username + "' isn't on the destination, transfer it first.")
		return 1
	}
	t.speed = t.quietSpeed()
	src, dst := t.mailRoots()
	return t.syncNewMail(t.domainList(), src, dst)
}

func (t *transferJob) mailSnapshot(domains []string) []string {
	src, _ := t.mailRoots()
	files, _ := t.listMail(src, domains)
	return files
}

func (t *transferJob) setupRemotePodman() {
	ctx := t.context
	// context resolution is dynamic per user uid under podman, nothing to register, ~/.config/containers rides along with the home dir
	if !conf.IsDir("/home/" + ctx + "/.config/containers") {
		t.log("No .config/containers directory for " + ctx + " on source!")
		cli.Exit(1)
	}
	uid := t.ssh("stat -c '%u' /home/" + ctx).NoErr().Str()
	if uid == "" {
		t.log("FATAL ERROR: Failed to get UID for user " + ctx + " on remote server")
		cli.Exit(1)
	}
	t.log("Enabling rootless podman for " + ctx + " on destination ...")
	if !t.ssh("loginctl enable-linger " + ctx).Quiet().OK() {
		t.log("Failed to enable linger for " + ctx)
	}
	// wait for user@uid before systemctl --user, enable-linger returns before it's up
	t.ssh("for i in $(seq 30); do systemctl is-active user@" + uid + ".service >/dev/null 2>&1 && break; sleep 1; done; systemctl --user -M " + ctx + "@ daemon-reload; systemctl --user -M " + ctx + "@ reset-failed podman.socket; systemctl --user -M " + ctx + "@ enable --now podman.socket").Quiet().Run()
	if !t.ssh("systemctl --user -M " + ctx + "@ is-active podman.socket").Quiet().OK() {
		t.log("[!] Warning: podman.socket is not active for " + ctx + " on destination, containers may not start")
	}
	// the OpenPanel container reaches the account's files through its file agent, a destination without the units is left alone
	// before any container starts, the first limits of an account can restart its podman
	limits, err := t.ssh(fmt.Sprintf(`id=$(mariadb --defaults-extra-file=%s -D %s -sN -e "SELECT plan_id FROM users WHERE username='%s'") && opencli plan-apply "$id" %s`, db.ConfigFile, db.Database, t.username, t.username)).Stdin("").Out()
	if err != nil || strings.Contains(limits, "Not applied") {
		t.log("[!] Warning: CPU and RAM limits were not set on " + t.host + ", run there: opencli plan-apply <PLAN_ID> " + t.username)
	}
	t.ssh("[ -f " + fsAgentUnit + " ] && systemctl enable --now openpanel-fsagent@" + ctx + ".socket || true").Quiet().Run()
}

func (t *transferJob) restoreFTP() {
	dir := "/etc/openpanel/ftp/users/" + t.context
	if !conf.IsFile(dir + "/users.list") {
		t.log("No FTP accounts found for context " + t.context + ", skipping FTP restore.")
		return
	}
	t.log("Restoring FTP accounts for " + t.username + " (context: " + t.context + ") ...")
	t.ssh("mkdir -p '" + dir + "'").Run()
	t.rsync(dir+"/", t.remote(dir+"/")).Run()

	// passwords are already hashed in users.list, the gid comes from the remote home in case the uid got remapped
	out, err := t.ssh("bash", "-s").Stdin(bashHeredoc(trFTP, map[string]string{"CONTEXT": t.context})).Combined()
	if out != "" {
		out += "\n"
	}
	t.logpipe(strings.NewReader(out))
	if err == nil {
		t.log("FTP accounts restored for context " + t.context + ".")
	} else {
		t.log(fmt.Sprintf("[!] Warning: FTP restore reported an error for context %s (exit %d)", t.context, sh.Code(err)))
	}
}

func (t *transferJob) syncMail() {
	t.log("Syncing mail data ...")
	dms := "/usr/local/mail/openmail/docker-data/dms/config"
	postfwd := "/usr/local/mail/openmail/postfwd/postfwd.cf"
	var domains []string
	all := sh.Opencli("domains-user", t.username, "--docroot", "--php_version").NoErr().Str()
	if !strings.Contains(all, "No domains found") && all != "" {
		for _, l := range strings.Split(all, "\n") {
			if d := firstWord(l); d != "" {
				domains = append(domains, d)
			}
		}
	}
	if len(domains) > 0 {
		// one alternative per domain, anchored so example.com doesn't also grab blog.example.com
		alt := mailDomainAlt(domains)
		dp := regexp.MustCompile("@(" + alt + ")([|: ]|$)")
		rp := regexp.MustCompile("@(" + alt + ")/")
		tmp, _ := os.MkdirTemp("", "tmp.")
		for _, cf := range []string{"postfix-accounts.cf", "postfix-virtual.cf", "dovecot-quotas.cf", "postfix-receive-access.cf", "postfix-send-access.cf"} {
			grepFile(dms+"/"+cf, tmp+"/"+cf, dp)
		}
		grepFile(dms+"/postfix-regex.cf", tmp+"/postfix-regex.cf", rp)
		wholeAliases(tmp + "/postfix-virtual.cf")
		os.WriteFile(tmp+"/postfwd.cf", nil, 0o666)
		if conf.IsFile(postfwd) {
			os.WriteFile(tmp+"/postfwd.cf", []byte(postfwdFor(postfwd, domains)), 0o666)
		}
		// merge into the destination files instead of overwriting them, other accounts already live there
		t.ssh("mkdir -p " + dms + " /usr/local/mail/openmail/postfwd/ /tmp/mail_import_" + t.username + "/").Run()
		t.rsync(tmp+"/", t.remote("/tmp/mail_import_"+t.username+"/")).Run()
		t.ssh("bash", "-s").Stdin(bashHeredoc(trMail, map[string]string{"USERNAME": t.username, "DMS_CONFIG": dms})).Run()
		// a web only destination keeps its mail server off when the account has no email
		t.startMail = nonEmptyFile(tmp+"/postfix-accounts.cf") || nonEmptyFile(tmp+"/postfix-virtual.cf") || nonEmptyFile(tmp+"/postfix-regex.cf")
		os.RemoveAll(tmp)
	}

	// mail inside the home was copied with it
	if !t.copyMaildirs(domains) {
		cli.Exit(1)
	}
	t.saveMailState(t.mailBefore)
}

func (t *transferJob) containersFile() string {
	return "/tmp/docker_containers_names_" + t.username + ".txt"
}

func (t *transferJob) storeContainers() {
	out := t.containersFile()
	os.WriteFile(out, nil, 0o666)
	if conf.IsFile(podman.ComposeFile(t.context)) {
		t.log("Checking podman context ....")
		names := podman.User(t.context, "ps", "--format", "{{.Names}}").NoErr().Str()
		if names != "" {
			appendFile(out, t.context+": "+strings.TrimSuffix(strings.ReplaceAll(names+"\n", "\n", " "), " ")+"\n")
		} else {
			appendFile(out, t.context+": no containers\n")
		}
	}
	t.rsync(out, t.user+"@"+t.host+":"+out).Run()
}

func (t *transferJob) restoreContainers() {
	for _, l := range readLines(t.containersFile()) {
		ctx, containers, _ := strings.Cut(l, ":")
		ctx = text.Xargs(ctx)
		if ctx == "" || strings.Contains(containers, "no containers") {
			t.log("No containers running for user")
			continue
		}
		t.log("Starting containers inside podman context on remote server ...")
		t.remoteCompose("podman-compose up -d " + containers)
	}
}

func (t *transferJob) startServicesThere() {
	t.log("Reloading services on " + t.host + " server ...")
	t.ssh(remoteUp("/root", "openpanel:openpanel", "openpanel_dns:bind9", "caddy:caddy") + "podman exec caddy caddy reload --config /etc/caddy/Caddyfile >/dev/null 2>&1").Run()
}

func (t *transferJob) restartServicesOnTarget() {
	t.ssh("systemctl restart admin >/dev/null 2>&1").Run()
	if t.startMail {
		t.log("Reloading mailserver and webmail on " + t.host + " server ...")
		t.ssh(remoteUp("/usr/local/mail/openmail", "openadmin_mailserver:mailserver") +
			"podman ps --format '{{.Names}}' | grep -qE '^openadmin_(roundcube|golub)$' || " + remoteUp("/usr/local/mail/openmail", "openadmin_roundcube:roundcube")).Run()
	}
}

// what got moved, shown on the destination under the user_transfer notification
func (t *transferJob) notifyDestination() {
	var list []string
	for _, l := range text.Lines(sh.Opencli("domains-user", t.username).NoErr().Str()) {
		if strings.Contains(l, "No domains found") {
			continue
		}
		if f := text.Field(l, 1); f != "" {
			list = append(list, f)
		}
	}
	sites, _ := db.Cmd("SELECT COUNT(*) FROM sites s JOIN domains d ON s.domain_id=d.domain_id JOIN users u ON d.user_id=u.id WHERE u.username='"+t.username+"';", "-N", "-s").NoErr().Out()
	mails := "0"
	accounts := "/usr/local/mail/openmail/docker-data/dms/config/postfix-accounts.cf"
	if len(list) > 0 && conf.IsFile(accounts) {
		mails = strconv.Itoa(len(grepLines(accounts, regexp.MustCompile("@("+mailDomainAlt(list)+`)\|`))))
	}
	ftps := ""
	if usersList := "/etc/openpanel/ftp/users/" + t.context + "/users.list"; conf.IsFile(usersList) {
		ftps = strconv.Itoa(len(grepLines(usersList, regexp.MustCompile(`\|`))))
	}
	containers := 0
	for _, l := range text.Lines(conf.Read(t.containersFile())) {
		_, c, _ := strings.Cut(l, ":")
		containers += len(strings.Fields(c))
	}
	or := func(s, d string) string {
		if s == "" {
			return d
		}
		return s
	}
	elapsed := int64(time.Since(t.start) / time.Second)
	from := or(t.currentIP, "another server")
	title := "User " + t.username + " transferred from " + from
	msg := fmt.Sprintf("Account %s was transferred from %s in %dm %ds. Domains: %d. Websites: %s. Email accounts: %s. FTP accounts: %s. Containers started: %d.", t.username, from, elapsed/60, elapsed%60, len(list), or(sites, "0"), mails, or(ftps, "0"), containers)
	if t.live {
		msg += " Live transfer: the account was suspended on the source server and DNS points here."
	}
	t.ssh("nohup opencli sentinel --action=user_transfer --title=" + bashQuote(title) + " --message=" + bashQuote(msg) + " >/dev/null 2>&1 &").Stdin("").Run()
}
