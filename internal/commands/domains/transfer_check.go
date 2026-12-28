// ##############################################################################
// Script Name: internal/commands/domains/transfer_check.go
// Description: Moves a domain with everything that belongs to it to another user, --check only lists it.
// Usage: opencli domains-transfer <DOMAIN> <USERNAME> [--check [--json]] [-y] [--new-plan=<PLAN>] | <DOMAIN> --undo | <DOMAIN> --finish | <DOMAIN> --delete-source [-y]
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 27.12.2026
// Last Modified: 27.12.2026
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
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/diskquota"
	"opencli/internal/dnssec"
	"opencli/internal/domainlock"
	"opencli/internal/ojson"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
	"opencli/internal/text"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "domains-transfer",
		Desc:  "Moves a domain with everything that belongs to it to another user, --check only lists it.",
		Usage: "opencli domains-transfer <DOMAIN> <USERNAME> [--check [--json]] [-y] [--new-plan=<PLAN>] | <DOMAIN> --undo | <DOMAIN> --finish | <DOMAIN> --delete-source [-y]",
		Run:   transfer,
	})
}

// vars so tests can point them elsewhere
var (
	xferHomes = "/home"
	xferEtc   = "/etc/openpanel"
	xferZones = "/etc/bind/zones"
	xferMail  = "/usr/local/mail/openmail/docker-data/dms/config"
	xferDisk  = func(dir string) int64 {
		var st syscall.Statfs_t
		if syscall.Statfs(dir, &st) != nil {
			return -1
		}
		return int64(st.Bavail) * int64(st.Bsize)
	}
	xferSigned = dnssec.Enabled
	xferStore  = func() string {
		v, _ := conf.Raw(conf.AdminINI, "email_storage_location")
		return text.Xargs(v)
	}
	// xferQuota is what's left of the account's disk quota in bytes, -1 without one
	xferQuota = func(ctx string) int64 {
		for _, l := range strings.Split(sh.C("repquota", "-au").NoErr().Str(), "\n") {
			if name, row, ok := diskquota.ParseLine(l); ok && name == ctx {
				if hard := text.Atoi(row.DiskHard); hard > 0 {
					return max(0, int64(hard-text.Atoi(row.DiskUsed))) * 1024
				}
			}
		}
		return -1
	}
)

const xferWebRoot = "/var/www/html"

type xferDomain struct{ name, docroot, php, id string }

type xferSite struct{ name, kind, container, domainID string }

// xferAccount is one side of the transfer as the database has it
type xferAccount struct {
	name, ctx string
	suspended bool
	isNew     bool // not made yet, --new-plan
	id        string
	domains   []xferDomain
	sites     []xferSite
	limits    map[string]int // 0 is unlimited
}

type xferItem struct {
	key, label string
	count      int
	details    []string
}

type xferPlan struct {
	domain             string
	from, to           *xferAccount
	domains            []xferDomain
	items              []xferItem
	bytes, files       int64
	blockers, warnings []string

	// what the transfer itself works with
	dirs   []string
	dbs    []*xferDB
	apps   []xferApp
	phps   []string
	crons  []xferCron
	mail   []string
	before map[string]int
}

// xferApp is a container that moves, a shared one keeps running for the websites that stay
type xferApp struct {
	name   string
	shared bool
}

func (p *xferPlan) block(f string, a ...any) { p.blockers = append(p.blockers, fmt.Sprintf(f, a...)) }
func (p *xferPlan) warn(f string, a ...any)  { p.warnings = append(p.warnings, fmt.Sprintf(f, a...)) }

// add skips what this domain doesn't have
func (p *xferPlan) add(key, label string, details []string) {
	if len(details) > 0 {
		p.items = append(p.items, xferItem{key, label, len(details), details})
	}
}

func transferHelp() {
	fmt.Println("Usage:")
	fmt.Println("  opencli domains-transfer <DOMAIN> <USERNAME> --check [--json]      list what moves and what stops it, nothing is changed")
	fmt.Println("  opencli domains-transfer <DOMAIN> --new-plan=<PLAN> --check        the same for a user that doesn't exist yet")
	fmt.Println("  opencli domains-transfer <DOMAIN> <USERNAME> [-y]                  move the domain, -y doesn't ask about warnings")
	fmt.Println("  opencli domains-transfer <DOMAIN> --undo                           put everything back after a transfer that was interrupted")
	fmt.Println("  opencli domains-transfer <DOMAIN> --finish                         move the rest after one that was interrupted at the end")
	fmt.Println("  opencli domains-transfer <DOMAIN> --delete-source [-y]             delete the files and databases left at the old user")
	fmt.Println("Docs: https://openpanel.com/docs/opencli/domains/#transfer-a-domain")
	cli.Exit(1)
}

