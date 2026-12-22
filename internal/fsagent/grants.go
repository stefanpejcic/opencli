package fsagent

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"opencli/internal/grant"
	"opencli/internal/owner"
)

// ErrNoGrant answers a request for an account nobody logged in to, the panel sends the grant it holds and asks again
var ErrNoGrant = syscall.ENOKEY

var enforce = struct {
	sync.Mutex
	at time.Time
	on bool
}{}

// enforced is grant.Enforced, looked at every 5 s
func enforced() bool {
	enforce.Lock()
	defer enforce.Unlock()
	if time.Since(enforce.at) > 5*time.Second {
		enforce.on, enforce.at = grant.Enforced(), time.Now()
	}
	return enforce.on
}

// account is the user an account's agent serves, "" for the system agent
func (a *Agent) account() string {
	if a.system != nil {
		return ""
	}
	return filepath.Base(a.Home)
}

// addGrant keeps a grant the panel sent, an account's agent only takes its own account's
func (a *Agent) addGrant(g string) error {
	c, err := grant.ParseFull(g, time.Now())
	if err != nil {
		return syscall.EACCES
	}
	if u := a.account(); u != "" && c.Context() != u {
		return syscall.EACCES
	}
	_, err = a.grants.Add(g, time.Now())
	return err
}

// permit decides whether a request may run: an account's agent needs its account's grant, the system agent the grant
// of the account a path belongs to, or any grant for the files shared by all accounts
func (a *Agent) permit(r Request) error {
	if r.Op == "ping" || r.Op == "grant" || !enforced() {
		return nil
	}
	now := time.Now()
	if u := a.account(); u != "" {
		if a.grants.HasContext(u, now) {
			return nil
		}
		return ErrNoGrant
	}
	paths := []string{r.Path}
	if r.Path2 != "" && r.Op != "symlink" {
		paths = append(paths, r.Path2)
	}
	for _, p := range paths {
		if err := a.permitPath(r, filepath.Clean(p), now); err != nil {
			return err
		}
	}
	return nil
}

// permitPath is permit for one path of the system agent. Writes are refused unless a rule here allows them
func (a *Agent) permitPath(r Request, c string, now time.Time) error {
	write := !readOnly(r)
	if m := homeFileRE.FindStringSubmatch(c); m != nil {
		if !a.grants.HasContext(m[1], now) {
			return ErrNoGrant
		}
		return nil
	}
	if under(c, mailConfigDir) {
		// the default addresses are the one shared file the panel writes, in place
		switch {
		case write && (c != mailDefaults || r.Op != "open"), c != mailConfigDir && !slices.Contains(mailConfigFiles, strings.TrimPrefix(c, mailConfigDir+"/")):
			return syscall.EACCES
		case write:
			return a.anyLogin(now)
		}
		return nil
	}
	if under(c, sslDir) {
		return permitSSL(r, c)
	}
	if u := accountOf(c); u != "" {
		// OpenAdmin's login-as token, the broker reads it for a login, the panel never
		if under(c, coreUsersDir) && filepath.Base(c) == "logintoken.txt" {
			return syscall.EACCES
		}
		// root's FTP server takes uids and homes from here
		if write && under(c, ftpUsersDir) {
			return syscall.EACCES
		}
		if a.grants.Account(u, now) == "" {
			return ErrNoGrant
		}
		return nil
	}
	names, ok := domainsOf(c)
	switch {
	case ok:
		u, err := firstOwner(names)
		if err != nil {
			return err
		}
		if u != "" {
			if a.grants.Account(u, now) == "" {
				return ErrNoGrant
			}
			return nil
		}
		// nobody's: whether it's there is all the panel asks
		if r.Op == "stat" || r.Op == "lstat" {
			return nil
		}
		return syscall.EACCES
	case write && r.Op == "mkdirall" && c == cacheSpeedDir:
		return a.anyLogin(now)
	case write:
		return syscall.EACCES
	case wafSharedLog.MatchString(c):
		return a.anyLogin(now)
	}
	// files of all accounts, read before anyone logged in as well (the login page)
	return nil
}

