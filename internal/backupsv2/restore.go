// ##############################################################################
// Script Name: internal/backupsv2/restore.go
// Description: Puts things from a backup back into an account, or hands them over as a download.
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
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/dnszone"
	"opencli/internal/podman"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
)

// RestoreKinds is the order everything comes back in
var RestoreKinds = []string{"files", "vhosts", "database", "mailbox", "dns", "crons"}

// Restore puts items of one kind back, no items means all of them
func (j *Job) Restore(s Snapshot, kind string, items []string, exact bool) (done int, err error) {
	if kind == "all" {
		if len(items) > 0 {
			return 0, errors.New("everything is restored at once, leave the items out")
		}
		var failed []string
		var list []error
		for _, k := range RestoreKinds {
			n, err := j.Restore(s, k, nil, exact)
			done += n
			if errors.Is(err, ErrCancelled) {
				return done, err
			}
			if err != nil {
				j.Say("ERROR: %s: %v", k, err)
				failed, list = append(failed, k+": "+err.Error()), append(list, err)
			}
		}
		if len(failed) > 0 {
			return done, severalErrors{strings.Join(failed, "; "), list}
		}
		return done, nil
	}
	switch kind {
	case "files":
		return j.restoreFiles(s, items, exact)
	case "database":
		return j.restoreDatabases(s, items)
	case "mailbox":
		return j.restoreMailboxes(s, items, exact)
	case "dns", "vhosts":
		return j.restoreConfigs(s, kind, items)
	case "crons":
		return j.restoreCrons(s)
	}
	return 0, fmt.Errorf("unknown type %q", kind)
}

// globEscape takes the meaning out of characters restic reads as a pattern
var globEscape = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

// tree restores one folder of a backup over the same folder in the container, where a link can't lead to the rest of the server
func (j *Job) tree(s Snapshot, mount, dir string, exact bool, excludes []string) error {
	if j.cancelled() {
		return ErrCancelled
	}
	args := []string{"restore", s.ID + ":/backup" + dir, "--target", "/backup" + dir, "--json"}
	if exact {
		args = append(append(args, "--delete"), excludes...)
	}
	_, err := j.restic(call{mounts: []string{mount}, stdout: j.progress("restore "+dir, nil)}, args...)
	return err
}

func (j *Job) restoreFiles(s Snapshot, items []string, exact bool) (int, error) {
	if !slices.Contains(s.Types, "files") {
		return 0, j.missing(items, "website files")
	}
	src, err := j.volume("html_data")
	if err != nil {
		return 0, fmt.Errorf("the website folder was not found: %w", err)
	}
	if len(items) == 0 {
		items = []string{"/html"}
	}
	var dirs, files []string
	for _, it := range items {
		p, err := cleanPath(it)
		if err != nil {
			return 0, err
		}
		if p != "/html" && !strings.HasPrefix(p, "/html/") {
			return 0, fmt.Errorf("%s is not a website file", it)
		}
		e, err := lookup(j.Ctx, s.ID, p)
		if err != nil {
			return 0, err
		}
		if e.Dir {
			dirs = append(dirs, p)
		} else {
			files = append(files, p)
		}
	}
	mount := src + ":/backup/html"
	for _, d := range dirs {
		var ex []string
		if exact {
			if ex, err = j.keepExcluded(s, src, strings.TrimPrefix(d, "/html")); err != nil {
				return 0, err
			}
		}
		if err := j.tree(s, mount, d, exact, ex); err != nil {
			return 0, err
		}
	}
	if len(files) > 0 {
		args := []string{"restore", s.ID + ":/backup/html", "--target", "/backup/html", "--json"}
		for _, f := range files {
			args = append(args, "--include="+globEscape.Replace(strings.TrimPrefix(f, "/html")))
		}
		if _, err := j.restic(call{mounts: []string{mount}, stdout: j.progress("restore files", nil)}, args...); err != nil {
			return 0, err
		}
	}
	return len(items), nil
}

