// ##############################################################################
// Script Name: internal/backupsv2/sources.go
// Description: Collects what goes into a backup: database dumps, config files and the folders to mount.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 01.01.2027
// Last Modified: 01.01.2027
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

package backupsv2

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/backups"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/podman"
	"opencli/internal/tenantfs"
)

type DBInfo struct {
	Name   string `json:"name"`
	Engine string `json:"engine"`
	Bytes  int64  `json:"bytes"`
}

type MailInfo struct {
	Name     string `json:"name"`
	Bytes    int64  `json:"bytes"`
	Messages int    `json:"messages"`
}

// Meta is stored in every backup as meta.json, so a list can be made without this server's own files
type Meta struct {
	Format    int        `json:"format"`
	Account   string     `json:"account"`
	Types     []string   `json:"types"`
	Databases []DBInfo   `json:"databases"`
	Mailboxes []MailInfo `json:"mailboxes"`
	Domains   []string   `json:"domains"`
	Failed    []string   `json:"failed"`
	Exclude   []string   `json:"exclude"`
	IExclude  []string   `json:"iexclude"`
	Regexp    string     `json:"exclude_regexp"`
}

// reserve is the disk space a dump never uses up
const reserve = 1 << 30

var errDiskFull = errors.New("there is not enough free disk space on this server")

// guarded stops a dump before it fills the disk, the account's own database decides how long it is
type guarded struct {
	f    *os.File
	left int64
}

func freeBytes(dir string) int64 {
	var s syscall.Statfs_t
	if syscall.Statfs(dir, &s) != nil {
		return 0
	}
	return int64(s.Bavail) * s.Bsize
}

func (g *guarded) Write(p []byte) (int, error) {
	if g.left < int64(len(p)) {
		if g.left = min(freeBytes(filepath.Dir(g.f.Name()))-reserve, 256<<20); g.left < int64(len(p)) {
			return 0, errDiskFull
		}
	}
	n, err := g.f.Write(p)
	g.left -= int64(n)
	return n, err
}

func writeGuarded(p string, fill func(io.Writer) error) (int64, error) {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return 0, err
	}
	g := &guarded{f: f}
	err = fill(g)
	st, _ := f.Stat()
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(p)
		return 0, err
	}
	return st.Size(), nil
}

// dbExec is swapped in tests
var dbExec = func(ctx, svc string, stdin io.Reader, stdout io.Writer, args ...string) error {
	pre := []string{"exec", svc}
	if stdin != nil {
		pre = []string{"exec", "-i", svc}
	}
	var errText tail
	c := podman.Ctx(ctx, append(pre, args...)...).Stdout(stdout).Stderr(&errText).Timeout(12 * time.Hour)
	if stdin != nil {
		c = c.StdinReader(stdin)
	}
	if err := c.Run(); err != nil {
		return errors.New(errorLine(errText.String(), err.Error()))
	}
	return nil
}

// stopWriter ends a long dump when the run is cancelled
type stopWriter struct {
	io.Writer
	j *Job
}

func (w stopWriter) Write(p []byte) (int, error) {
	if w.j.cancelled() {
		return 0, ErrCancelled
	}
	return w.Writer.Write(p)
}

func errorLine(s, or string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(strings.ToLower(lines[i]), "error") {
			return strings.TrimSpace(lines[i])
		}
	}
	return lastLine(s, or)
}

func clients(svc string) (client, dump string) {
	if svc == "mariadb" {
		return "mariadb", "mariadb-dump"
	}
	return "mysql", "mysqldump"
}

var systemDBs = []string{"information_schema", "performance_schema", "mysql", "sys", "phpmyadmin", "#innodb_redo", "#innodb_temp"}

func listDBs(ctx, svc string) ([]string, error) {
	var out bytes.Buffer
	var err error
	if svc == "postgres" {
		err = dbExec(ctx, svc, nil, &out, "psql", "-U", "postgres", "-d", "postgres", "-X", "-A", "-t", "-c", "SELECT datname FROM pg_database WHERE NOT datistemplate AND datname <> 'postgres' ORDER BY datname;")
	} else {
		client, _ := clients(svc)
		err = dbExec(ctx, svc, nil, &out, client, "-N", "-B", "-e", "SHOW DATABASES;")
	}
	var names []string
	for _, n := range strings.Split(out.String(), "\n") {
		if n = strings.TrimRight(n, "\r"); n != "" && (svc == "postgres" || !slices.Contains(systemDBs, n)) {
			names = append(names, n)
		}
	}
	return names, err
}

