// ##############################################################################
// Script Name: internal/commands/domains/transfer_after.go
// Description: Undo, finish and delete-source of domains-transfer.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 28.12.2026
// Last Modified: 28.12.2026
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

package domains

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/tenantfs"
)

// xferFind loads an account by its id, it can have a new name since. A new account with an old one's name is not it
func xferFind(id, name string) *xferAccount {
	if id == "" {
		return xferLoad(db.StoredName(name))
	}
	if stored := db.Value("SELECT username FROM users WHERE id = '" + db.Escape(id) + "' LIMIT 1"); stored != "" {
		return xferLoad(stored)
	}
	return nil
}

// xferInterrupted locks both accounts of an interrupted transfer and loads them, why is empty when it worked
func xferInterrupted(domain string) (st xferState, from, to *xferAccount, unlock func(), why string) {
	unlock = func() {}
	st, ok := xferReadState(xferRunning(domain))
	if !ok {
		return st, nil, nil, unlock, "No interrupted transfer of " + domain + "."
	}
	unlock, msg := cli.LockAccounts("domains-transfer", []string{st.From, st.To}, false)
	if msg != "" {
		return st, nil, nil, unlock, "Error: " + msg
	}
	// the one that had the lock can be done by now
	if st, ok = xferReadState(xferRunning(domain)); !ok {
		return st, nil, nil, unlock, "No interrupted transfer of " + domain + "."
	}
	if from, to = xferFind(st.FromID, st.From), xferFind(st.ToID, st.To); from == nil || to == nil {
		return st, nil, nil, unlock, "Error: one of the accounts doesn't exist anymore."
	}
	return st, from, to, unlock, ""
}

func transferUndo(domain string) int {
	st, from, to, unlock, why := xferInterrupted(domain)
	defer unlock()
	if why != "" {
		fmt.Println(why)
		return 1
	}
	return xferUndo(st, from, to)
}

func xferUndo(st xferState, a, b *xferAccount) int {
	if st.Phase == xferFinishing {
		fmt.Printf("Error: %s is already at %s and can't go back, move the rest with: opencli domains-transfer %s --finish\n", st.Domain, b.name, st.Domain)
		return 1
	}
	var moved, own []xferDomain
	for _, d := range b.domains {
		if slices.Contains(st.Domains, d.name) {
			moved = append(moved, d)
		} else {
			own = append(own, d)
		}
	}
	if st.Phase != xferCopying {
		if len(moved) > 0 {
			if err := xferSetOwner(moved, b, a); err != nil {
				fmt.Println("Error: the domain was not given back: " + err.Error())
				return 1
			}
		}
		for _, d := range st.Domains {
			b.dropVhost(d)
		}
		(&xferRun{}).reloadWeb(b)
		if !xferPutBack(st) {
			fmt.Println("Error: not everything could be put back, check Caddy and the containers of " + st.From + ".")
			return 1
		}
	}
	xferDropCache(a)
	xferDropCache(b)
	left := xferClean(st, b, own)
	for _, l := range left {
		fmt.Println("WARNING: " + l)
	}
	os.Remove(xferRunning(st.Domain))
	fmt.Printf("%s is served by %s as before.\n", st.Domain, a.name)
	if len(left) > 0 {
		return 2
	}
	return 0
}