// keepExcluded are the flags that save files which were never in the backup from --delete, dir is under the website folder
func (j *Job) keepExcluded(s Snapshot, src, dir string) ([]string, error) {
	var m Meta
	if err := readJSON(metaFile(j.Ctx, s.ID), &m); err != nil {
		return nil, ErrNoIndex
	}
	var out []string
	for _, p := range m.Exclude {
		if p, ok := under(p, dir); ok {
			out = append(out, "--exclude="+p)
		}
	}
	for _, p := range m.IExclude {
		if p, ok := under(p, dir); ok {
			out = append(out, "--iexclude="+p)
		}
	}
	if m.Regexp == "" {
		return out, nil
	}
	re, err := regexp.Compile(m.Regexp)
	if err != nil {
		return nil, err
	}
	// a name that can't go into a list would be deleted, so those go as arguments
	root, err := tenantfs.Resolve(src, src+dir)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	n := 0
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(p, root)
		if re.MatchString("/backup/html" + dir + rel) {
			n += len(rel)
			out = append(out, "--exclude="+globEscape.Replace(rel))
		}
		return nil
	})
	// the kernel takes about 2 MB of arguments
	if n > 1<<20 {
		return nil, errors.New("too many files in the folder were left out of the backup, restore a smaller folder or overwrite instead")
	}
	return out, err
}

// under is a pattern for the website folder as it reads from inside dir, false when it can't match there
func under(p, dir string) (string, bool) {
	if !strings.HasPrefix(p, "/") {
		return p, true
	}
	want, have := strings.Split(strings.Trim(p, "/"), "/"), strings.Split(strings.Trim(dir, "/"), "/")
	if dir == "" || dir == "/" {
		return p, true
	}
	for i, h := range have {
		if i >= len(want) {
			return "", false
		}
		if want[i] == "**" {
			return strings.Join(want[i:], "/"), true
		}
		if ok, err := path.Match(want[i], h); err != nil || !ok {
			return "", false
		}
	}
	if len(want) == len(have) {
		return "", false
	}
	return "/" + strings.Join(want[len(have):], "/"), true
}

func (j *Job) missing(items []string, what string) error {
	if len(items) == 0 {
		return nil
	}
	return fmt.Errorf("there are no %s in this backup", what)
}