func transfer(args []string) int {
	check, asJSON, yes, undo, finish, deleteSource, newPlan := false, false, false, false, false, false, ""
	if len(args) == 1 && args[0] == "--recover" {
		db.Require()
		return transferRecover()
	}
	var pos []string
	for _, a := range args {
		plan, isPlan := strings.CutPrefix(a, "--new-plan=")
		switch {
		case isPlan && plan != "":
			newPlan = plan
		case a == "--check":
			check = true
		case a == "--json":
			asJSON = true
		case a == "-y":
			yes = true
		case a == "--undo":
			undo = true
		case a == "--finish":
			finish = true
		case a == "--delete-source":
			deleteSource = true
		case strings.HasPrefix(a, "-"):
			fmt.Println("Unknown option: " + a)
			transferHelp()
		default:
			pos = append(pos, a)
		}
	}
	want := 2
	after := 0
	for _, on := range []bool{undo, finish, deleteSource} {
		if on {
			after++
		}
	}
	if after > 0 || newPlan != "" {
		want = 1
	}
	if len(pos) != want || (asJSON || newPlan != "") && !check || after > 1 || check && after > 0 || !xferNameRe.MatchString(pos[0]) {
		transferHelp()
	}
	db.Require()
	domain := strings.ToLower(pos[0])
	if undo {
		return transferUndo(domain)
	}
	if finish {
		return transferFinish(domain)
	}
	if deleteSource {
		return transferDeleteSource(domain, yes)
	}
	owner := db.Value("SELECT u.username FROM domains d JOIN users u ON u.id = d.user_id WHERE d.domain_url = '" + db.Escape(domain) + "' LIMIT 1")
	if owner == "" {
		cli.Fail("Error: domain '%s' not found in the database.", domain)
	}
	var to *xferAccount
	if newPlan != "" {
		if to = xferNew(newPlan); to == nil {
			cli.Fail("Error: plan '%s' does not exist.", newPlan)
		}
	} else if to = xferLoad(db.StoredName(strings.ToLower(pos[1]))); to == nil {
		cli.Fail("Error: user '%s' does not exist.", pos[1])
	}
	from := xferLoad(owner)
	if from == nil {
		cli.Fail("Error: could not read the account of '%s'.", owner)
	}
	if !check {
		unlock, msg := cli.LockAccounts("domains-transfer", []string{from.name, to.name}, false)
		if msg != "" {
			cli.Fail("Error: %s", msg)
		}
		defer unlock()
	}
	p := planTransfer(domain, from, to, conf.Get(conf.Panel, "permit_subdomain_sharing") == "yes")
	if !check {
		return p.run(yes)
	}
	if asJSON {
		fmt.Println(p.json())
	} else {
		p.print()
		fmt.Println("\nNothing was changed.")
	}
	if len(p.blockers) > 0 {
		return 1
	}
	return 0
}