func dumpDB(ctx, svc, name string, w io.Writer) error {
	if svc == "postgres" {
		args := []string{"pg_dump", "-U", "postgres"}
		// newer versions put a random key in every dump, so it would never be the same twice
		var help bytes.Buffer
		if dbExec(ctx, svc, nil, &help, "pg_dump", "--help") == nil && strings.Contains(help.String(), "--restrict-key") {
			args = append(args, "--restrict-key=openpanel")
		}
		return dbExec(ctx, svc, nil, w, append(args, "--dbname="+pgConn(name))...)
	}
	_, dump := clients(svc)
	args := []string{dump, "--single-transaction", "--quick", "--skip-dump-date", "--routines", "--triggers", "--events"}
	if svc == "mysql" {
		// the same server refuses GTID_PURGED when the dump comes back
		args = append(args, "--set-gtid-purged=OFF")
	}
	return dbExec(ctx, svc, nil, w, append(args, "--", name)...)
}

// pgConn keeps a name with = in it from being read as a connection string
func pgConn(name string) string {
	return "dbname='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(name) + "'"
}

func engineOf(svc string) string {
	if svc == "postgres" {
		return "postgres"
	}
	return "mysql"
}

// fileName is how a database is called inside the backup
func fileName(engine, name string) (string, error) {
	if name == "" || strings.ContainsAny(name, "/\x00\n\r") || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("the database name %q can't be used as a file name", name)
	}
	return engine + "/" + name + ".sql", nil
}

// stoppedDB tells if a database service that isn't running still has somebody's databases
func stoppedDB(ctx, svc string) bool {
	vol := map[string]string{"mysql": "mysql_data", "mariadb": "mysql_data", "postgres": "pg_data"}[svc]
	dir := tenantfs.Volume(ctx, vol)
	if svc == "postgres" {
		for _, base := range []string{dir + "/base", dir + "/data/base"} {
			ents, _ := os.ReadDir(base)
			for _, e := range ents {
				if n, err := strconv.Atoi(e.Name()); err == nil && n >= 16384 {
					return true
				}
			}
		}
		return false
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if e.IsDir() && !slices.Contains(systemDBs, e.Name()) && !strings.HasPrefix(e.Name(), ".") && !strings.HasPrefix(e.Name(), "#") {
			return true
		}
	}
	return false
}

// dbServices is the account's database services, startDB and isRunning are swapped in tests
var (
	isRunning  = podman.CtxIsRunning
	hasStopped = stoppedDB
	startDB    = func(ctx, svc string) error {
		if err := podman.Ctx(ctx, "start", svc).Quiet().Run(); err != nil {
			return errors.New("it could not be started")
		}
		return waitDB(ctx, svc)
	}
	stopDB = func(ctx, svc string) { podman.Ctx(ctx, "stop", svc).Quiet().Run() }
)

// dbWait is how long a database gets to answer after a start, shorter in tests
var dbWait = time.Minute

func waitDB(ctx, svc string) error {
	var err error
	for end := time.Now().Add(dbWait); ; time.Sleep(time.Second) {
		if _, err = listDBs(ctx, svc); err == nil {
			return nil
		}
		if time.Now().After(end) {
			return fmt.Errorf("it does not answer: %w", err)
		}
	}
}

// mysqlService is the one of the two the account uses, they share a volume so the other must stay off
func mysqlService(ctx string) string {
	if conf.Env("/home/"+ctx+"/.env", "MYSQL_TYPE") == "mariadb" {
		return "mariadb"
	}
	return "mysql"
}

// AccountData saves what a deleted account is made again from. It is set by useracct, which can't be imported here
var AccountData func(ctx, dir string) error

var (
	systemUsers = "'root','mysql','mariadb.sys','mysql.sys','mysql.session','mysql.infoschema'"
	pgSystemRe  = regexp.MustCompile(`^(?:CREATE|ALTER) ROLE postgres\b`)
)

