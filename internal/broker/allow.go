// ##############################################################################
// Script Name: internal/broker/allow.go
// Description: The opencli commands and argument shapes the OpenPanel container may ask the broker for.
// Usage: broker.Check(args)
// Author: Stefan Pejcic
// Created: 21.12.2026
// Last Modified: 21.12.2026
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

package broker

import (
	"errors"
	"fmt"
	"strings"

	"opencli/internal/rx"
)

// kind checks one value
type kind func(string) bool

var (
	domainRe = rx.New(`^(?i)[a-z0-9_]([a-z0-9_-]{0,62})(\.[a-z0-9_]([a-z0-9_-]{0,62}))+\.?$`)
	userRe   = rx.New(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)
	emailRe  = rx.New(`^[^\s@"'\\/]{1,64}@[A-Za-z0-9_.-]{1,253}$`)
	wordRe   = rx.New(`^[a-z][a-z0-9_-]{0,40}$`)
	numRe    = rx.New(`^[0-9]{1,12}$`)
	lookupRe = rx.New(`^https?://[A-Za-z0-9.:\[\]-]+(/[A-Za-z0-9._~:/?=&%{}-]*)?$`)
	quotaRe  = rx.New(`^(?i)[0-9]+(\.[0-9]+)?\s?[KMGT]?B?$|^unlimited$|^0$`)
	ipListRe = rx.New(`^[0-9A-Fa-f:.,/ ]*$`)
	ruleRe   = rx.New(`^[A-Za-z0-9_ .-]*$`)
	phpRe    = rx.New(`^[0-9]\.[0-9]{1,2}$`)
	snapRe   = rx.New(`^[0-9a-f]{8,64}$`)
	relRe    = rx.New(`^[^\x00\n\r]*$`)
)

func clean(s string) bool { return !strings.ContainsAny(s, "\x00\n\r") }

func domain(s string) bool { return len(s) <= 253 && domainRe.MatchString(s) }

// .onion alone makes a new Tor address
func newDomain(s string) bool { return s == ".onion" || domain(s) }
func username(s string) bool  { return userRe.MatchString(s) }
func email(s string) bool {
	return len(s) <= 320 && emailRe.MatchString(s) && !strings.HasPrefix(s, "-") && strings.Trim(s[:strings.IndexByte(s, '@')], ".") != ""
}
func num(s string) bool   { return numRe.MatchString(s) }
func quota(s string) bool { return len(s) <= 32 && quotaRe.MatchString(s) }

// secret is a password, anything printable on one line, it may start with "-" since it sits in a fixed position
func secret(s string) bool { return s != "" && len(s) <= 4096 && clean(s) }

// text is free text for notifications and searches, one line
func text(s string) bool { return len(s) <= 4096 && clean(s) }

// htmlPath is a path the account gave inside its own docroot volume, opencli reads it through tenantfs
func htmlPath(s string) bool {
	return strings.HasPrefix(s, "/var/www/html/") && !strings.Contains(s, "..") && len(s) <= 4096 && clean(s)
}

// site is a domain, or a domain and the folder a site lives in
func site(s string) bool {
	d, rest, _ := strings.Cut(s, "/")
	return domain(d) && !strings.Contains(rest, "..") && len(rest) <= 1024 && clean(rest)
}

// lookupURL is a plain web address without spaces or quotes
func lookupURL(s string) bool { return len(s) <= 512 && lookupRe.MatchString(s) }

func ipList(s string) bool { return len(s) <= 8192 && ipListRe.MatchString(s) }
func rules(s string) bool  { return len(s) <= 4096 && ruleRe.MatchString(s) }

// relPath is relative to the account's docroot volume
func relPath(s string) bool {
	return !strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "-") && !strings.Contains(s, "..") && len(s) <= 4096 && relRe.MatchString(s)
}

// ftpPath is what the panel passes after cleanFTPPath, the docroot or a folder in it
func ftpPath(s string) bool { return s == "/var/www/html" || htmlPath(s) }

// ftpUser is user@domain, the panel's own form for FTP accounts
func ftpUser(s string) bool { return email(s) || username(s) }

func snapshot(s string) bool { return snapRe.MatchString(s) }

// snapPath is a folder in a backup the panel may list, mail and dumps are left out
func snapPath(s string) bool {
	if s != "/dns" && s != "/vhosts" && s != "/html" && !strings.HasPrefix(s, "/html/") {
		return false
	}
	for _, p := range strings.Split(s, "/") {
		if p == ".." || p == "." {
			return false
		}
	}
	return len(s) <= 4096 && clean(s)
}

// snapItem is a path, database, mailbox or domain, opencli looks it up in the backup itself
func snapItem(s string) bool { return s != "" && len(s) <= 4200 && clean(s) }

func lit(words ...string) kind {
	return func(s string) bool {
		for _, w := range words {
			if s == w {
				return true
			}
		}
		return false
	}
}