// the name goes into paths and SQL
var xferNameRe = rx.New(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)+$`)

// xferNew is an account as user-add would make it, only its limits count
func xferNew(plan string) *xferAccount {
	rows := db.Rows("SELECT domains_limit, websites_limit, email_limit, ftp_limit, db_limit FROM plans WHERE name = '" + db.Escape(plan) + "' LIMIT 1")
	if len(rows) != 1 || len(rows[0]) != 5 {
		return nil
	}
	a := &xferAccount{name: "the new user", limits: map[string]int{}, isNew: true}
	for i, k := range xferLimits {
		a.limits[k] = text.Atoi(rows[0][i])
	}
	return a
}

var xferLimits = []string{"domains", "websites", "emails", "ftp", "databases"}

// xferLoad reads an account by its name in the users table, suspended ones have a prefix there
func xferLoad(stored string) *xferAccount {
	esc := db.Escape(stored)
	rows := db.Rows("SELECT u.id, u.server, p.domains_limit, p.websites_limit, p.email_limit, p.ftp_limit, p.db_limit FROM users u LEFT JOIN plans p ON p.id = u.plan_id WHERE u.username = '" + esc + "' LIMIT 1")
	if len(rows) != 1 || len(rows[0]) != 7 {
		return nil
	}
	r := rows[0]
	a := &xferAccount{name: stored, ctx: r[1], id: r[0], limits: map[string]int{}}
	if m := xferSuspendedRe.FindString(stored); m != "" {
		a.name, a.suspended = stored[len(m):], true
	}
	for i, k := range xferLimits {
		a.limits[k] = text.Atoi(r[i+2])
	}
	for _, d := range db.Rows("SELECT domain_url, docroot, php_version, domain_id FROM domains WHERE user_id = " + r[0] + " ORDER BY domain_url") {
		if len(d) == 4 {
			a.domains = append(a.domains, xferDomain{strings.ToLower(d[0]), d[1], d[2], d[3]})
		}
	}
	for _, s := range db.Rows("SELECT s.site_name, IFNULL(s.type, ''), IFNULL(s.container, ''), s.domain_id FROM sites s JOIN domains d ON d.domain_id = s.domain_id WHERE d.user_id = " + r[0] + " ORDER BY s.site_name") {
		if len(s) == 4 {
			a.sites = append(a.sites, xferSite{s[0], s[1], s[2], s[3]})
		}
	}
	return a
}

var xferSuspendedRe = rx.New(`^SUSPENDED_[0-9]{14}_`)

func (a *xferAccount) home() string { return xferHomes + "/" + a.ctx }

func (a *xferAccount) volume(name string) string {
	return a.home() + "/docker-data/volumes/" + a.ctx + "_" + name + "/_data"
}

// read is a file in the account's home, empty when it's missing or a link that leads out of it
func (a *xferAccount) read(rel string) string {
	b, err := tenantfs.Read(a.home(), a.home()+"/"+rel)
	if err != nil {
		return ""
	}
	return string(b)
}

func (a *xferAccount) env(key string) string {
	val := ""
	for _, l := range strings.Split(a.read(".env"), "\n") {
		if v, ok := strings.CutPrefix(l, key+"="); ok {
			val = strings.Join(strings.Fields(conf.StripQuotes(v)), "")
		}
	}
	return val
}

var xferServiceRe = regexp.MustCompile(`(?m)^  ([A-Za-z0-9][A-Za-z0-9._-]*):[ \t]*$`)

// services are the names under services: in the account's compose file
func (a *xferAccount) services() []string {
	s := "\n" + a.read("docker-compose.yml")
	i := strings.Index(s, "\nservices:")
	if i < 0 {
		return nil
	}
	s = s[i+len("\nservices:"):]
	if loc := regexp.MustCompile(`(?m)^[A-Za-z]`).FindStringIndex(s); loc != nil {
		s = s[:loc[0]]
	}
	var out []string
	for _, m := range xferServiceRe.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}

func (a *xferAccount) vhost(domain string) string {
	root := a.volume("webserver_data")
	for _, n := range []string{domain + ".conf" + vhostOff, domain + ".conf"} {
		if b, err := tenantfs.Read(root, root+"/"+n); err == nil {
			return string(b)
		}
	}
	return ""
}

// htmlFile reads a file by its path in the container
func (a *xferAccount) htmlFile(p string) string {
	rel, ok := strings.CutPrefix(path.Clean(p), xferWebRoot+"/")
	if !ok {
		return ""
	}
	root := a.volume("html_data")
	b, err := tenantfs.Read(root, root+"/"+rel)
	if err != nil {
		return ""
	}
	return string(b)
}

// tree is the size and number of files in a folder of the container, exists is false when there's nothing there
func (a *xferAccount) tree(p string) (bytes, files int64, exists bool) {
	rel, ok := strings.CutPrefix(path.Clean(p), xferWebRoot+"/")
	if !ok {
		return 0, 0, false
	}
	return xferTree(a.volume("html_data"), rel)
}

func xferTree(root, rel string) (bytes, files int64, exists bool) {
	r, err := tenantfs.OpenDir(root, root+"/"+rel)
	if err != nil {
		return 0, 0, false
	}
	defer r.Close()
	fs.WalkDir(r.FS(), ".", func(q string, _ fs.DirEntry, err error) error {
		if err != nil || q == "." {
			return nil
		}
		files++
		if st, err := r.Lstat(q); err == nil && st.Mode().IsRegular() {
			bytes += st.Size()
		}
		return nil
	})
	return bytes, files, files > 0
}

// xferUnder is true for dir itself and everything below it
func xferUnder(p, dir string) bool {
	p, dir = path.Clean(p), path.Clean(dir)
	return p == dir || strings.HasPrefix(p, dir+"/")
}

func planTransfer(domain string, from, to *xferAccount, sharing bool) *xferPlan {
	p := &xferPlan{domain: domain, from: from, to: to}
	if from.name == to.name {
		p.block("%s already belongs to %s.", domain, to.name)
		return p
	}
	for _, a := range []*xferAccount{from, to} {
		if a.suspended {
			p.block("User %s is suspended, unsuspend the account first.", a.name)
		}
	}
	var stay []xferDomain
	for _, d := range from.domains {
		if d.name == domain || strings.HasSuffix(d.name, "."+domain) {
			p.domains = append(p.domains, d)
			continue
		}
		stay = append(stay, d)
		if strings.HasSuffix(domain, "."+d.name) {
			if sharing {
				p.warn("%s stays with %s. The DNS records of %s are in its zone, so only %s can edit them.", d.name, from.name, domain, from.name)
			} else {
				p.block("%s is a subdomain of %s, which stays with %s. Transfer %s instead, or allow subdomain sharing in Settings > OpenPanel.", domain, d.name, from.name, d.name)
			}
		}
	}
	if s, ok := xferReadState(xferRunning(domain)); ok {
		p.block("An earlier transfer was interrupted, run this first: opencli domains-transfer %s %s", domain, s.fix())
	} else if s, ok := xferReadState(xferStateFile(domain)); ok {
		p.block("Files of the last transfer are still at %s, delete them first: opencli domains-transfer %s --delete-source", s.From, domain)
	}
	p.scanDomains()
	p.dirs = p.scanFiles(stay)
	p.scanDatabases(p.dirs, stay)
	p.scanWebserver()
	p.scanCrons(p.scanApps(stay))
	p.scanGit()
	p.scanProxy()
	p.scanDNS()
	p.scanMail()
	p.scanFTP(p.dirs)
	// databases are counted by now too
	if free := xferDisk(xferHomes); free >= 0 && p.bytes > free/10*9 {
		p.block("Not enough disk space: %s needed, %s free.", xferSize(p.bytes), xferSize(free))
	}
	if !to.isNew {
		if left := xferQuota(to.ctx); left >= 0 && p.bytes > left {
			p.block("The disk limit of %s leaves %s, %s is needed.", to.name, xferSize(left), xferSize(p.bytes))
		}
	}
	return p
}

func (p *xferPlan) moves(domain string) bool {
	return slices.ContainsFunc(p.domains, func(d xferDomain) bool { return d.name == domain })
}

func (p *xferPlan) limit(what string, have, more int) {
	if max := p.to.limits[what]; max > 0 && more > 0 && have+more > max {
		p.block("The plan of %s allows %d %s, it has %d and %d would be added.", p.to.name, max, what, have, more)
	}
}

// xferApex counts domains the way the plan limit does, a subdomain of an own domain is free
func xferApex(list []xferDomain) int {
	n := 0
	for _, d := range list {
		if !slices.ContainsFunc(list, func(o xferDomain) bool { return strings.HasSuffix(d.name, "."+o.name) }) {
			n++
		}
	}
	return n
}

func (p *xferPlan) scanDomains() {
	var names, sites []string
	ids := map[string]bool{}
	for _, d := range p.domains {
		names = append(names, d.name)
		ids[d.id] = true
		if strings.HasSuffix(d.name, ".onion") {
			p.block("%s is a Tor website, those can't be transferred.", d.name)
		}
		if st := domainlock.Load(d.name); len(st.Services) > 0 || websiteSuspended(d.name) {
			p.block("%s is suspended, unsuspend the domain first.", d.name)
		}
	}
	p.add("domains", "Domains", names)
	have := xferApex(p.to.domains)
	p.limit("domains", have, xferApex(append(slices.Clone(p.to.domains), p.domains...))-have)
	for _, s := range p.from.sites {
		if ids[s.domainID] {
			sites = append(sites, s.name+" ("+xferOr(s.kind, "website")+")")
		}
	}
	p.add("websites", "Websites", sites)
	p.limit("websites", len(p.to.sites), len(sites))
}

func xferOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// scanFiles returns the folders that move, without those inside another one
func (p *xferPlan) scanFiles(stay []xferDomain) []string {
	var all, dirs, details []string
	for _, d := range p.domains {
		dir := path.Clean(d.docroot)
		if !strings.HasPrefix(dir, xferWebRoot+"/") {
			p.block("The document root of %s is %s, only a folder inside %s can move.", d.name, d.docroot, xferWebRoot)
			continue
		}
		all = append(all, dir)
	}
	sort.Strings(all)
	for _, dir := range all {
		if !slices.ContainsFunc(dirs, func(o string) bool { return xferUnder(dir, o) }) {
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range dirs {
		bytes, files, ok := p.from.tree(dir)
		if ok {
			details = append(details, fmt.Sprintf("%s (%s, %d files)", dir, xferSize(bytes), files))
		}
		p.bytes, p.files = p.bytes+bytes, p.files+files
		if _, _, taken := p.to.tree(dir); taken {
			p.block("%s already has files in %s.", p.to.name, dir)
		} else if i := slices.IndexFunc(p.to.domains, func(d xferDomain) bool { return xferUnder(d.docroot, dir) }); i >= 0 {
			p.block("%s already uses %s for %s.", p.to.name, dir, p.to.domains[i].name)
		}
		for _, s := range stay {
			if xferUnder(s.docroot, dir) || xferUnder(dir, s.docroot) {
				p.warn("%s shares files with %s, which stays with %s. After the transfer each has its own copy.", dir, s.name, p.from.name)
			}
		}
	}
	p.add("files", "Files", details)
	return dirs
}

func xferSize(n int64) string {
	v, u := float64(n), 0
	for ; v >= 1024 && u < 4; u++ {
		v /= 1024
	}
	return strconv.FormatFloat(v, 'f', map[bool]int{true: 0, false: 1}[u == 0], 64) + " " + []string{"B", "KB", "MB", "GB", "TB"}[u]
}

// xferConfig is where an application keeps its database settings
type xferConfig struct {
	file                       string
	name, user, pass, host, db *regexp.Regexp
}

// each one captures what's before the value and the value, so it can be replaced
func xferDefine(key string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^([ \t]*define\([ \t]*['"]` + key + `['"][ \t]*,[ \t]*)('(?:[^'\\\n]|\\.)*'|"(?:[^"\\\n]|\\.)*")`)
}

