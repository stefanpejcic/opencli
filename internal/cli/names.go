package cli

import (
	"strings"

	"opencli/internal/rx"
)

// a name ends up in file paths and in arguments of other commands, so ".." or a slash in it would reach another account's files

var (
	userNameRe = rx.New(`^[A-Za-z0-9_.-]+$`)
	siteNameRe = rx.New("^[^][:space:][:cntrl:]'\"\\\\$;|&<>*?`(){}[]+$")

	namesUser = words(`user-2fa user-block_ip user-change_plan user-check user-daily_summary user-delete user-email user-error_report user-ip user-litespeed
		user-login user-loginlog user-mcp user-password user-rename user-report user-suspend user-unsuspend user-varnish websites-scan websites-user php-default
		php-listen php-snuffleupagus files-fix_permissions files-malware_scan docker-collect_stats docker-logs docker podman domains-user domains-stats email-usage
		ftp-connections ftp-list`)
	// a site can be domain/folder
	namesSite = words(`domains-add domains-delete domains-dnssec domains-docroot domains-edit domains-hsts domains-ssl domains-suspend domains-test domains-unsuspend
		domains-update_ns domains-varnish domains-whoowns php-domain websites-pagespeed websites-secure websites-update websites-vulnerability`)
	dnsSite = words("check reload show create delete default repair count")
)

func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

func siteOK(v string) bool {
	return siteNameRe.MatchString(v) && !strings.Contains(v, "..") && !strings.HasPrefix(v, "/")
}

// BadName tells what is wrong with the account or domain a command is for, "" when it's fine. Options and missing names are left to the command
func BadName(command string, args []string) string {
	user, site := "", ""
	arg := func(i int) string {
		if v := Arg(args, i); !strings.HasPrefix(v, "-") {
			return v
		}
		return ""
	}
	switch {
	case namesUser[command]:
		user = arg(0)
	case namesSite[command]:
		site = arg(0)
	case command == "domains-dns" && dnsSite[Arg(args, 0)], command == "email-sni" && Arg(args, 0) == "remove", command == "waf" && Arg(args, 0) == "domain":
		site = arg(1)
	case command == "waf" && Arg(args, 0) == "user":
		user = arg(1)
	case command == "domains-cloudflare" && len(args) > 1:
		for i := range args[1:] {
			if v := arg(i + 1); v != "" && !siteOK(v) {
				return "'" + v + "' is not a valid domain name."
			}
		}
	}
	if user != "" && (!userNameRe.MatchString(user) || strings.Trim(user, ".") == "") {
		return "'" + user + "' is not a valid username."
	}
	if site != "" && !siteOK(site) {
		return "'" + site + "' is not a valid domain name."
	}
	return ""
}