func (j *Job) restoreMailboxes(s Snapshot, items []string, exact bool) (int, error) {
	if len(items) == 0 {
		for _, m := range s.Mailboxes {
			items = append(items, m.Name)
		}
	}
	mine, err := domainsOf(j.Ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	var failed []string
	for _, it := range items {
		if !slices.ContainsFunc(s.Mailboxes, func(m MailInfo) bool { return m.Name == it }) {
			return n, fmt.Errorf("mailbox %s is not in this backup", it)
		}
		box, domain, _ := strings.Cut(it, "@")
		if !slices.Contains(mine, domain) {
			failed = append(failed, it+" (the domain is not on this account)")
			continue
		}
		src, ok := j.mailPath(domain)
		if !ok || box == "" || strings.ContainsAny(box, "/:") || box == ".." {
			failed = append(failed, it+" (the domain has no mail folder)")
			continue
		}
		if err := j.tree(s, src+":/backup/emails/"+domain, "/emails/"+domain+"/"+box, exact, nil); err != nil {
			return n, err
		}
		n++
	}
	if len(failed) > 0 {
		return n, errors.New("not restored: " + strings.Join(failed, ", "))
	}
	return n, nil
}

// fetch streams one file of a backup
func (j *Job) fetch(c call, s Snapshot, p string, w io.Writer) error {
	c.stdout = w
	_, err := j.restic(c, "dump", "--no-lock", s.ID, "/backup"+p)
	return err
}

func (j *Job) restoreDatabases(s Snapshot, items []string) (int, error) {
	var want []DBInfo
	if len(items) == 0 {
		want = s.Databases
	}
	for _, it := range items {
		// postgres:name when both engines have that name
		engine, name, ok := strings.Cut(it, ":")
		if !ok || (engine != "mysql" && engine != "postgres") {
			engine, name = "", it
		}
		found := []DBInfo{}
		for _, d := range s.Databases {
			if d.Name == name && (engine == "" || engine == d.Engine) {
				found = append(found, d)
			}
		}
		switch len(found) {
		case 0:
			return 0, fmt.Errorf("database %s is not in this backup", it)
		case 1:
			want = append(want, found[0])
		default:
			return 0, fmt.Errorf("database %s is in both MySQL and PostgreSQL, ask for mysql:%s or postgres:%s", name, name, name)
		}
	}
	if len(want) == 0 {
		return 0, nil
	}
	work, err := j.workDir()
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(work)
	n := 0
	for _, d := range want {
		if j.cancelled() {
			return n, ErrCancelled
		}
		if err := j.restoreDB(s, d, work); err != nil {
			return n, fmt.Errorf("database %s: %w", d.Name, err)
		}
		n++
		j.Say("Database %s restored", d.Name)
	}
	return n, nil
}

// restoreDB downloads the dump and saves the current database before it touches anything
func (j *Job) restoreDB(s Snapshot, d DBInfo, work string) error {
	svc := "postgres"
	if d.Engine != "postgres" {
		svc = mysqlService(j.Ctx)
	}
	j.step("database "+d.Name, 0)
	file, err := fileName(d.Engine, d.Name)
	if err != nil {
		return err
	}
	if !isRunning(j.Ctx, svc) {
		if err := startDB(j.Ctx, svc); err != nil {
			return fmt.Errorf("%s is not running: %w", svc, err)
		}
	} else if err := waitDB(j.Ctx, svc); err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	dump, before := work+"/new.sql", work+"/before.sql"
	size, err := writeGuarded(dump, func(w io.Writer) error { return j.fetch(call{}, s, "/"+file, w) })
	if err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	if size != d.Bytes {
		return errors.New("the dump in the backup is not complete, nothing was changed")
	}
	names, err := listDBs(j.Ctx, svc)
	if err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	exists := slices.Contains(names, d.Name)
	if exists {
		if _, err := writeGuarded(before, func(w io.Writer) error { return dumpDB(j.Ctx, svc, d.Name, w) }); err != nil {
			return fmt.Errorf("its current state could not be saved, nothing was changed: %w", err)
		}
	}
	err = importDB(j.Ctx, svc, d.Name, dump)
	if err == nil {
		os.Remove(dump)
		os.Remove(before)
		return nil
	}
	if !exists {
		return err
	}
	if back := importDB(j.Ctx, svc, d.Name, before); back != nil {
		kept := accountState(j.Ctx) + "/" + time.Now().Format("20060102-150405") + "-before-restore.sql"
		os.Rename(before, kept)
		return fmt.Errorf("%w; putting it back also failed (%v), its copy is in %s", err, back, kept)
	}
	return fmt.Errorf("%w; the database was put back as it was", err)
}

func importDB(ctx, svc, name, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	if svc == "postgres" {
		q := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		if err := dbExec(ctx, svc, nil, io.Discard, "psql", "-U", "postgres", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-d", "postgres", "-c", "DROP DATABASE IF EXISTS "+q+" WITH (FORCE)", "-c", "CREATE DATABASE "+q); err != nil {
			return err
		}
		return dbExec(ctx, svc, f, io.Discard, "psql", "-U", "postgres", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-d", pgConn(name))
	}
	client, _ := clients(svc)
	q := "`" + strings.ReplaceAll(name, "`", "``") + "`"
	if err := dbExec(ctx, svc, nil, io.Discard, client, "-e", "DROP DATABASE IF EXISTS "+q+"; CREATE DATABASE "+q); err != nil {
		return err
	}
	return dbExec(ctx, svc, f, io.Discard, client, "--database="+name)
}

// small reads a config file out of a backup, none of them is anywhere near a megabyte
func (j *Job) small(s Snapshot, p string) ([]byte, error) {
	e, err := lookup(j.Ctx, s.ID, p)
	if err != nil {
		return nil, err
	}
	if e.Dir || e.Bytes > 1<<20 {
		return nil, fmt.Errorf("%s is not a config file", p)
	}
	var b bytes.Buffer
	err = j.fetch(call{}, s, p, &b)
	return b.Bytes(), err
}

var (
	cronForbidden = regexp.MustCompile(`(?i)\bimage\s*=|\bnetwork\s*=|\bjob-run|\bjob-local|\bjob-service-run`)
	vhostPHP      = regexp.MustCompile(`php-fpm-(\d+\.\d+)`)
	caddyDomains  = "/etc/openpanel/caddy/domains"
)

// zoneText is a zone file bind can load without reading or making anything else
func zoneText(b []byte) (string, error) {
	text := strings.ReplaceAll(string(b), "\r\n", "\n")
	if strings.ContainsRune(text, '\r') {
		return "", errors.New("the zone has line breaks that are not allowed")
	}
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "$") {
			if d := strings.ToUpper(strings.Fields(l)[0]); d != "$TTL" && d != "$ORIGIN" {
				return "", fmt.Errorf("the zone uses %s, which is not allowed", d)
			}
		}
	}
	return text, nil
}