func xferVar(key string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^([ \t]*(?:(?:public|var|protected)[ \t]+)?\$` + key + `[ \t]*=[ \t]*)('(?:[^'\\\n]|\\.)*'|"(?:[^"\\\n]|\\.)*")`)
}

func xferKey(key string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^([ \t]*['"]` + key + `['"][ \t]*=>[ \t]*)('(?:[^'\\\n]|\\.)*'|"(?:[^"\\\n]|\\.)*")`)
}

func xferEnv(key string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^([ \t]*` + key + `[ \t]*=[ \t]*)('[^'\n]*'|"(?:[^"\\\n]|\\.)*"|[^'"\s#][^\s]*)`)
}

var xferConfigs = []xferConfig{
	{"wp-config.php", xferDefine("DB_NAME"), xferDefine("DB_USER"), xferDefine("DB_PASSWORD"), xferDefine("DB_HOST"), nil},
	{"configuration.php", xferVar("db"), xferVar("user"), xferVar("password"), xferVar("host"), xferVar("dbtype")},
	{"app/config/parameters.php", xferKey("database_name"), xferKey("database_user"), xferKey("database_password"), xferKey("database_host"), nil},
	{"sites/default/settings.php", xferKey("database"), xferKey("username"), xferKey("password"), xferKey("host"), xferKey("driver")},
	{"LocalSettings.php", xferVar("wgDBname"), xferVar("wgDBuser"), xferVar("wgDBpassword"), xferVar("wgDBserver"), xferVar("wgDBtype")},
	{"config.php", xferDefine("DB_DATABASE"), xferDefine("DB_USERNAME"), xferDefine("DB_PASSWORD"), xferDefine("DB_HOSTNAME"), xferDefine("DB_DRIVER")},
	{"config.php", xferVar("dbname"), xferVar("dbuser"), xferVar("dbpasswd"), xferVar("dbhost"), xferVar("dbms")},
	{"config.php", xferVar(`CFG->dbname`), xferVar(`CFG->dbuser`), xferVar(`CFG->dbpass`), xferVar(`CFG->dbhost`), xferVar(`CFG->dbtype`)},
	{"config/config.ini.php", xferEnv("dbname"), xferEnv("username"), xferEnv("password"), xferEnv("host"), nil},
	{".env", xferEnv("DB_DATABASE"), xferEnv("DB_USERNAME"), xferEnv("DB_PASSWORD"), xferEnv("DB_HOST"), xferEnv("DB_CONNECTION")},
}

// xferValue takes the quotes and escapes off, php only knows \' and \\ in single quotes
func xferValue(v string) string {
	if len(v) < 2 || v[0] != '\'' && v[0] != '"' {
		return v
	}
	q := v[:1]
	v = v[1 : len(v)-1]
	return strings.NewReplacer(`\\`, `\`, `\`+q, q).Replace(v)
}

// xferLast is the value that counts when a setting is there more than once
func xferLast(re *regexp.Regexp, s string) string {
	if re == nil {
		return ""
	}
	m := re.FindAllStringSubmatch(s, -1)
	if len(m) == 0 {
		return ""
	}
	return xferValue(m[len(m)-1][2])
}

// xferSet replaces a value where it's the old one, in the same quotes. Names and hosts have nothing to escape
func xferSet(re *regexp.Regexp, s, old, val string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		p := re.FindStringSubmatch(m)
		if xferValue(p[2]) != old {
			return m
		}
		q := ""
		if c := p[2][:1]; c == "'" || c == `"` {
			q = c
		}
		return p[1] + q + val + q
	})
}

type xferDB struct {
	name, user, pass, host string
	files                  []xferFile // every config of the domain that uses it
	newName, newUser       string
}

type xferFile struct {
	path string
	conf int
}