// spec is one allowed shape: fixed positionals, then flags in any order
type spec struct {
	pos []kind
	// "--x" alone, "--x=" with a value checked by the kind, "--x " with the value as the next arg
	flags map[string]kind
}

var noValue kind = nil

func (s spec) match(args []string) error {
	if len(args) < len(s.pos) {
		return errors.New("missing arguments")
	}
	for i, k := range s.pos {
		if !k(args[i]) {
			return fmt.Errorf("argument %d not allowed", i+1)
		}
	}
	rest := args[len(s.pos):]
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		if k, ok := s.flags[a]; ok && k == nil {
			continue
		}
		if name, val, eq := strings.Cut(a, "="); eq {
			if k, ok := s.flags[name+"="]; ok && k(val) {
				continue
			}
			return fmt.Errorf("option %s not allowed", name)
		}
		if k, ok := s.flags[a+" "]; ok {
			if i+1 < len(rest) && k(rest[i+1]) {
				i++
				continue
			}
			return fmt.Errorf("value of %s not allowed", a)
		}
		return fmt.Errorf("argument %q not allowed", short(a))
	}
	return nil
}

func short(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}

func f(names ...string) map[string]kind {
	m := map[string]kind{}
	for _, n := range names {
		m[n] = noValue
	}
	return m
}

func with(m map[string]kind, name string, k kind) map[string]kind {
	m[name] = k
	return m
}

// allowed is every command the panel runs, with the shapes it uses them in
var allowed = map[string][]spec{
	// startup and the system info box
	"domain":    {{}},
	"port":      {{}},
	"version":   {{}},
	"--version": {{}},
	"admin":     {{pos: []kind{lit("port")}}},

	"domains-add": {{pos: []kind{newDomain, username}, flags: with(with(with(with(with(f("--skip_containers", "--debug"),
		"--docroot ", htmlPath), "--php_version ", phpRe.MatchString), "--hs_ed25519_public_key ", htmlPath), "--hs_ed25519_secret_key ", htmlPath),
		"--docroot=", htmlPath)}},
	"domains-delete":  {{pos: []kind{domain}}},
	"domains-ssl":     {{pos: []kind{domain, lit("status", "info", "auto")}}, {pos: []kind{domain, lit("custom"), htmlPath, htmlPath}}},
	"domains-dns":     {{pos: []kind{lit("default"), domain}, flags: f("-y")}},
	"domains-docroot": {{pos: []kind{domain}}, {pos: []kind{domain, lit("update"), htmlPath}}},
	// the password comes on stdin
	"password_breach_check": {{}},
	"domains-suspend":       {{pos: []kind{domain}, flags: with(f("--by=user"), "--comment=", text)}},
	"domains-unsuspend":     {{pos: []kind{domain}, flags: f("--by=user")}},
	"domains-varnish":       {{pos: []kind{domain, lit("on", "off", "status")}}},
	"domains-hsts":          {{pos: []kind{domain, lit("enable", "disable", "status")}}},
	"domains-cloudflare":    {{pos: []kind{lit("enable", "disable", "status"), domain}}},

	"email-setup": {
		{pos: []kind{lit("email"), lit("add"), email, secret}, flags: f("--wait", "--send-welcome")},
		{pos: []kind{lit("email"), lit("update"), email, secret}},
		{pos: []kind{lit("email"), lit("del"), lit("-y", "-n"), email}},
		{pos: []kind{lit("email"), lit("list")}},
		{pos: []kind{lit("email"), lit("restrict"), lit("list"), lit("receive", "send")}},
		{pos: []kind{lit("email"), lit("restrict"), lit("add", "del"), lit("receive", "send"), email}},
		{pos: []kind{lit("alias"), lit("add", "del"), email, email}},
		{pos: []kind{lit("alias"), lit("list")}},
		{pos: []kind{lit("quota"), lit("set"), email, quota}},
		{pos: []kind{lit("quota"), lit("del"), email}},
		{pos: []kind{lit("config"), lit("dkim"), lit("domain"), domain}},
	},
	"email-webmail":      {{}},
	"email-ratelimit":    {{flags: with(f("--json"), "--usage=", username)}},
	"email-default_sync": {{}},
	"email-track": {{pos: []kind{lit("list")}, flags: with(with(with(with(with(with(with(with(f("--json"),
		"--user=", username), "--search=", text), "--direction=", wordRe.MatchString), "--status=", wordRe.MatchString),
		"--from=", num), "--to=", num), "--limit=", num), "--offset=", num)}},

	"ftp-add":         {{pos: []kind{ftpUser, secret, ftpPath, username}, flags: with(map[string]kind{}, "--quota=", quota)}},
	"ftp-delete":      {{pos: []kind{ftpUser, username}}},
	"ftp-password":    {{pos: []kind{ftpUser, secret, username}}},
	"ftp-path":        {{pos: []kind{ftpUser, ftpPath, username}}},
	"ftp-quota":       {{pos: []kind{ftpUser, quota, username}}},
	"ftp-connections": {{pos: []kind{username}}},

	"user-block_ip":         {{pos: []kind{username}, flags: with(f("--delete-all"), "--list=", ipList)}},
	"user-rename":           {{pos: []kind{username, username}}},
	"user-backup":           {{pos: []kind{lit("--account"), username}}},
	"user-litespeed":        {{pos: []kind{username, lit("status", "trial")}, flags: f("--json")}, {pos: []kind{username, lit("serial"), text}, flags: f("--json")}},
	"php-domain":            {{pos: []kind{domain, lit("--update"), phpRe.MatchString}}},
	"files-fix_permissions": {{pos: []kind{username}}, {pos: []kind{username, relPath}}},

	"waf":      {{pos: []kind{lit("tags", "ids")}}, {pos: []kind{lit("ruleset"), lit("update")}}},
	"sentinel": {{flags: with(with(with(map[string]kind{}, "--action=", wordRe.MatchString), "--title ", text), "--message ", text)}},

	"websites-secure": {
		{pos: []kind{lit("--list-available-rules")}},
		{pos: []kind{domain}, flags: with(f("--disable-all"), "--rules=", rules)},
	},
	"websites-vulnerability": {{pos: []kind{site}}},
	"websites-pagespeed":     {{pos: []kind{site}}},

	// incremental backups: the panel sees and restores its own account's, it never runs, deletes or configures them
	"backups-status": {{flags: with(f("--json"), "--account=", username)}},
	"backups-list":   {{flags: with(f("--json"), "--account=", username)}},
	"backups-cancel": {{flags: with(f("--json"), "--account=", username)}},
	"backups-files":  {{flags: with(with(with(f("--json"), "--account=", username), "--snapshot=", snapshot), "--path=", snapPath)}},
	"backups-restore": {{flags: with(with(with(with(with(f("--json"), "--account=", username), "--snapshot=", snapshot),
		"--type=", lit("files", "database", "mailbox", "dns", "vhost", "crons", "all")), "--item=", snapItem), "--mode=", lit("overwrite", "exact"))}},
	"backups-download": {{flags: with(with(with(with(f("--json"), "--account=", username), "--snapshot=", snapshot),
		"--type=", lit("files", "database", "mailbox", "dns", "vhost", "crons")), "--item=", snapItem)}},

	// public data on a slave, the master only serves the addresses on its own list
	"cluster-lookup": {{pos: []kind{lookupURL}}},

	// root podman for the shared containers, one fixed action each
	"panel-svc": panelSvcSpecs,
}

