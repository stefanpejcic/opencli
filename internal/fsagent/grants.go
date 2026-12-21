package fsagent

import (
	"path/filepath"
	"regexp"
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
		c := filepath.Clean(p)
		// OpenAdmin's login-as token, the broker reads it for a login, the panel never
		if strings.HasPrefix(c, "/etc/openpanel/openpanel/core/users/") && filepath.Base(c) == "logintoken.txt" {
			return syscall.EACCES
		}
		if !mailConfigOK(c) {
			return syscall.EACCES
		}
		if m := homeFileRE.FindStringSubmatch(c); m != nil {
			if !a.grants.HasContext(m[1], now) {
				return ErrNoGrant
			}
			continue
		}
		if u := systemOwner(c); u != "" {
			if a.grants.Account(u, now) == "" {
				return ErrNoGrant
			}
			continue
		}
		// files of all accounts: read before anyone logged in (the login page), written only with some login
		if !readOnly(r) && len(a.grants.Users(now)) == 0 {
			return ErrNoGrant
		}
	}
	return nil
}

// accountDirs hold a folder per account, domainDirs a file or folder per domain
var (
	accountDirs = []string{"/etc/openpanel/openpanel/core/users/", "/etc/openpanel/ftp/users/"}
	domainDirs  = []string{
		"/etc/openpanel/caddy/domains/", "/etc/openpanel/caddy/suspended_domains/", "/etc/openpanel/caddy/ssl/",
		"/etc/bind/zones/backups/", "/etc/bind/zones/", "/var/mail/", "/var/log/caddy/domlogs/",
		"/var/log/caddy/coraza_waf/", "/var/log/caddy/stats/", "/etc/openpanel/openpanel/websites/",
	}
	// a domain's file: example.com.conf, example.com.zone.20261117091147, example.com.json, example.com.log
	domainSuffix = regexp.MustCompile(`\.(conf|zone|json|log)(\.[0-9A-Za-z.]+)?$`)
)

// systemOwner is the account a path outside homes belongs to, "" for files of all accounts or of a domain nobody owns
func systemOwner(c string) string {
	for _, d := range accountDirs {
		if rest, ok := strings.CutPrefix(c, d); ok {
			u, _, _ := strings.Cut(rest, "/")
			if u != "" && u != "." && u != ".." {
				return u
			}
			return ""
		}
	}
	for _, d := range domainDirs {
		rest, ok := strings.CutPrefix(c, d)
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(rest, "/")
		if name == "" || !strings.Contains(name, ".") {
			return ""
		}
		if u := owner.Domain(name); u != "" {
			return u
		}
		if base := domainSuffix.ReplaceAllString(name, ""); base != name {
			return owner.Domain(base)
		}
		return ""
	}
	return ""
}

const mailConfigDir = "/usr/local/mail/openmail/docker-data/dms/config"

// mailConfigFiles are the mail server files the panel uses, the rest of that dir (every mailbox's password hash) it never gets
var mailConfigFiles = []string{"postfix-regex.cf", "postfix-send-access.cf", "postfix-receive-access.cf"}

func mailConfigOK(c string) bool {
	rest, ok := strings.CutPrefix(c, mailConfigDir+"/")
	if !ok {
		return true
	}
	if strings.Contains(rest, "/") {
		return false
	}
	// a temp file of an atomic write starts with the name
	for _, f := range mailConfigFiles {
		if strings.HasPrefix(strings.TrimPrefix(rest, "."), f) {
			return true
		}
	}
	return false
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