// anyLogin is for what isn't one account's: some login has to be live
func (a *Agent) anyLogin(now time.Time) error {
	if len(a.grants.Users(now)) == 0 {
		return ErrNoGrant
	}
	return nil
}

// permitSSL lets the panel see which certificates exist and read them, never a change and no key but the one of the
// panel's own domain, which it serves HTTPS with
func permitSSL(r Request, c string) error {
	switch r.Op {
	case "stat", "lstat":
		return nil
	case "open":
		if b := filepath.Base(c); readOnly(r) && (strings.HasSuffix(b, ".crt") || b == "fullchain.pem") {
			return nil
		}
		if readOnly(r) && isPanelKey(c) {
			return nil
		}
	}
	return syscall.EACCES
}

// isPanelKey is for where the panel looks for its key, the domain comes from the Caddyfile that only root writes
func isPanelKey(c string) bool {
	for _, d := range panelDomains() {
		custom := filepath.Join(sslDir, "custom", d)
		if c == filepath.Join(custom, "key.pem") || c == filepath.Join(custom, d+".key") ||
			c == filepath.Join(sslDir, "acme-v02.api.letsencrypt.org-directory", d, d+".key") {
			return true
		}
	}
	return false
}

// panelDomains are the server's hostname, its IP (it has a certificate too, for a server without a domain) and the domain of its own the panel may have
func panelDomains() []string {
	b, err := os.ReadFile(caddyfile)
	if err != nil {
		return nil
	}
	var out []string
	in := false
	for _, l := range strings.Split(string(b), "\n") {
		switch {
		case strings.Contains(l, "# START HOSTNAME DOMAIN #"), strings.Contains(l, "# START USERPANEL DOMAIN #"), strings.Contains(l, "# START HOSTNAME IP #"):
			in = true
		case strings.Contains(l, "# END HOSTNAME DOMAIN #"), strings.Contains(l, "# END USERPANEL DOMAIN #"), strings.Contains(l, "# END HOSTNAME IP #"):
			in = false
		case in:
			if m := siteLine.FindStringSubmatch(l); m != nil {
				out = append(out, m[1])
			}
		}
	}
	return out
}

// caddyfile is a var for the tests
var caddyfile = "/etc/openpanel/caddy/Caddyfile"

// siteLine is "example.net {" at the start of a line, not one with a scheme or a directive in a block
var siteLine = regexp.MustCompile(`^([a-z0-9][a-z0-9.-]*\.[a-z0-9-]+)(?::[0-9]+)?\s*\{`)

const (
	coreUsersDir  = "/etc/openpanel/openpanel/core/users"
	ftpUsersDir   = "/etc/openpanel/ftp/users"
	sslDir        = "/etc/openpanel/caddy/ssl"
	websitesDir   = "/etc/openpanel/openpanel/websites"
	cacheSpeedDir = websitesDir + "/cache_speed"
	mailConfigDir = "/usr/local/mail/openmail/docker-data/dms/config"
	mailDefaults  = mailConfigDir + "/postfix-regex.cf"
)

// mailConfigFiles are the mail server files the panel reads, the rest of that dir (every mailbox's password hash) it never gets
var mailConfigFiles = []string{"postfix-regex.cf", "postfix-send-access.cf", "postfix-receive-access.cf"}