func (j *Job) restoreConfigs(s Snapshot, kind string, items []string) (int, error) {
	ext := map[string]string{"dns": ".zone", "vhosts": ".conf"}[kind]
	mine, err := domainsOf(j.Ctx)
	if err != nil {
		return 0, err
	}
	all := len(items) == 0
	if all {
		if !slices.Contains(s.Types, kind) {
			return 0, nil
		}
		l, err := List(j.Ctx, s.ID, "/"+kind)
		if err != nil {
			return 0, err
		}
		for _, f := range l.Files {
			if d, ok := strings.CutSuffix(f.Name, ext); ok && slices.Contains(mine, d) {
				items = append(items, d)
			}
		}
	}
	var done, skipped []string
	for _, it := range items {
		d := strings.ToLower(strings.TrimSuffix(it, ext))
		if !domainRe.MatchString(d) || !slices.Contains(mine, d) {
			return len(done), fmt.Errorf("%s is not a domain of this account", it)
		}
		// a suspended domain serves its own page until it is unsuspended
		if kind == "vhosts" && strings.Contains(conf.Read(caddyDomains+"/"+d+".conf"), "suspended_domain.html") {
			skipped = append(skipped, d+" (suspended)")
			continue
		}
		b, err := j.small(s, "/"+kind+"/"+d+ext)
		if err == nil {
			if kind == "dns" {
				err = putZone(d, b)
			} else {
				err = putVhost(j.Ctx, d, b)
			}
		}
		if err != nil {
			if !all {
				return len(done), fmt.Errorf("%s: %w", d, err)
			}
			skipped = append(skipped, d+" ("+err.Error()+")")
			continue
		}
		done = append(done, d)
	}
	if len(done) > 0 {
		applyConfigs(j.Ctx, kind, done)
	}
	if len(skipped) > 0 {
		return len(done), errors.New("not restored: " + strings.Join(skipped, ", "))
	}
	return len(done), nil
}

func putZone(domain string, b []byte) error {
	text, err := zoneText(b)
	if err != nil {
		return err
	}
	p := zonesDir + "/" + domain + ".zone"
	if st, err := os.Lstat(p); err != nil || !st.Mode().IsRegular() {
		return errors.New("the domain has no zone on this server")
	}
	return conf.WriteInPlaceOwned(p, dnszone.BumpSerial(text, time.Now()))
}

func putVhost(ctx, domain string, b []byte) error {
	home := homes + "/" + ctx
	return tenantfs.Edit(home, home+"/docker-data/volumes/"+ctx+"_webserver_data/_data/"+domain+".conf", func([]byte) ([]byte, error) { return b, nil })
}

// applyConfigs is swapped in tests
var applyConfigs = func(ctx, kind string, domains []string) {
	if kind == "dns" {
		for _, d := range domains {
			sh.C("podman", "exec", "openpanel_dns", "rndc", "reload", d).Quiet().Run()
		}
		return
	}
	for _, d := range domains {
		b, err := tenantfs.Read(homes+"/"+ctx, tenantfs.Volume(ctx, "webserver_data")+"/"+d+".conf")
		if m := vhostPHP.FindSubmatch(b); err == nil && m != nil {
			sh.Opencli("php-domain", d, "--update", string(m[1])).Quiet().Run()
		}
	}
	if ws := conf.Env("/home/"+ctx+"/.env", "WEB_SERVER"); ws != "" && podman.CtxIsRunning(ctx, ws) {
		podman.ReloadWebserver(ctx, ws)
	}
}

func (j *Job) restoreCrons(s Snapshot) (int, error) {
	if !slices.Contains(s.Types, "crons") {
		return 0, nil
	}
	b, err := j.small(s, "/crons.ini")
	if err != nil {
		return 0, err
	}
	if cronForbidden.Match(b) {
		return 0, errors.New("the cron jobs in the backup use options that are not allowed")
	}
	// over the same file, the cron container has it mounted
	if err := conf.WriteInPlaceOwned(homes+"/"+j.Ctx+"/crons.ini", string(b)); err != nil {
		return 0, err
	}
	if isRunning(j.Ctx, "cron") {
		podman.Ctx(j.Ctx, "restart", "cron").Quiet().Run()
	}
	return 1, nil
}

