// ##############################################################################
// Script Name: internal/commands/waf/waf.go
// Description: Manage CorazaWAF
// Usage: opencli waf <status|enable|disable|domain|user|plugins|ruleset|tags|ids|update|reload|stats|count> [options]
// Author: Stefan Pejcic
// Created: 22.05.2025
// Last Modified: 29.12.2026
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

package waf

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"opencli/internal/caddy"
	"opencli/internal/cli"
	"opencli/internal/color"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/podman"
	"opencli/internal/requirement"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "waf",
		Desc:  "Manage CorazaWAF",
		Usage: "opencli waf <status|enable|disable|domain|user|plugins|ruleset|tags|ids|update|reload|stats|count> [options]",
		Run:   waf,
	})
}

const (
	domainsDir   = "/etc/openpanel/caddy/domains"
	suspendedDir = "/etc/openpanel/caddy/suspended_domains"
	crsDir       = "/etc/openpanel/caddy/coreruleset"
	customImage  = `CADDY_IMAGE="openpanel/caddy-coraza"`
	auditLog     = "/var/log/caddy/coraza_audit.log"
)

func usage() {
	fmt.Print(`Usage: opencli waf <command> [options]

Commands:
  status                                       Check if CorazaWAF is enabled for new domains and users.
  enable                                       Enable module and use WAF on new domains.
  disable                                      Disable module and dont use WAF on new domains.
  domain                                       Check if CorazaWAF is enabled for a domain.
  domain DOMAIN_NAME enable                    Enable CorazaWAF for a domain.
  domain DOMAIN_NAME disable                   Disable CorazaWAF for a domain.
  domain DOMAIN_NAME monitor                   Monitor only: log attacks for a domain without blocking them.
  domain DOMAIN_NAME plugins                   Show protection level and app profiles (CRS plugins) for a domain.
  user USERNAME                                Check if CorazaWAF is enabled for a user's domains.
  user USERNAME enable                         Enable CorazaWAF for all current and new domains of a user.
  user USERNAME disable                        Disable CorazaWAF for all current and new domains of a user.
  plugins                                      List installed CRS plugins and how many domains use each.
  plugins install                              Download missing CRS plugins.
  ruleset                                      Show the OpenPanel Rule Set for WordPress plugins.
  ruleset update                               Download new rules, runs every day.
  ruleset enable                               Use the rules on domains with the WordPress profile.
  ruleset disable                              Stop using the rules on the server.
  tags                                         Display all tags from enabled sets.
  ids                                          Display all rule IDs from enabled sets.
  update                                       Update OWASP CRS and CRS plugins.
  update log                                   Show OWASP CRS update history (git log).
  reload                                       Make Caddy read changed rule files, a normal reload keeps the old rules.
  stats <country|agent|hourly|ip|request|path> Display top requests by country, ip, path, etc.
  count                                         Display total number of audit log records.

Examples:
  opencli waf status
  opencli waf enable
  opencli waf disable -y
  opencli waf domain pcx3.com
  opencli waf domain pcx3.com enable
  opencli waf domain pcx3.com disable
  opencli waf domain pcx3.com example.com disable
  opencli waf domain pcx3.com monitor
  opencli waf domain pcx3.com plugins
  opencli waf user stefan
  opencli waf user stefan disable
  opencli waf plugins
  opencli waf plugins install
  opencli waf reload
  opencli waf stats ip
  opencli waf stats hourly
`)
	cli.Exit(1)
}

func domainFile(domain string) string { return domainsDir + "/" + domain + ".conf" }

var engineRe = map[string]*rx.Regexp{
	"On":            rx.New(`(?i)^[[:space:]]*SecRuleEngine[[:space:]]+On`),
	"Off":           rx.New(`(?i)^[[:space:]]*SecRuleEngine[[:space:]]+Off`),
	"DetectionOnly": rx.New(`(?i)^[[:space:]]*SecRuleEngine[[:space:]]+DetectionOnly`),
}