// xferClean deletes what an interrupted transfer made at the new account, own are the domains it had before
func xferClean(st xferState, b *xferAccount, own []xferDomain) (left []string) {
	for _, name := range st.NewApps {
		xferPodman(b.ctx, "rm", "-f", name).Quiet().Run()
		if err := b.editHome("docker-compose.yml", func(s string) string { return xferDropService(s, name) }); err != nil {
			left = append(left, fmt.Sprintf("the container %s is still in docker-compose.yml of %s: %v", name, b.name, err))
		}
	}
	if err := b.editHome(".env", func(s string) string { return xferDropLines(s, st.NewEnv) }); err != nil {
		left = append(left, fmt.Sprintf("settings of the containers are still in .env of %s: %v", b.name, err))
	}
	for _, dir := range st.Dirs {
		made, ok := st.Made[dir]
		if !ok {
			continue
		}
		// the first missing folder can be a parent that someone put more in since
		if made != "" && slices.ContainsFunc(own, func(d xferDomain) bool { return xferUnder(d.docroot, xferWebRoot+"/"+made) }) {
			made = ""
		}
		if slices.ContainsFunc(own, func(d xferDomain) bool { return xferUnder(d.docroot, dir) }) {
			left = append(left, fmt.Sprintf("%s of %s was kept, one of its domains uses it", dir, b.name))
			continue
		}
		root, err := tenantfs.OpenDir(b.volume("html_data"), b.volume("html_data"))
		if err == nil {
			err = xferEmpty(root, strings.TrimPrefix(dir, xferWebRoot+"/"), made)
			root.Close()
		}
		if err != nil {
			left = append(left, fmt.Sprintf("the copy in %s of %s was not deleted: %v", dir, b.name, err))
		}
	}
	if len(st.NewDBs)+len(st.NewUsers) > 0 {
		if err := xferStartMySQL(b); err != nil {
			return append(left, fmt.Sprintf("%v, these databases are still there: %s", err, strings.Join(st.NewDBs, ", ")))
		}
	}
	for _, name := range st.NewDBs {
		if _, err := xferSQL(b, "DROP DATABASE IF EXISTS `"+name+"`"); err != nil {
			left = append(left, fmt.Sprintf("the database %s of %s was not deleted: %v", name, b.name, err))
		}
	}
	for _, name := range st.NewUsers {
		if _, err := xferSQL(b, "DROP USER IF EXISTS "+xferQuote(name)+"@'%'"); err != nil {
			left = append(left, fmt.Sprintf("the database user %s of %s was not deleted: %v", name, b.name, err))
		}
	}
	return left
}

// transferFinish moves the rest after a transfer that was killed when the websites already worked at the new account
func transferFinish(domain string) int {
	st, from, to, unlock, why := xferInterrupted(domain)
	defer unlock()
	if why != "" {
		fmt.Println(why)
		return 1
	}
	return xferFinish(st, from, to)
}

func xferFinish(st xferState, from, to *xferAccount) int {
	if st.Phase != xferFinishing || st.Rest == nil {
		fmt.Printf("Error: the transfer of %s didn't get that far, put everything back with: opencli domains-transfer %s --undo\n", st.Domain, st.Domain)
		return 1
	}
	r := &xferRun{p: st.plan(from, to), st: st, resumed: true}
	var err error
	if r.ids, err = newXferIDs(from, to); err != nil {
		fmt.Println("Error: " + err.Error())
		return 1
	}
	os.MkdirAll(xferLogDir, 0o700)
	if f, err := os.OpenFile(xferLogDir+"/"+st.Domain+"_"+time.Now().Format("2006-01-02_15-04-05")+".log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		r.logFile = f
		defer f.Close()
	}
	r.finish()
	r.log("%s belongs to %s now.", st.Domain, to.name)
	if r.failed > 0 {
		r.log("%d things need a look, see the warnings above.", r.failed)
		return 2
	}
	return 0
}

// transferRecover sorts out every interrupted transfer, sentinel runs it: after a restart of the server the websites are down until then
func transferRecover() int {
	files, _ := filepath.Glob(xferRunning("*"))
	rc := 0
	for _, f := range files {
		domain := strings.TrimSuffix(filepath.Base(f), filepath.Base(xferRunning("")))
		st, ok := xferReadState(f)
		// a kill during the write leaves nothing to work with
		if !ok || !xferNameRe.MatchString(domain) || st.Domain != domain {
			fmt.Printf("Error: %s can't be read.\n", f)
			rc = 1
			continue
		}
		if xferBusy(domain) {
			continue
		}
		fmt.Printf("The transfer of %s from %s to %s was interrupted.\n", domain, st.From, st.To)
		code := 0
		if st.fix() == "--finish" {
			code = transferFinish(domain)
		} else {
			code = transferUndo(domain)
		}
		rc = max(rc, code)
	}
	return rc
}

// xferBusy is true while a transfer of the domain still runs, --recover isn't one
var xferBusy = func(domain string) bool {
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range procs {
		if filepath.Base(filepath.Dir(p)) == fmt.Sprint(os.Getpid()) {
			continue
		}
		b, _ := os.ReadFile(p)
		if args := strings.Split(string(b), "\x00"); slices.Contains(args, "domains-transfer") && slices.ContainsFunc(args, func(a string) bool { return strings.EqualFold(a, domain) }) && !slices.Contains(args, "--check") {
			return true
		}
	}
	return false
}