// dumpUsers writes the database users with their password hashes and rights
func dumpUsers(ctx, svc string, w io.Writer) error {
	var out bytes.Buffer
	if svc == "postgres" {
		if err := dbExec(ctx, svc, nil, &out, "pg_dumpall", "-U", "postgres", "--roles-only"); err != nil {
			return err
		}
		for _, l := range strings.Split(out.String(), "\n") {
			if l != "" && !strings.HasPrefix(l, "--") && !strings.HasPrefix(l, `\`) && !pgSystemRe.MatchString(l) {
				fmt.Fprintln(w, l)
			}
		}
		return nil
	}
	client, _ := clients(svc)
	set := ""
	if svc == "mysql" {
		// the hashes of MySQL 8 have bytes that don't survive as text
		set = "SET SESSION print_identified_with_as_hex=1; "
	}
	if err := dbExec(ctx, svc, nil, &out, client, "-N", "-B", "-r", "-e", "SELECT CONCAT(QUOTE(User),'@',QUOTE(Host)) FROM mysql.user WHERE User <> '' AND User NOT IN ("+systemUsers+")"); err != nil {
		return err
	}
	for _, u := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if u == "" {
			continue
		}
		var said bytes.Buffer
		if err := dbExec(ctx, svc, nil, &said, client, "-N", "-B", "-r", "-e", set+"SHOW CREATE USER "+u+"; SHOW GRANTS FOR "+u); err != nil {
			// a role or a user that was just dropped
			continue
		}
		for _, l := range strings.Split(strings.TrimSpace(said.String()), "\n") {
			if rest, ok := strings.CutPrefix(l, "CREATE USER "); ok {
				l = "CREATE USER IF NOT EXISTS " + rest
			}
			fmt.Fprintln(w, l+";")
		}
	}
	return nil
}

// usersFile is where the users of one engine are in a backup
func usersFile(engine string) string { return accountPath + "/dbusers." + engine + ".sql" }

// dumpAll dumps every database, one that fails doesn't stop the others but the run is not a good backup then
func (j *Job) dumpAll(work string, m *Meta) {
	for _, svc := range []string{mysqlService(j.Ctx), "postgres"} {
		if !isRunning(j.Ctx, svc) {
			if !hasStopped(j.Ctx, svc) {
				continue
			}
			j.Say("Starting %s, it is off and has databases", svc)
			if err := startDB(j.Ctx, svc); err != nil {
				j.Say("ERROR: %s: %v", svc, err)
				m.Failed = append(m.Failed, svc)
				continue
			}
			defer stopDB(j.Ctx, svc)
		} else if err := waitDB(j.Ctx, svc); err != nil {
			j.Say("ERROR: %s: %v", svc, err)
			m.Failed = append(m.Failed, svc)
			continue
		}
		names, err := listDBs(j.Ctx, svc)
		if err != nil {
			j.Say("ERROR: could not list the %s databases: %v", svc, err)
			m.Failed = append(m.Failed, svc)
			continue
		}
		if conf.IsDir(work + accountPath) {
			if _, err := writeGuarded(work+usersFile(engineOf(svc)), func(w io.Writer) error { return dumpUsers(j.Ctx, svc, w) }); err != nil {
				j.Say("ERROR: could not save the %s users: %v", svc, err)
				m.Failed = append(m.Failed, svc+" users")
			}
		}
		for _, n := range names {
			if j.cancelled() {
				return
			}
			j.step("database "+n, 0)
			file, err := fileName(engineOf(svc), n)
			var size int64
			if err == nil {
				size, err = writeGuarded(work+"/"+file, func(w io.Writer) error { return dumpDB(j.Ctx, svc, n, stopWriter{w, j}) })
			}
			if err != nil {
				j.Say("ERROR: dump of database %s failed: %v", n, err)
				m.Failed = append(m.Failed, n)
				continue
			}
			m.Databases = append(m.Databases, DBInfo{n, engineOf(svc), size})
		}
	}
}

// domainsOf is swapped in tests
var domainsOf = func(ctx string) ([]string, error) {
	out, err := db.Query("SELECT d.domain_url FROM domains d JOIN users u ON u.id = d.user_id WHERE u.server = '" + db.Escape(ctx) + "' ORDER BY d.domain_url")
	if err != nil {
		return nil, errors.New("could not read the account's domains")
	}
	var names []string
	for _, r := range db.Split(out) {
		if len(r) > 0 && domainRe.MatchString(r[0]) {
			names = append(names, strings.ToLower(r[0]))
		}
	}
	return names, nil
}

var (
	domainRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,252}$`)
	zonesDir = "/etc/bind/zones"
	homes    = "/home"
	mailDir  = backups.MailDir
)

// pin binds a folder to one only root can touch and returns that. The account owns its home and could swap the folder for a link before podman mounts it
func (j *Job) pin(root, dir string) (string, error) {
	r, err := tenantfs.OpenDir(root, dir)
	if err != nil {
		return "", err
	}
	defer r.Close()
	f, err := r.Open(".")
	if err != nil {
		return "", err
	}
	defer f.Close()
	target := fmt.Sprintf("%s/%s/%d", bindRoot, j.Ctx, len(j.binds))
	if err := os.MkdirAll(target, 0o700); err != nil {
		return "", err
	}
	if err := bindMount(f, target); err != nil {
		return "", fmt.Errorf("could not open the folder for the backup: %w", err)
	}
	j.binds = append(j.binds, target)
	return target, nil
}

var (
	bindRoot = "/run/openpanel-backups"
	// swapped in tests, they don't run as root
	bindMount = func(f *os.File, target string) error {
		return syscall.Mount(fmt.Sprintf("/proc/self/fd/%d", f.Fd()), target, "", syscall.MS_BIND, "")
	}
	unbind = func(target string) { syscall.Unmount(target, syscall.MNT_DETACH) }
)

// release takes the folders off again. Only empty folders are removed, if an unmount failed the account's files are still in there
func (j *Job) release() {
	dir := bindRoot + "/" + j.Ctx
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		unbind(dir + "/" + e.Name())
		os.Remove(dir + "/" + e.Name())
	}
	os.Remove(dir)
	j.binds = nil
}

func (j *Job) volume(name string) (string, error) {
	home := homes + "/" + j.Ctx
	return j.pin(home, home+"/docker-data/volumes/"+j.Ctx+"_"+name+"/_data")
}

// mailPath is a domain's mail folder, a link there could be the account's own work
func (j *Job) mailPath(domain string) (string, bool) {
	dir := mailDir(j.Ctx, domain)
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return "", false
	}
	root := filepath.Dir(dir)
	if home := homes + "/" + j.Ctx; strings.HasPrefix(dir, home+"/") {
		root = home
	}
	src, err := j.pin(root, dir)
	return src, err == nil
}