// accountDirs hold a folder per account, domainDirs a folder per domain, domainFileDirs files named after one
var (
	accountDirs    = []string{coreUsersDir, ftpUsersDir, "/var/log/caddy/stats"}
	domainDirs     = []string{"/var/mail", "/var/log/caddy/domlogs"}
	domainFileDirs = []string{"/etc/openpanel/caddy/domains", "/etc/openpanel/caddy/suspended_domains", "/etc/bind/zones/backups", "/etc/bind/zones", "/var/log/caddy/coraza_waf"}
	// example.com.conf, example.com.zone.20261117091147, example.com.log.2.gz
	domainSuffix = regexp.MustCompile(`\.(conf|zone|json|log)(\.|$)`)
	// wafSharedLog and its rotated copies hold every domain's entries
	wafSharedLog = regexp.MustCompile(`^/var/log/caddy/coraza_waf/all\.log(\.[0-9]+(\.gz)?)?$`)
)

func under(c, dir string) bool { return c == dir || strings.HasPrefix(c, dir+"/") }

// entry is the name right under one of dirs that c is or is in, "" for none
func entry(c string, dirs []string) (dir, name string) {
	for _, d := range dirs {
		if rest, ok := strings.CutPrefix(c, d+"/"); ok {
			name, _, _ = strings.Cut(rest, "/")
			return d, name
		}
	}
	return "", ""
}

// accountOf is the account whose folder c is or is in
func accountOf(c string) string {
	_, u := entry(c, accountDirs)
	// core/users/.gitkeep, no account starts with a dot
	if strings.HasPrefix(u, ".") {
		return ""
	}
	return u
}

// domainsOf lists the domains c may belong to, the likeliest first. ok is false for a path that isn't one domain's
func domainsOf(c string) (names []string, ok bool) {
	if _, n := entry(c, domainDirs); n != "" {
		return []string{n}, true
	}
	if wafSharedLog.MatchString(c) {
		return nil, false
	}
	if d, n := entry(c, domainFileDirs); n != "" && c != "/etc/bind/zones/backups" && filepath.Dir(c) == d {
		return withoutSuffix(n), true
	}
	if rest, found := strings.CutPrefix(c, websitesDir+"/"); found && c != cacheSpeedDir {
		// history is by day and only opencli's
		if n := strings.TrimPrefix(rest, "cache_speed/"); !strings.Contains(n, "/") {
			for _, site := range withoutSuffix(n) {
				// a site in a folder is example.com_blog
				names = append(names, site)
				for i := strings.LastIndexByte(site, '_'); i > 0; i = strings.LastIndexByte(site[:i], '_') {
					names = append(names, site[:i])
				}
			}
		}
		return names, true
	}
	return nil, false
}

// withoutSuffix is every domain a file name can stand for, the longest first: .zone and .log are also fine inside a domain
func withoutSuffix(name string) []string {
	var out []string
	m := domainSuffix.FindAllStringIndex(name, -1)
	for i := len(m) - 1; i >= 0; i-- {
		out = append(out, name[:m[i][0]])
	}
	return out
}

// firstOwner is the owner of the first of names somebody owns. An unanswered lookup refuses, it could be another account's
func firstOwner(names []string) (string, error) {
	for _, n := range names {
		if !strings.Contains(n, ".") {
			continue
		}
		u, err := owner.Domain(n)
		if err != nil {
			return "", syscall.EIO
		}
		if u != "" {
			return u, nil
		}
	}
	return "", nil
}

// ownDir splits a path inside an account's or a domain's folder into the folder and the rest. The files in it may be the
// account's, so a link there must not lead to the folder next to it
func ownDir(c string) (dir, rest string, ok bool) {
	for _, dirs := range [][]string{accountDirs, domainDirs} {
		if d, n := entry(c, dirs); n != "" {
			dir = d + "/" + n
			rest, ok = strings.CutPrefix(c, dir+"/")
			return dir, rest, ok
		}
	}
	return "", "", false
}

func readOnly(r Request) bool {
	switch r.Op {
	case "stat", "lstat", "readdir", "readlink":
		return true
	case "open":
		return r.Flag&(syscall.O_WRONLY|syscall.O_RDWR|syscall.O_CREAT|syscall.O_TRUNC|syscall.O_APPEND) == 0
	}
	return false
}