func transferDeleteSource(domain string, yes bool) int {
	st, ok := xferReadState(xferStateFile(domain))
	if !ok {
		fmt.Printf("Nothing is left from a transfer of %s.\n", domain)
		return 1
	}
	unlock, msg := cli.LockAccounts("domains-transfer", []string{st.From}, false)
	if msg != "" {
		fmt.Println("Error: " + msg)
		return 1
	}
	defer unlock()
	if run, ok := xferReadState(xferRunning(domain)); ok {
		fmt.Printf("Error: a transfer of %s was interrupted, run this first: opencli domains-transfer %s %s\n", domain, domain, run.fix())
		return 1
	}
	from := xferFind(st.FromID, st.From)
	if from == nil || from.ctx != st.FromCtx {
		os.Remove(xferStateFile(domain))
		fmt.Printf("The account %s doesn't exist anymore, nothing to delete.\n", st.From)
		return 0
	}
	if !yes && !xferConfirm("Permanently delete the old copy of "+domain+" at "+from.name+"?") {
		fmt.Println("Nothing was deleted. Use -y to delete without asking.")
		return 1
	}
	return xferDeleteSource(st, from)
}

// xferDeleteSource keeps everything the old account uses by now
func xferDeleteSource(st xferState, from *xferAccount) int {
	failed := false
	for _, d := range from.domains {
		if slices.Contains(st.Domains, d.name) {
			fmt.Printf("Error: %s belongs to %s again, nothing was deleted.\n", d.name, from.name)
			return 1
		}
	}
	// before the folders go, a website that stays can have its settings in one of them
	used := from.usedDatabases(from.domains, nil, st.Databases)
	vol := from.volume("html_data")
	for _, dir := range st.Dirs {
		if by := from.usesDir(dir); by != "" {
			fmt.Printf("Kept %s, %s uses it.\n", dir, by)
			continue
		}
		rel := strings.TrimPrefix(dir, xferWebRoot+"/")
		root, err := tenantfs.OpenDir(vol, vol)
		if err == nil {
			err = root.RemoveAll(rel)
			root.Close()
		}
		if err != nil {
			fmt.Printf("Error: %s was not deleted: %v\n", dir, err)
			failed = true
			continue
		}
		fmt.Println("Deleted " + dir)
	}
	if len(st.Databases) > 0 && !xferUp(from.ctx, xferMySQL(from)) {
		if err := xferStartMySQL(from); err != nil {
			fmt.Printf("Error: the databases were not deleted: %v\n", err)
			return 1
		}
	}
	for name, user := range st.Databases {
		if !xferDBNameRe.MatchString(name) || !xferDBNameRe.MatchString(user) {
			continue
		}
		if by := used[name]; by != "" {
			fmt.Printf("Kept the database %s, %s uses it.\n", name, by)
			continue
		}
		if at := from.writtenSince(name, st.Date); at != "" {
			fmt.Printf("Kept the database %s, something at %s still writes to it, last at %s. Delete it in the panel if it's not needed.\n", name, from.name, at)
			continue
		}
		grant := strings.NewReplacer("_", `\_`, "%", `\%`).Replace(name)
		_, err := xferSQL(from, "DROP DATABASE IF EXISTS `"+name+"`")
		if err != nil {
			fmt.Printf("Error: the database %s was not deleted: %v\n", name, err)
			failed = true
			continue
		}
		fmt.Println("Deleted the database " + name)
		// a user of another database stays, and so does one with rights on the whole server
		out, err := xferSQL(from, "SELECT (SELECT COUNT(*) FROM mysql.db WHERE user = "+xferQuote(user)+" AND db NOT IN ("+xferQuote(name)+", "+xferQuote(grant)+")) + (SELECT COUNT(*) FROM information_schema.user_privileges WHERE grantee LIKE "+xferQuote("'"+user+"'@%")+" AND privilege_type <> 'USAGE')")
		if err == nil && out == "0" {
			if hosts, err := xferSQL(from, "SELECT host FROM mysql.user WHERE user = "+xferQuote(user)); err == nil {
				for _, h := range strings.Fields(hosts) {
					xferSQL(from, "DROP USER IF EXISTS "+xferQuote(user)+"@"+xferQuote(h))
				}
			}
		}
	}
	if failed {
		return 1
	}
	os.Remove(xferStateFile(st.Domain))
	return 0
}