// findDatabase looks for database settings in a website's folder
func (a *xferAccount) findDatabase(dir string) (d *xferDB, postgres bool) {
	for i, c := range xferConfigs {
		file := dir + "/" + c.file
		s := a.htmlFile(file)
		// wordpress also takes it from one folder up
		if s == "" && c.file == "wp-config.php" && a.htmlFile(dir+"/wp-settings.php") != "" {
			file = path.Dir(dir) + "/" + c.file
			s = a.htmlFile(file)
		}
		if name := xferLast(c.name, s); name != "" {
			kind := strings.ToLower(xferLast(c.db, s))
			return &xferDB{name: name, user: xferLast(c.user, s), pass: xferLast(c.pass, s), host: xferLast(c.host, s), files: []xferFile{{file, i}}},
				strings.Contains(kind, "pgsql") || strings.Contains(kind, "postgres")
		}
	}
	return nil, false
}

// xferDBDir is the folder mysql keeps a database in, everything but letters, digits and _ is encoded
func xferDBDir(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			b.WriteRune(r)
		} else {
			fmt.Fprintf(&b, "@%04x", r)
		}
	}
	return b.String()
}

// what MySQL and this command can quote without surprises
var xferDBNameRe = rx.New(`^[A-Za-z0-9_.-]+$`)