// Download writes one item to w: a file as it is, a folder or mailbox as tar.gz
func Download(ctx string, c Config, s Snapshot, kind, item string, w io.Writer) error {
	p, err := "", error(nil)
	switch kind {
	case "files":
		if item == "" {
			item = "/html"
		}
		if p, err = cleanPath(item); err == nil && p != "/html" && !strings.HasPrefix(p, "/html/") {
			err = errors.New("that is not a website file")
		}
	case "database":
		engine, name, ok := strings.Cut(item, ":")
		if !ok || (engine != "mysql" && engine != "postgres") {
			engine, name = "", item
		}
		for _, d := range s.Databases {
			if d.Name == name && (engine == "" || engine == d.Engine) {
				p = "/" + d.Engine + "/" + name + ".sql"
			}
		}
	case "mailbox":
		if box, domain, ok := strings.Cut(item, "@"); ok && slices.ContainsFunc(s.Mailboxes, func(m MailInfo) bool { return m.Name == item }) {
			p = "/emails/" + domain + "/" + box
		}
	case "dns":
		p = "/dns/" + strings.TrimSuffix(item, ".zone") + ".zone"
	case "vhosts":
		p = "/vhosts/" + strings.TrimSuffix(item, ".conf") + ".conf"
	case "crons":
		p = "/crons.ini"
	default:
		err = fmt.Errorf("unknown type %q", kind)
	}
	if err != nil {
		return err
	}
	if p == "" {
		return fmt.Errorf("%s is not in this backup", item)
	}
	if p, err = cleanPath(p); err != nil {
		return err
	}
	e, err := lookup(ctx, s.ID, p)
	if err != nil {
		return err
	}
	j := &Job{Ctx: ctx, Config: c, Log: &bytes.Buffer{}, name: fmt.Sprintf("backupsv2-%s-get-%d", ctx, os.Getpid())}
	if err := j.connect(); err != nil {
		return DestError{err}
	}
	if !e.Dir {
		return j.fetch(call{name: j.name}, s, p, w)
	}
	gz := gzip.NewWriter(w)
	if _, err := j.restic(call{name: j.name, stdout: gz}, "dump", "--no-lock", "--archive", "tar", s.ID+":/backup"+path.Dir(p), "/"+path.Base(p)); err != nil {
		return err
	}
	return gz.Close()
}

// RestoreUsers makes the database users of a backup again, for an account that has none yet
func (j *Job) RestoreUsers(s Snapshot) error {
	var failed []string
	for _, engine := range []string{"mysql", "postgres"} {
		if _, err := lookup(j.Ctx, s.ID, usersFile(engine)); err != nil {
			continue
		}
		var b bytes.Buffer
		if err := j.fetch(call{}, s, usersFile(engine), &b); err != nil {
			return err
		}
		if strings.TrimSpace(b.String()) == "" {
			continue
		}
		svc := "postgres"
		if engine == "mysql" {
			svc = mysqlService(j.Ctx)
		}
		if !isRunning(j.Ctx, svc) {
			if err := startDB(j.Ctx, svc); err != nil {
				return fmt.Errorf("%s is not running: %w", svc, err)
			}
		} else if err := waitDB(j.Ctx, svc); err != nil {
			return err
		}
		args := []string{"psql", "-U", "postgres", "-X", "-q", "-d", "postgres"}
		if engine == "mysql" {
			client, _ := clients(svc)
			// one that is there already must not stop the others
			args = []string{client, "--force"}
		}
		if err := dbExec(j.Ctx, svc, &b, io.Discard, args...); err != nil {
			failed = append(failed, fmt.Sprintf("some %s users were not made: %v", svc, err))
		}
	}
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}

// MailFolders makes the mail folders of the account's domains, a new account has none until the first message
func (j *Job) MailFolders(s Snapshot) []string {
	mine, _ := domainsOf(j.Ctx)
	var out []string
	for _, m := range s.Mailboxes {
		_, d, _ := strings.Cut(m.Name, "@")
		dir := mailDir(j.Ctx, d)
		if !slices.Contains(mine, d) || slices.Contains(out, dir) {
			continue
		}
		if home := homes + "/" + j.Ctx; strings.HasPrefix(dir, home+"/") {
			tenantfs.Mkdir(home, dir)
		} else {
			os.Mkdir(dir, 0o755)
		}
		out = append(out, dir)
	}
	return out
}
