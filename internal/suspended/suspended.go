// Package suspended refuses commands that would change something of a suspended account.
package suspended

import (
	"os"
	"slices"
	"strings"

	"opencli/internal/cli"
	"opencli/internal/db"
	"opencli/internal/domainlock"
	"opencli/internal/rx"
)

// Target is the account or the domains a command changes, nothing for commands that only read or are meant for suspended accounts too
type Target struct {
	User    string
	Domains []string
}

func user(name string) Target {
	if strings.HasPrefix(name, "-") {
		return Target{}
	}
	return Target{User: name}
}

func domain(names ...string) Target {
	t := Target{}
	for _, n := range names {
		if n = n[strings.LastIndex(n, "@")+1:]; n != "" && !strings.HasPrefix(n, "-") {
			t.Domains = append(t.Domains, strings.ToLower(n))
		}
	}
	return t
}

// after is the value of a flag like --account
func after(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 {
		return cli.Arg(args, i+1)
	}
	return ""
}

func plain(args []string) []string {
	return slices.DeleteFunc(slices.Clone(args), func(a string) bool { return strings.HasPrefix(a, "--") })
}

// Of tells what a command changes
func Of(command string, args []string) Target {
	arg := func(i int) string { return cli.Arg(args, i) }
	none := Target{}
	switch command {
	case "user-rename", "user-block_ip", "user-mcp", "user-litespeed",
		"php-default", "php-snuffleupagus", "websites-scan":
		return user(arg(0))
	case "files-fix_permissions":
		if !slices.Contains(args, "--all") {
			return user(cli.Arg(plain(args), 0))
		}
	case "user-varnish", "user-ip":
		if arg(1) != "" {
			return user(arg(0))
		}
	case "user-login":
		if !slices.Contains(args, "--delete") {
			return user(arg(0))
		}
	case "user-backup":
		return user(after(args, "--account"))
	case "user-transfer":
		// the cluster runs these two for an account it already moved
		if !slices.Contains(args, "--undo") && !slices.Contains(args, "--mail-only") {
			return user(after(args, "--account"))
		}
	case "ftp-add":
		return user(arg(3))
	case "ftp-password", "ftp-path":
		return user(arg(2))
	case "ftp-delete":
		return user(arg(1))
	case "ftp-quota":
		if p := plain(args); len(p) > 1 {
			return user(p[len(p)-1])
		}
	case "domains-add":
		return user(arg(1))
	case "domains-varnish":
		if arg(1) == "on" || arg(1) == "off" {
			return domain(arg(0))
		}
	case "domains-ssl":
		if slices.Contains([]string{"auto", "selfsigned", "custom"}, arg(1)) || strings.HasPrefix(arg(1), "/") {
			return domain(arg(0))
		}
	case "domains-hsts":
		if arg(1) != "" {
			return domain(arg(0))
		}
	case "domains-cloudflare":
		if arg(0) == "enable" || arg(0) == "disable" {
			return domain(slices.DeleteFunc(slices.Clone(args[1:]), func(a string) bool { return a == "-y" })...)
		}
	case "domains-ratelimit":
		return ofRatelimit(plain(args), after(args, "--user"))
	case "domains-docroot":
		if p := plain(args); cli.Arg(p, 1) == "update" {
			return domain(p[0])
		}
	case "domains-dns":
		if arg(0) == "create" || arg(0) == "delete" || arg(0) == "default" {
			return domain(arg(1))
		}
	case "domains-dnssec":
		if arg(1) != "--check" {
			return domain(arg(0))
		}
	case "domains-update_ns", "domains-suspend", "domains-unsuspend":
		return domain(arg(0))
	case "php-domain":
		if arg(1) == "--update" {
			return domain(arg(0))
		}
	case "websites-secure":
		if strings.HasPrefix(arg(1), "--rules") || arg(1) == "--disable-all" {
			return domain(arg(0))
		}
	case "email-setup":
		return ofEmail(plain(args))
	}
	return none
}

func ofRatelimit(p []string, name string) Target {
	if len(p) < 2 || slices.Contains([]string{"status", "stats", "default", "trusted"}, p[0]) {
		return Target{}
	}
	t := Target{User: name}
	for _, a := range p {
		if strings.Contains(a, ".") && a != name {
			t.Domains = append(t.Domains, strings.ToLower(a))
		}
	}
	return t
}