func anyLine(lines []string, re *regexp.Regexp) bool {
	for _, l := range lines {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

func checkDomain(domain string) {
	file := domainFile(domain)
	if !conf.IsFile(file) {
		fmt.Println("Domain not found!")
		cli.Exit(1)
	}
	lines := conf.Lines(file)
	switch {
	case anyLine(lines, engineRe["On"].Get()):
		fmt.Printf("SecRuleEngine is set to On for domain %s\n", domain)
	case anyLine(lines, engineRe["Off"].Get()):
		fmt.Printf("SecRuleEngine is set to Off for domain %s\n", domain)
	case anyLine(lines, engineRe["DetectionOnly"].Get()):
		fmt.Printf("SecRuleEngine is set to DetectionOnly (monitor only) for domain %s\n", domain)
	default:
		fmt.Printf("SecRuleEngine is not set for domain %s\n", domain)
	}
}

func wafModule() bool {
	return conf.ModuleEnabled("waf")
}

func checkStatus() {
	image := false
	for _, l := range conf.Lines(conf.RootEnv) {
		if strings.HasPrefix(l, customImage) {
			image = true
		}
	}
	module := wafModule()
	switch {
	case image && module:
		fmt.Println("CorazaWAF is " + color.Green("ENABLED"))
	case image:
		fmt.Println("CorazaWAF is " + color.Red("DISABLED") + ": 'waf' module is not enabled in OpenAdmin > Settings > Modules.)")
	case module:
		fmt.Println("CorazaWAF is " + color.Red("DISABLED") + ": 'waf' module is enabled, but Caddy is not using " + customImage)
	default:
		fmt.Println("CorazaWAF is " + color.Red("DISABLED"))
	}
}

func reloadCaddyNow() {
	caddy.ReloadBackground()
}

// caddy keeps the running config when it refuses the new one, a stopped caddy reads the files when it starts
var reloadCaddyWait = func() error {
	if !podman.IsRunning("caddy") {
		return nil
	}
	out, err := caddy.Reload(10 * time.Minute)
	if err == nil {
		return nil
	}
	return errors.New(caddyError(out))
}

// caddy logs JSON lines, the msg of the first error is the part worth showing
func caddyError(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if !strings.Contains(strings.ToLower(l), "error") {
			continue
		}
		var entry struct {
			Msg string `json:"msg"`
		}
		if json.Unmarshal([]byte(l), &entry) == nil && entry.Msg != "" {
			return entry.Msg
		}
		return strings.TrimSpace(l)
	}
	return strings.TrimSpace(out)
}

// sets SecRuleEngine in the files and reloads caddy, the files are put back when caddy refuses them
func switchEngine(files []string, value string) error {
	saved := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		saved[f] = string(b)
		setEngine(f, value)
	}
	if len(saved) == 0 {
		return nil
	}
	err := reloadCaddyWait()
	if err == nil {
		return nil
	}
	for f, old := range saved {
		conf.WriteFileKeep(f, old, true)
	}
	return err
}

const notApplied = "Caddy did not accept the configuration, so nothing was changed"

func sentinel(action, title, message string) {
	sh.Opencli("sentinel", "--action="+action, "--title="+title, "--message="+message).Quiet().Background()
}

var engineAny = rx.New(`SecRuleEngine .*`)

// sed -i "s/SecRuleEngine .*/SecRuleEngine $value/"
func setEngine(file, value string) bool {
	return conf.SedFile(file, func(lines []string) []string {
		for i, l := range lines {
			if loc := engineAny.FindStringIndex(l); loc != nil {
				lines[i] = l[:loc[0]] + "SecRuleEngine " + value
			}
		}
		return lines
	})
}

func setDomains(domains []string, action string) {
	value := map[string]string{"enable": "On", "disable": "Off", "monitor": "DetectionOnly"}[action]
	if value == "" {
		fmt.Printf("Invalid action: %s. Use 'enable', 'disable' or 'monitor'.\n", action)
		cli.Exit(1)
	}
	var found, files []string
	for _, d := range domains {
		switch {
		case domainRe.MatchString(d) && !strings.Contains(d, "..") && conf.IsFile(domainFile(d)):
			found = append(found, d)
			files = append(files, domainFile(d))
		case len(domains) == 1:
			fmt.Println("Domain not found!")
		default:
			fmt.Printf("Domain %s not found!\n", d)
		}
	}
	if len(found) == 0 {
		cli.Exit(1)
	}
	if err := switchEngine(files, value); err != nil {
		for _, d := range found {
			fmt.Printf("Failed setting SecRuleEngine %s for domain %s. %s: %v\n", value, d, notApplied, err)
		}
		cli.Exit(1)
	}
	done := action + "d"
	if action == "monitor" {
		done = "set to monitor only"
	}
	for _, d := range found {
		fmt.Printf("SecRuleEngine %s is now set for domain %s\n", value, d)
	}
	what := "domain '" + found[0] + "'"
	if len(found) > 1 {
		what = fmt.Sprintf("%d domains: %s", len(found), strings.Join(found, ", "))
	}
	sentinel("waf_domain", "WAF "+action+" for domain", "CorazaWAF has been "+done+" for "+what+".")
	if len(found) < len(domains) {
		cli.Exit(1)
	}
}