func mailboxes(dir, domain string) []MailInfo {
	var out []MailInfo
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		m := MailInfo{Name: e.Name() + "@" + domain}
		filepath.WalkDir(dir+"/"+e.Name(), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if st, err := d.Info(); err == nil && st.Mode().IsRegular() {
				m.Bytes += st.Size()
				if b := filepath.Base(filepath.Dir(p)); b == "cur" || b == "new" {
					m.Messages++
				}
			}
			return nil
		})
		out = append(out, m)
	}
	return out
}

// collect fills work with everything that isn't mounted and returns the mounts for the rest
func (j *Job) collect(work string) (Meta, []string, error) {
	in := j.Config.Include
	m := Meta{Format: 1, Account: j.Ctx, Types: []string{}, Databases: []DBInfo{}, Mailboxes: []MailInfo{}, Failed: []string{},
		Exclude: j.Config.Exclude, IExclude: j.Config.IExclude, Regexp: j.Config.ExcludeRegexp}
	for _, d := range []string{"html", "mysql", "postgres", "emails", "vhosts", "dns"} {
		if err := os.MkdirAll(work+"/"+d, 0o700); err != nil {
			return m, nil, err
		}
	}
	var err error
	if m.Domains, err = domainsOf(j.Ctx); err != nil {
		return m, nil, err
	}
	mounts := []string{work + ":/backup:ro"}
	add := func(kind string, found bool) {
		if found {
			m.Types = append(m.Types, kind)
		}
	}
	if in.Files {
		src, err := j.volume("html_data")
		if err != nil {
			return m, nil, fmt.Errorf("the website files were not found: %w", err)
		}
		mounts = append(mounts, src+":/backup/html:ro")
		add("files", true)
	}
	if in.Vhosts {
		if src, err := j.volume("webserver_data"); err == nil {
			mounts = append(mounts, src+":/backup/vhosts:ro")
			add("vhosts", true)
		}
	}
	if in.Emails {
		for _, d := range m.Domains {
			if src, ok := j.mailPath(d); ok {
				if err := os.MkdirAll(work+"/emails/"+d, 0o700); err != nil {
					return m, nil, err
				}
				mounts = append(mounts, src+":/backup/emails/"+d+":ro")
				m.Mailboxes = append(m.Mailboxes, mailboxes(src, d)...)
			}
		}
		add("emails", len(m.Mailboxes) > 0)
	}
	if in.DNS {
		n := 0
		for _, d := range m.Domains {
			if b, err := os.ReadFile(zonesDir + "/" + d + ".zone"); err == nil {
				if err := os.WriteFile(work+"/dns/"+d+".zone", b, 0o600); err != nil {
					return m, nil, err
				}
				n++
			}
		}
		add("dns", n > 0)
	}
	if in.Crons {
		if b, err := tenantfs.Read(homes+"/"+j.Ctx, homes+"/"+j.Ctx+"/crons.ini"); err == nil {
			if err := os.WriteFile(work+"/crons.ini", b, 0o600); err != nil {
				return m, nil, err
			}
			add("crons", true)
		}
	}
	if AccountData != nil {
		j.step("account", 0)
		if err := os.Mkdir(work+accountPath, 0o700); err != nil {
			return m, nil, err
		}
		if err := AccountData(j.Ctx, work+accountPath); err != nil {
			return m, nil, fmt.Errorf("the account's own data could not be saved: %w", err)
		}
	}
	if in.Databases {
		j.dumpAll(work, &m)
		add("databases", len(m.Databases) > 0)
	}
	return m, mounts, writeJSON(work+"/meta.json", m)
}