// deleting and restricting an address stays possible, both only take something away
func ofEmail(p []string) Target {
	switch cli.Arg(p, 0) + " " + cli.Arg(p, 1) {
	case "email add", "email update", "quota set", "quota del", "alias add":
		return domain(cli.Arg(p, 2))
	case "email restrict":
		if cli.Arg(p, 2) == "del" {
			return domain(cli.Arg(p, len(p)-1))
		}
	case "config dkim":
		if cli.Arg(p, 2) == "domain" {
			return domain(cli.Arg(p, 3))
		}
	}
	return Target{}
}

var nameRe = rx.New(`^SUSPENDED_[0-9]{14}_`)

// a var for tests
var query = db.Rows

// find is the first suspended account a target belongs to
func find(t Target) string {
	if t.User != "" {
		u := db.Escape(t.User)
		found := ""
		for _, r := range query("SELECT username FROM users WHERE username='" + u + "' OR server='" + u + "' OR (username REGEXP '^SUSPENDED_[0-9]{14}_' AND SUBSTRING(username, 26)='" + u + "')") {
			if nameRe.MatchString(r[0]) {
				found = nameRe.ReplaceAllString(r[0], "")
			} else if r[0] == t.User {
				return ""
			}
		}
		if found != "" {
			return found
		}
	}
	if len(t.Domains) == 0 {
		return ""
	}
	var in []string
	for _, d := range t.Domains {
		in = append(in, "'"+db.Escape(d)+"'")
	}
	for _, r := range query("SELECT u.username FROM domains d JOIN users u ON u.id = d.user_id WHERE d.domain_url IN (" + strings.Join(in, ",") + ")") {
		if nameRe.MatchString(r[0]) {
			return nameRe.ReplaceAllString(r[0], "")
		}
	}
	return ""
}

// commands that take care of suspended accounts themselves, whatever they run may change them
const passEnv = "OPENCLI_SUSPENDED_OK"

var handles = []string{"user-suspend", "user-unsuspend", "user-delete", "user-restore", "user-transfer", "user-change_plan", "plan-apply", "domains-delete", "server-migrate", "update"}

// Blocks is the message for a command that may not run, empty when it may
func Blocks(command string, args []string) string {
	if os.Getenv(passEnv) == "1" {
		return ""
	}
	if name := find(Of(command, args)); name != "" {
		return "Error: User '" + name + "' is suspended, unsuspend the account first."
	}
	// deleting the domain and adding it again would lift what the administrator suspended
	if command == "domains-delete" && os.Getenv("OPENCLI_CALLER") == "openpanel" && domainlock.ByAdmin(strings.ToLower(cli.Arg(args, 0))) {
		return "Error: Domain '" + args[0] + "' was suspended by the administrator and can't be deleted."
	}
	if why := locked(command, args); why != "" {
		return why
	}
	if slices.Contains(handles, command) {
		os.Setenv(passEnv, "1")
	}
	return ""
}

// locked is for one suspended service of a domain, a new account or password would open it again
func locked(command string, args []string) string {
	service, name, t := domainlock.Mail, "Email", Target{}
	switch {
	case command == "php-domain" && cli.Arg(args, 1) == "--update", command == "domains-docroot" && cli.Arg(plain(args), 1) == "update":
		if d := cli.Arg(plain(args), 0); domainlock.WebSuspended(d) {
			return "Error: The website of domain '" + d + "' is suspended, unsuspend the domain first."
		}
	case command == "ftp-add":
		service, name, t = domainlock.FTP, "FTP", domain(cli.Arg(args, 0))
	case command == "email-setup" && cli.Arg(plain(args), 0) != "config":
		t = ofEmail(plain(args))
	}
	for _, d := range t.Domains {
		if domainlock.Load(d).Has(service) {
			return "Error: " + name + " of domain '" + d + "' is suspended, unsuspend the domain first."
		}
	}
	return ""
}

// Domains are the domains of all suspended accounts, for commands that change every domain
func Domains() map[string]bool {
	m := map[string]bool{}
	for _, r := range query("SELECT d.domain_url FROM domains d JOIN users u ON u.id = d.user_id WHERE u.username REGEXP '^SUSPENDED_[0-9]{14}_'") {
		m[r[0]] = true
	}
	return m
}