func (a *xferAccount) databases() []string {
	ents, _ := os.ReadDir(a.volume("mysql_data"))
	var out []string
	for _, e := range ents {
		if e.IsDir() && !strings.HasPrefix(e.Name(), "#") && !slices.Contains([]string{"mysql", "sys", "performance_schema", "information_schema", "phpmyadmin"}, e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

// siteDirs are the folders of the document roots and of websites in subfolders
func (a *xferAccount) siteDirs(domains []xferDomain) []string {
	var out []string
	for _, d := range domains {
		out = append(out, path.Clean(d.docroot))
		for _, s := range a.sites {
			if _, sub, ok := strings.Cut(strings.Trim(s.name, "/"), "/"); ok && s.domainID == d.id {
				out = append(out, path.Clean(d.docroot+"/"+sub))
			}
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// otherUsers are the database's users besides the one from the website's settings, the server has to run to know
func (a *xferAccount) otherUsers(d *xferDB) []string {
	if !xferDBNameRe.MatchString(d.name) || !xferUp(a.ctx, xferMySQL(a)) {
		return nil
	}
	grant := strings.NewReplacer("_", `\_`, "%", `\%`).Replace(d.name)
	out, err := xferSQL(a, "SELECT DISTINCT user FROM mysql.db WHERE db IN ("+xferQuote(d.name)+", "+xferQuote(grant)+") AND user NOT IN ("+xferQuote(d.user)+", '', 'root') ORDER BY user")
	if err != nil {
		return nil
	}
	return strings.Fields(out)
}

func (p *xferPlan) scanDatabases(dirs []string, stay []xferDomain) {
	var details []string
	there := p.to.databases()
	for _, dir := range p.from.siteDirs(p.domains) {
		if !slices.ContainsFunc(dirs, func(o string) bool { return xferUnder(dir, o) }) {
			continue
		}
		d, postgres := p.from.findDatabase(dir)
		if d == nil {
			continue
		}
		if postgres {
			p.block("%s uses the PostgreSQL database %s, those can't be transferred yet.", d.files[0].path, d.name)
			continue
		}
		if i := slices.IndexFunc(p.dbs, func(o *xferDB) bool { return o.name == d.name }); i >= 0 {
			if p.dbs[i].user != d.user {
				p.block("%s and %s use the database %s with different users.", p.dbs[i].files[0].path, d.files[0].path, d.name)
			}
			p.dbs[i].files = append(p.dbs[i].files, d.files...)
			continue
		}
		folder := p.from.volume("mysql_data") + "/" + xferDBDir(d.name)
		if !conf.IsDir(folder) {
			p.warn("%s uses the database %s, which is not in this account. It is not copied.", d.files[0].path, d.name)
			continue
		}
		var size int64
		ents, _ := os.ReadDir(folder)
		for _, e := range ents {
			if i, err := e.Info(); err == nil && i.Mode().IsRegular() {
				size += i.Size()
			}
		}
		p.bytes += size
		p.dbs = append(p.dbs, d)
		details = append(details, fmt.Sprintf("%s (%s, user %s)", d.name, xferSize(size), xferOr(d.user, "unknown")))
		if d.user == "" || d.pass == "" || !xferDBNameRe.MatchString(d.name) || !xferDBNameRe.MatchString(d.user) {
			p.block("The database name, user and password could not be read from %s.", d.files[0].path)
		}
		if !xferUnder(d.files[0].path, dir) && !slices.ContainsFunc(dirs, func(o string) bool { return xferUnder(d.files[0].path, o) }) {
			p.block("The settings of %s are in %s, outside of the folder that moves.", dir, d.files[0].path)
		}
		if slices.Contains(there, xferDBDir(d.name)) {
			p.warn("%s already has a database named %s. The copy gets a new name and %s is changed to use it.", p.to.name, d.name, d.files[0].path)
		}
	}
	all := map[string]string{}
	for _, d := range p.dbs {
		all[d.name] = d.user
	}
	used := map[string]string{}
	if len(all) > 0 {
		used = p.from.usedDatabases(stay, dirs, all)
	}
	for _, d := range p.dbs {
		if by := used[d.name]; by != "" {
			p.warn("The database %s is also used by %s, which stays with %s. After the transfer each has its own copy.", d.name, by, p.from.name)
		}
		if users := p.from.otherUsers(d); len(users) > 0 {
			p.warn("Other users also have rights on the database %s, only %s moves. Make them again for %s if they're needed: %s.", d.name, d.user, p.to.name, strings.Join(users, ", "))
		}
	}
	p.add("databases", "Databases and their users", details)
	p.limit("databases", len(there), len(details))
	if a, b := p.from.env("MYSQL_TYPE"), p.to.env("MYSQL_TYPE"); len(details) > 0 && a != b && a != "" && b != "" {
		p.warn("%s runs %s and %s runs %s. The import can fail on settings only one of them knows.", p.from.name, a, p.to.name, b)
	}
	// anything with a database this doesn't know how to find has to be looked at by hand
	ids := map[string]string{}
	for _, d := range p.domains {
		ids[d.id] = path.Clean(d.docroot)
	}
	for _, s := range p.from.sites {
		dir, ok := ids[s.domainID]
		if !ok || strings.Contains(strings.ToLower(s.kind), "builder") {
			continue
		}
		if _, sub, isSub := strings.Cut(strings.Trim(s.name, "/"), "/"); isSub {
			dir += "/" + sub
		}
		if d, _ := p.from.findDatabase(dir); d == nil {
			p.warn("No database settings were found for %s. If it uses a database, copy it by hand.", s.name)
		}
	}
}

var xferINIKeys = []string{"memory_limit", "upload_max_filesize", "post_max_size", "max_execution_time", "max_input_time", "max_input_vars", "disable_functions", "allow_url_fopen"}

func xferINI(s string) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(s, "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && !strings.HasPrefix(strings.TrimSpace(l), ";") {
			out[strings.TrimSpace(k)] = conf.Unquote(v)
		}
	}
	return out
}

// samePort is the home of another account with a webserver port of this one, a restored account could get one that was taken before 2.1.2
func (a *xferAccount) samePort() string {
	if a.isNew {
		return ""
	}
	h, hs := a.ports()
	homes, _ := filepath.Glob(xferHomes + "/*/.env")
	for _, f := range homes {
		o := &xferAccount{ctx: filepath.Base(filepath.Dir(f))}
		if o.ctx == a.ctx {
			continue
		}
		if oh, ohs := o.ports(); h != "" && (h == oh || h == ohs) || hs != "" && (hs == oh || hs == ohs) {
			return o.ctx
		}
	}
	return ""
}

func (p *xferPlan) scanWebserver() {
	var details, versions []string
	a, b := p.from.env("WEB_SERVER"), p.to.env("WEB_SERVER")
	if a == "caddy" || b == "caddy" {
		p.block("The old caddy mode can't be transferred, switch the account first: opencli php-listen <USERNAME> socket")
	}
	for _, a := range []*xferAccount{p.from, p.to} {
		if other := a.samePort(); other != "" {
			p.block("%s and %s have the same port in .env, so visitors of one can get the websites of the other. Change it for one of them first.", a.name, other)
			break
		}
	}
	for _, d := range p.domains {
		if p.from.vhost(d.name) != "" {
			details = append(details, d.name)
		} else {
			p.warn("%s has no VirtualHost file, a new one is made.", d.name)
		}
		if d.php != "" && !slices.Contains(versions, d.php) {
			versions = append(versions, d.php)
		}
	}
	p.add("vhosts", "VirtualHost files", details)
	if a != b && a != "" && b != "" {
		p.warn("%s uses %s and %s uses %s. New VirtualHost files are made, changes in the old ones and rules in .htaccess may need to be done again.", p.from.name, a, p.to.name, b)
	}
	p.phps = versions
	p.add("php", "PHP versions", versions)
	for _, v := range versions {
		x, y := xferINI(p.from.read("php.ini/"+v+".ini")), xferINI(p.to.read("php.ini/"+v+".ini"))
		var diff []string
		for _, k := range xferINIKeys {
			if x[k] != y[k] && len(x) > 0 && len(y) > 0 {
				diff = append(diff, fmt.Sprintf("%s %s (now %s)", k, xferOr(y[k], "default"), xferOr(x[k], "default")))
			}
		}
		if len(diff) > 0 {
			p.warn("PHP %s of %s applies to all its websites and is not changed. Different there: %s.", v, p.to.name, strings.Join(diff, ", "))
		}
		if ents, _ := os.ReadDir(p.from.home() + "/php.extensions/" + filepath.Base(v)); len(ents) > 0 {
			p.warn("%s added extensions to PHP %s. Install the ones the website needs for %s too.", p.from.name, v, p.to.name)
		}
	}
}

// scanApps returns the containers that move
func (p *xferPlan) scanApps(stay []xferDomain) []string {
	services, there := p.from.services(), p.to.services()
	var apps []string
	for _, d := range p.domains {
		found := vhostApps(p.from.vhost(d.name), services)
		for _, s := range p.from.sites {
			if s.domainID == d.id && s.container != "" && !sharedServiceRe.MatchString(s.container) {
				found = append(found, s.container)
			}
		}
		for _, c := range found {
			if !slices.Contains(apps, c) {
				apps = append(apps, c)
			}
		}
	}
	sort.Strings(apps)
	if len(apps) > 0 && !p.to.isNew && p.from.env("WEB_SERVER") != p.to.env("WEB_SERVER") {
		p.block("%s and %s have different webservers. With application containers they have to be the same.", p.from.name, p.to.name)
	}
	compose := p.from.read("docker-compose.yml")
	for _, c := range apps {
		app := xferApp{name: c}
		if !slices.Contains(services, c) {
			p.block("The container %s is not in docker-compose.yml of %s, it can't be made again for %s.", c, p.from.name, p.to.name)
		} else if why := xferServiceProblem(xferService(compose, c)); why != "" {
			p.block("The container %s can't move, %s.", c, why)
		}
		if slices.Contains(there, c) {
			p.block("%s already has a container named %s, rename or remove one of them first.", p.to.name, c)
		}
		for _, d := range stay {
			if len(vhostApps(p.from.vhost(d.name), []string{c})) > 0 {
				app.shared = true
				p.warn("The container %s is also used by %s, which stays with %s. After the transfer each has its own.", c, d.name, p.from.name)
			}
		}
		p.apps = append(p.apps, app)
	}
	p.add("containers", "Application containers", apps)
	return apps
}

var (
	xferJobRe = regexp.MustCompile(`^\[job-[a-z]+[ \t]+"?([^"\]]+)"?\]`)
	xferKVRe  = regexp.MustCompile(`^(container|command)[ \t]*=[ \t]*(.*)$`)
)

type xferCron struct {
	name, container, command string
	text                     string // the block as it is in the file
}

// xferCronBlocks reads crons.ini, a disabled job is the same block commented out. from and to are its lines, to is the one after the last
func xferCronBlocks(s string) (out []xferCron, from, to []int) {
	for i, raw := range strings.Split(s, "\n") {
		l := strings.TrimSpace(strings.TrimLeft(raw, "# \t"))
		if m := xferJobRe.FindStringSubmatch(l); m != nil {
			out, from, to = append(out, xferCron{name: m[1]}), append(from, i), append(to, i)
		} else if strings.HasPrefix(l, "[") {
			// [global] and such, the lines after it are nobody's job
			out, from, to = append(out, xferCron{}), append(from, i), append(to, i)
		}
		if len(out) == 0 || out[len(out)-1].name == "" {
			continue
		}
		c := &out[len(out)-1]
		if strings.TrimSpace(raw) != "" {
			c.text += raw + "\n"
			to[len(to)-1] = i + 1
		}
		if m := xferKVRe.FindStringSubmatch(l); m != nil {
			if m[1] == "container" {
				c.container = m[2]
			} else {
				c.command = m[2]
			}
		}
	}
	return out, from, to
}

func xferCrons(s string) []xferCron {
	out, _, _ := xferCronBlocks(s)
	return slices.DeleteFunc(out, func(c xferCron) bool { return c.name == "" })
}

// xferDropCrons removes jobs with the empty lines after them, each one once
func xferDropCrons(s string, drop []xferCron) string {
	lines := strings.Split(s, "\n")
	blocks, from, to := xferCronBlocks(s)
	drop = slices.Clone(drop)
	gone := map[int]bool{}
	for i, c := range blocks {
		n := slices.Index(drop, c)
		if c.name == "" || n < 0 {
			continue
		}
		drop = slices.Delete(drop, n, n+1)
		for l := from[i]; l < len(lines) && (l < to[i] || strings.TrimSpace(lines[l]) == ""); l++ {
			gone[l] = true
		}
	}
	if len(gone) == 0 {
		return s
	}
	var out []string
	for i, l := range lines {
		if !gone[i] {
			out = append(out, l)
		}
	}
	if s = strings.TrimRight(strings.Join(out, "\n"), "\n"); s != "" {
		s += "\n"
	}
	return s
}

// xferRenameCron changes the name in a job's header, "exec" is also a part of [job-exec
func xferRenameCron(block, old, name string) string {
	head, rest, _ := strings.Cut(block, "\n")
	i := strings.LastIndex(head, old)
	if i < 0 || old == name {
		return block
	}
	return head[:i] + name + head[i+len(old):] + "\n" + rest
}

// xferMentions finds a path or a domain in a command as a whole, so example.com isn't found in myexample.com or example.community
func xferMentions(command, what string) bool {
	return regexp.MustCompile(`(?i)(^|[^A-Za-z0-9._-])` + regexp.QuoteMeta(what) + `($|[^A-Za-z0-9._-]|\.($|[^A-Za-z0-9]))`).MatchString(command)
}

func (p *xferPlan) scanCrons(apps []string) {
	var details []string
	for _, c := range xferCrons(p.from.read("crons.ini")) {
		hit := slices.Contains(apps, c.container)
		for _, d := range p.domains {
			hit = hit || xferMentions(c.command, d.name) || xferMentions(c.command, path.Clean(d.docroot))
		}
		if hit {
			details = append(details, c.name)
			p.crons = append(p.crons, c)
			switch c.container {
			case "", xferMySQL(p.from), p.from.env("WEB_SERVER"):
			default:
				if !p.to.isNew && !slices.Contains(apps, c.container) && !slices.Contains(p.to.services(), c.container) {
					p.warn("The cron job %s runs in the container %s, which %s doesn't have.", c.name, c.container, p.to.name)
				}
			}
		}
	}
	p.add("crons", "Cron jobs", details)
}

func (p *xferPlan) scanGit() {
	var repos []struct {
		Name   string `json:"name"`
		Target string `json:"target_dir"`
	}
	json.Unmarshal([]byte(p.from.read("git/repos.json")), &repos)
	var details []string
	for _, r := range repos {
		if slices.ContainsFunc(p.domains, func(d xferDomain) bool { return r.Target != "" && xferUnder(r.Target, d.docroot) }) {
			details = append(details, r.Name)
		}
	}
	if len(details) > 0 {
		p.warn("Git repositories don't move, only the deployed files. Add them again for %s: %s.", p.to.name, strings.Join(details, ", "))
	}
}

var xferRedirRe = regexp.MustCompile(`(?m)^[ \t]*redir[ \t]+(?:@\S+[ \t]+)?(\S+)`)

// scanProxy lists what is set for a domain in its Caddy file, all of it stays in the same file
func (p *xferPlan) scanProxy() {
	var details []string
	for _, d := range p.domains {
		s := conf.Read(xferEtc + "/caddy/domains/" + d.name + ".conf")
		if s == "" {
			p.block("%s has no Caddy file.", d.name)
			continue
		}
		var has []string
		if m := xferRedirRe.FindStringSubmatch(s); m != nil {
			has = append(has, "redirect to "+strings.TrimSuffix(m[1], "{uri}"))
		}
		if strings.Contains(s, "SecRuleEngine On") {
			has = append(has, "WAF on")
		} else if strings.Contains(s, "SecRuleEngine DetectionOnly") {
			has = append(has, "WAF monitor only")
		}
		for _, l := range strings.Split(s, "\n") {
			if rlCustomRe.MatchString(l) {
				has = append(has, "custom rate limit")
				break
			} else if strings.TrimSpace(l) == "# ratelimit off" {
				has = append(has, "no rate limit")
				break
			}
		}
		if strings.Contains(s, "import botcontrol_") {
			has = append(has, "bot policy")
		}
		if strings.Contains(s, "Strict-Transport-Security") {
			has = append(has, "HSTS")
		}
		if strings.Contains(s, "/ssl/custom/") {
			has = append(has, "custom SSL")
		}
		has = append(has, "SSL", "access log")
		details = append(details, d.name+": "+strings.Join(has, ", "))
	}
	p.add("proxy", "Proxy settings", details)
	a, b := xferDenied(conf.Read(p.from.denyFile())), xferDenied(conf.Read(p.to.denyFile()))
	slices.Sort(a)
	slices.Sort(b)
	if !p.to.isNew && !slices.Equal(a, b) || p.to.isNew && len(a) > 0 {
		p.warn("The IP blocker is set per user, after the transfer the list of %s is used instead of the one of %s.", p.to.name, p.from.name)
	}
}

func (p *xferPlan) scanDNS() {
	var details []string
	for _, d := range p.domains {
		zone := conf.Read(xferZones + "/" + d.name + ".zone")
		if zone == "" {
			continue
		}
		s := d.name
		if n := strings.Count(zone, "webcall="); n > 0 {
			s += fmt.Sprintf(", %d Dynamic DNS", n)
		}
		if xferSigned(d.name) {
			s += ", DNSSEC"
		}
		details = append(details, s)
	}
	p.add("dns", "DNS zones", details)
	if a, b := p.from.dedicatedIP(), p.to.dedicatedIP(); a != b {
		p.warn("The IP address changes from %s to %s. Zones on this server are updated, DNS hosted elsewhere has to be changed by hand.", xferOr(a, "the shared one"), xferOr(b, "the shared one"))
	}
}

func (a *xferAccount) dedicatedIP() string {
	var o struct {
		IP string `json:"ip"`
	}
	json.Unmarshal([]byte(conf.Read(xferEtc+"/openpanel/core/users/"+a.name+"/ip.json")), &o)
	return o.IP
}

func (p *xferPlan) scanMail() {
	// first word of each line, the address up to the separator the file uses
	addresses := func(file string) []string {
		var out []string
		for _, l := range conf.Lines(xferMail + "/" + file) {
			a, _, _ := strings.Cut(strings.TrimSpace(l), "|")
			a = strings.ToLower(text.Field(a, 1))
			if _, d, ok := strings.Cut(a, "@"); ok && !strings.HasPrefix(a, "#") {
				out = append(out, strings.TrimSuffix(d, "/")+"\t"+a)
			}
		}
		return out
	}
	pick := func(file string) []string {
		var out []string
		for _, l := range addresses(file) {
			if d, a, _ := strings.Cut(l, "\t"); p.moves(d) {
				out = append(out, a)
			}
		}
		return out
	}
	accounts := pick("postfix-accounts.cf")
	p.mail = accounts
	if len(accounts) > 0 && !strings.HasPrefix(xferStore(), "/") {
		p.block("Emails are stored in the home folders of users, domains with email accounts can't be transferred with that storage.")
	}
	p.add("emails", "Email accounts with their messages, filters and quotas", accounts)
	p.add("aliases", "Email aliases", pick("postfix-virtual.cf"))
	var other []string
	for _, l := range pick("postfix-regex.cf") {
		_, d, _ := strings.Cut(strings.TrimSuffix(l, "/"), "@")
		other = append(other, "default address of "+d)
	}
	for _, d := range p.domains {
		if conf.IsDir(xferMail + "/opendkim/keys/" + d.name) {
			other = append(other, "DKIM key of "+d.name)
		}
	}
	p.add("mail_settings", "Email settings", other)
	have := 0
	for _, l := range addresses("postfix-accounts.cf") {
		d, _, _ := strings.Cut(l, "\t")
		if slices.ContainsFunc(p.to.domains, func(o xferDomain) bool { return o.name == d }) {
			have++
		}
	}
	p.limit("emails", have, len(accounts))
}

func (p *xferPlan) scanFTP(dirs []string) {
	var details []string
	for _, f := range p.from.ftpRows() {
		if _, d, _ := strings.Cut(strings.ToLower(f[0]), "@"); !p.moves(d) {
			continue
		}
		details = append(details, f[0])
		if !slices.ContainsFunc(dirs, func(o string) bool { return xferUnder(f[2], o) }) {
			p.warn("The FTP account %s opens %s, which doesn't move. It gets the document root of its domain.", f[0], f[2])
		}
	}
	p.add("ftp", "FTP accounts", details)
	p.limit("ftp", len(p.to.ftpRows()), len(details))
}

func (p *xferPlan) print() {
	fmt.Printf("Transfer of %s from %s to %s\n", p.domain, p.from.name, p.to.name)
	if len(p.items) > 0 {
		fmt.Println("\nMoves with the domain:")
	}
	for _, it := range p.items {
		fmt.Printf("  %s: %d\n", it.label, it.count)
		for _, d := range it.details {
			fmt.Println("    - " + d)
		}
	}
	for _, s := range []struct {
		title string
		list  []string
	}{{"Check before the transfer:", p.warnings}, {"The transfer is not possible:", p.blockers}} {
		if len(s.list) > 0 {
			fmt.Println("\n" + s.title)
		}
		for _, l := range s.list {
			fmt.Println("  - " + l)
		}
	}
}

func (p *xferPlan) json() string {
	list := func(s []string) []any {
		out := []any{}
		for _, v := range s {
			out = append(out, v)
		}
		return out
	}
	items := []any{}
	for _, it := range p.items {
		items = append(items, ojson.New().Set("key", it.key).Set("label", it.label).Set("count", it.count).Set("details", list(it.details)))
	}
	return ojson.Compact(ojson.New().Set("domain", p.domain).Set("from", p.from.name).Set("to", p.to.name).Set("possible", len(p.blockers) == 0).
		Set("bytes", p.bytes).Set("files", p.files).Set("items", items).Set("warnings", list(p.warnings)).Set("blockers", list(p.blockers)))
}