// writtenSince is the time of the last change to a database when it's after since, the server forgets it when it restarts
func (a *xferAccount) writtenSince(name, since string) string {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", since, time.Local)
	if err != nil {
		return ""
	}
	out, err := xferSQL(a, fmt.Sprintf("SELECT FROM_UNIXTIME(MAX(UNIX_TIMESTAMP(update_time))) FROM information_schema.tables WHERE table_schema = %s AND UNIX_TIMESTAMP(update_time) > %d", xferQuote(name), t.Unix()))
	if err != nil || out == "NULL" {
		return ""
	}
	return strings.TrimSpace(out)
}

func (a *xferAccount) ftpRows() [][]string {
	var out [][]string
	for _, l := range conf.Lines(xferEtc + "/ftp/users/" + a.ctx + "/users.list") {
		if f := strings.Split(l, "|"); len(f) >= 3 && f[0] != "" {
			out = append(out, f)
		}
	}
	return out
}

// usesDir says what of the account still needs a folder, empty when nothing does
func (a *xferAccount) usesDir(dir string) string {
	for _, d := range a.domains {
		if xferUnder(d.docroot, dir) || xferUnder(dir, d.docroot) {
			return d.name
		}
	}
	for _, f := range a.ftpRows() {
		if xferUnder(f[2], dir) {
			return "the FTP account " + f[0]
		}
	}
	for _, f := range []string{"docker-compose.yml", ".env", "crons.ini"} {
		for _, l := range strings.Split(a.read(f), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(l), "#") && xferMentions(l, dir) {
				return f
			}
		}
	}
	return ""
}

var (
	xferCodeRe   = regexp.MustCompile(`(?i)(\.(php|inc|ini|conf|cfg|ya?ml|json|xml|py|js|cjs|mjs|ts|rb|toml|properties|config|cs|java|go|pl|sh)|^\.env[^/]*|^\.my\.cnf)$`)
	xferSkipDirs = []string{"node_modules", "vendor", ".git", "cache", ".cache", "wp-includes", "wp-admin", "uploads", "venv", ".venv"}
)

// usedDatabases finds which of the databases websites of these domains use: name -> where. Applications keep their settings anywhere,
// so all code outside of skip is searched for the quoted name, the account's containers and cron jobs too
func (a *xferAccount) usedDatabases(domains []xferDomain, skip []string, dbs map[string]string) map[string]string {
	used := map[string]string{}
	res := map[string]*regexp.Regexp{}
	for name := range dbs {
		res[name] = regexp.MustCompile(`['"=/:][ \t]*` + regexp.QuoteMeta(name) + `($|['"\s;?&,)])`)
	}
	look := func(where string, b []byte) {
		for name, re := range res {
			if used[name] == "" && bytes.Contains(b, []byte(name)) && re.Match(b) {
				used[name] = where
			}
		}
	}
	for _, dir := range a.siteDirs(domains) {
		if d, _ := a.findDatabase(dir); d != nil && res[d.name] != nil && used[d.name] == "" && !slices.ContainsFunc(skip, func(o string) bool { return xferUnder(d.files[0].path, o) }) {
			used[d.name] = d.files[0].path
		}
	}
	if skip == nil {
		// nothing of the domain is left in these by now
		for _, f := range []string{"docker-compose.yml", ".env", "crons.ini"} {
			for name := range dbs {
				if used[name] == "" && xferMentions(a.read(f), name) {
					used[name] = f
				}
			}
		}
	}
	vol := a.volume("html_data")
	for _, d := range domains {
		root := path.Clean(d.docroot)
		rel, ok := strings.CutPrefix(root, xferWebRoot+"/")
		if !ok {
			continue
		}
		r, err := tenantfs.OpenDir(vol, vol+"/"+rel)
		if err != nil {
			continue
		}
		fs.WalkDir(r.FS(), ".", func(p string, e fs.DirEntry, err error) error {
			if len(used) == len(res) {
				return fs.SkipAll
			}
			if err != nil {
				return nil
			}
			if e.IsDir() {
				if p != "." && slices.Contains(xferSkipDirs, e.Name()) || slices.ContainsFunc(skip, func(o string) bool { return xferUnder(root+"/"+p, o) }) {
					return fs.SkipDir
				}
				return nil
			}
			if !e.Type().IsRegular() || !xferCodeRe.MatchString(e.Name()) {
				return nil
			}
			if st, err := e.Info(); err != nil || st.Size() > 512<<10 {
				return nil
			}
			if b, err := r.ReadFile(p); err == nil {
				look(path.Join(root, p), b)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return nil
		})
		r.Close()
	}
	return used
}