var panelSvcSpecs = []spec{
	{pos: []kind{lit("caddy-reload")}},
	{pos: []kind{lit("containers")}, flags: f("-a")},
	{pos: []kind{lit("running"), rx.New(`^[a-z0-9][a-z0-9_.-]{0,63}$`).MatchString}},
	{pos: []kind{lit("dns-check"), domain}},
	{pos: []kind{lit("dns-reload"), domain}},
	{pos: []kind{lit("mail-dkim"), domain}},
	{pos: []kind{lit("mail-master"), lit("ensure")}},
	{pos: []kind{lit("doveconf"), lit("quota_mail_size", "plugin/quota_max_mail_size")}},
	{pos: []kind{lit("webmail-token"), rx.New(`^wmt_[A-Za-z0-9_-]{16,64}$`).MatchString, email}},
	{pos: []kind{lit("golub-sso"), email}},
	{pos: []kind{lit("clamav-ready")}},
	{pos: []kind{lit("clamav-scan")}},
	{pos: []kind{lit("clamav-kill"), num}},
	{pos: []kind{lit("git-dir"), username}},
}

// Check returns why args aren't something the panel may run, nil when they are
func Check(args []string) error {
	if len(args) == 0 {
		return errors.New("no command")
	}
	total := 0
	for _, a := range args {
		total += len(a)
		if strings.ContainsRune(a, 0) {
			return errors.New("NUL in argument")
		}
	}
	if len(args) > 64 || total > maxArgsBytes {
		return errors.New("too many arguments")
	}
	// one account exactly, with two opencli would take the first and the ownership check is not what decides which
	if strings.HasPrefix(args[0], "backups-") {
		n := 0
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "--account=") {
				n++
			}
		}
		if n != 1 {
			return errors.New(short(args[0]) + " needs one account")
		}
	}
	specs, ok := allowed[args[0]]
	if !ok {
		return fmt.Errorf("command %s is not allowed from the panel", short(args[0]))
	}
	var last error
	for _, s := range specs {
		if last = s.match(args[1:]); last == nil {
			return nil
		}
	}
	return last
}

// redact keeps passwords out of the journal
func redact(args []string) []string {
	if len(args) > 1 {
		return []string{args[0], fmt.Sprintf("(%d args)", len(args)-1)}
	}
	return args
}