// the name goes straight into a file path
var domainRe = rx.New(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// userContext returns id and context, suspended accounts included
func userContext(username string) (string, string) {
	db.Require()
	esc := db.Escape(username)
	row, _ := db.Cmd("SELECT id, server FROM users WHERE username = '"+esc+"' OR (username REGEXP '^SUSPENDED_[0-9]{14}_' AND SUBSTRING(username, 26) = '"+esc+"') ORDER BY username = '"+esc+"' DESC LIMIT 1;", "-N", "-B").NoErr().Out()
	f := strings.Fields(strings.SplitN(row, "\n", 2)[0])
	id, ctx := "", ""
	if len(f) > 0 {
		id = f[0]
	}
	if len(f) > 1 {
		ctx = strings.Join(f[1:], " ")
	}
	if id == "" || ctx == "" {
		fmt.Printf("User %s not found!\n", username)
		cli.Exit(1)
	}
	return id, ctx
}

func setUser(username, action string) {
	id, ctx := userContext(username)
	flag := "/home/" + ctx + "/waf.disabled"
	out, _ := db.Cmd("SELECT domain_url FROM domains WHERE user_id = '"+id+"';", "-N", "-B").NoErr().Out()
	domains := strings.Fields(out)

	var value string
	switch action {
	case "":
		if conf.IsFile(flag) {
			fmt.Printf("CorazaWAF is disabled for new domains of user %s\n", username)
		} else {
			fmt.Printf("CorazaWAF is enabled for new domains of user %s\n", username)
		}
		for _, d := range domains {
			checkDomain(d)
		}
		return
	case "enable":
		value = "On"
		// without the module domains-add sets Off anyway, so leave existing domains alone
		if !wafModule() {
			os.Remove(flag)
			fmt.Printf("CorazaWAF will be used for new domains of user %s once the 'waf' module is enabled.\n", username)
			return
		}
	case "disable":
		value = "Off"
	default:
		fmt.Printf("Invalid action: %s. Use 'enable' or 'disable'.\n", action)
		cli.Exit(1)
	}
	var files []string
	for _, d := range domains {
		// suspended domains keep the real vhost in suspended_domains, update both
		for _, f := range []string{domainFile(d), suspendedDir + "/" + d + ".conf"} {
			if conf.IsFile(f) {
				files = append(files, f)
			}
		}
	}
	if err := switchEngine(files, value); err != nil {
		fmt.Printf("Failed setting SecRuleEngine %s for the domains of user %s. %s: %v\n", value, username, notApplied, err)
		cli.Exit(1)
	}
	// the flag follows the domains so a refused config leaves the user as it was
	if action == "enable" {
		os.Remove(flag)
	} else {
		touch(flag)
	}
	for _, d := range domains {
		fmt.Printf("- SecRuleEngine %s is now set for domain %s\n", value, d)
	}
	fmt.Printf("CorazaWAF is now %sd for all current and new domains of user %s\n", action, username)
	sentinel("waf_domain", "WAF "+action+" for user", "CorazaWAF has been "+action+"d for all domains of user '"+username+"'.")
}

func touch(p string) {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "touch: cannot touch '%s': No such file or directory\n", p)
		return
	}
	f.Close()
}

var ctxRe = rx.New(`^[A-Za-z0-9_.-]+$`)

// domains of users that turned WAF off with 'opencli waf user USERNAME disable'
func wafDisabledDomains() []string {
	flags, _ := filepath.Glob("/home/*/waf.disabled")
	var out []string
	for _, f := range flags {
		if !conf.IsFile(f) {
			continue
		}
		ctx := filepath.Base(filepath.Dir(f))
		if !ctxRe.MatchString(ctx) {
			continue
		}
		rows, _ := db.Cmd("SELECT d.domain_url FROM domains d JOIN users u ON u.id = d.user_id WHERE u.server = '"+ctx+"';", "-N", "-B").NoErr().Out()
		if rows != "" {
			out = append(out, strings.Split(rows, "\n")...)
		}
	}
	return out
}

func waf(args []string) int {
	requirement.Command("git")
	a1, a2, a3 := cli.Arg(args, 0), cli.Arg(args, 1), cli.Arg(args, 2)
	switch a1 {
	case "status":
		checkStatus()
	case "domain":
		if a2 == "" {
			fmt.Println("Domain name is required.")
			usage()
		}
		// any number of domains before the action, caddy reloads once for all of them
		if len(args) > 3 {
			setDomains(args[1:len(args)-1], args[len(args)-1])
			return 0
		}
		switch a3 {
		case "enable", "disable", "monitor":
			setDomains([]string{a2}, a3)
		case "plugins":
			listDomainPlugins(a2)
		case "":
			checkDomain(a2)
		default:
			fmt.Println("Invalid action for domain: " + a3)
			usage()
		}
	case "user":
		if a2 == "" {
			fmt.Println("Username is required.")
			usage()
		}
		setUser(a2, a3)
	case "enable":
		return enable()
	case "disable":
		disable(a2)
		return 0
	case "reload":
		return reloadRulesCmd()
	case "update":
		switch a2 {
		case "":
			return updateRules()
		case "log":
			if os.Chdir(crsDir) == nil {
				sh.C("git", "log", "--oneline").Run()
			} else {
				fmt.Fprintf(os.Stderr, "bash: line 1: cd: %s/: No such file or directory\n", crsDir)
			}
		default:
			fmt.Println("Invalid action, available: opencli waf update and opencli waf update log")
			return 1
		}
	case "plugins":
		switch a2 {
		case "install":
			if !wafModule() {
				fmt.Println("CorazaWAF is not enabled, enable it first with: opencli waf enable")
				return 1
			}
			installPlugins()
		case "":
			listPlugins()
		default:
			fmt.Println("Invalid action, available: opencli waf plugins and opencli waf plugins install")
			return 1
		}
	case "ruleset":
		return patchesCmd(a2)
	case "stats":
		stats(a2)
	case "count":
		count()
	case "tags":
		listTags()
	case "ids":
		listIDs()
	case "help":
		usage()
	default:
		fmt.Println("Invalid option: " + a1)
		usage()
	}
	return 0
}
