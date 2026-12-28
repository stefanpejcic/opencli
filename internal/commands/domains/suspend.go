// ##############################################################################
// Script Name: internal/commands/domains/suspend.go
// Description: Suspend a domain name
// Usage: opencli domains-suspend <DOMAIN-NAME> [--comment="<COMMENT>"] [--by=admin|user] [--template=<NAME>]
// Author: Stefan Pejcic
// Created: 04.11.2024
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
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/domainlock"
	"opencli/internal/ftplock"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/suspendedsite"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "domains-suspend",
		Desc:  "Suspend a domain name",
		Usage: "opencli domains-suspend <DOMAIN-NAME> [--comment=\"<COMMENT>\"] [--by=admin|user] [--template=<NAME>] [--only=web,mail,ftp]",
		Run:   suspend,
	})
}

var (
	domainNameRe    = rx.New(`^[A-Za-z0-9.-]+$`)
	templateNameRe  = rx.New(`^[a-z0-9_-]+$`)
	templateTitleRe = rx.New(`^<!-- name: (.*) -->$`)
	suspendedRe     = rx.New(`(?m)^# suspended_by:|suspended_domain\.html`)
	suspUserRe      = rx.New(`suspended_user.html`)
)

// trCntrl drops control characters
func trCntrl(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, s)
}

func suspend(args []string) int {
	if len(args) < 1 || len(args) > 5 {
		fmt.Println("Usage: opencli domains-suspend <domain_name> [--comment='reason'] [--by=admin|user] [--template=name] [--only=web,mail,ftp]")
		return 1
	}
	domain := args[0]
	// goes straight into the caddy file path
	if !domainNameRe.MatchString(domain) || strings.Contains(domain, "..") {
		fmt.Println("ERROR: Invalid domain name: " + domain)
		return 1
	}
	comment, by, template, reason := "", "user", "", ""
	only := []string{domainlock.Web}
	for _, arg := range args[1:] {
		switch {
		case strings.HasPrefix(arg, "--comment="):
			comment = strings.TrimPrefix(arg, "--comment=")
		case strings.HasPrefix(arg, "--by="):
			by = strings.TrimPrefix(arg, "--by=")
		case strings.HasPrefix(arg, "--template="):
			template = strings.TrimPrefix(arg, "--template=")
		case strings.HasPrefix(arg, "--only="):
			only = strings.Split(strings.TrimPrefix(arg, "--only="), ",")
			for _, o := range only {
				if o != domainlock.Web && o != domainlock.Mail && o != domainlock.FTP {
					fmt.Println("ERROR: --only takes web, mail and ftp, separated with commas")
					return 1
				}
			}
		default:
			fmt.Println("Unknown option: " + arg)
			return 1
		}
	}
	if by != "admin" && by != "user" {
		fmt.Println("ERROR: --by must be admin or user")
		return 1
	}
	// comment is written into the caddy file, so newlines would let callers inject directives
	comment = trCntrl(comment)

	vhost := "/etc/openpanel/caddy/domains/" + domain + ".conf"
	suspendedDir := "/etc/openpanel/caddy/suspended_domains/"
	confTemplate := "/etc/openpanel/caddy/templates/suspended.conf"
	page := "/suspended_domain.html"

	if template != "" {
		if !templateNameRe.MatchString(template) {
			fmt.Println("ERROR: invalid template name: " + template)
			return 1
		}
		tfile := "/etc/openpanel/caddy/templates/suspended/" + template + ".html"
		if !conf.IsFile(tfile) {
			fmt.Printf("ERROR: suspension template '%s' does not exist\n", template)
			return 1
		}
		page = "/suspended/" + template + ".html"
		// display name sits in the first line as <!-- name: ... -->, users see it as the reason
		first := strings.SplitN(conf.Read(tfile), "\n", 2)[0]
		if m := templateTitleRe.FindStringSubmatch(first); m != nil {
			reason = trCntrl(m[1])
		}
		if reason == "" {
			reason = template
		}
	}

	if len(only) > 1 || only[0] != domainlock.Web {
		if err := lockServices(domain, only, domainlock.State{By: by, Reason: reason, Comment: comment}); err != nil {
			fmt.Printf("ERROR: %v\n", err)
			return 1
		}
	}
	what := suspendedWhat(domain, only)
	if !slices.Contains(only, domainlock.Web) {
		notifySuspended(domain, what, by, reason, comment)
		fmt.Println("Domain suspended successfully.")
		return 0
	}

	if !conf.IsFile(vhost) && strings.HasSuffix(domain, ".onion") {
		fmt.Println("ERROR: .onion domains can't be suspended, Tor goes straight to the account's webserver. Suspend the account or delete the domain.")
		return 1
	}
	if !conf.IsFile(vhost) {
		fmt.Printf("ERROR: vhost file for domain %s does not exist\n", domain)
		return 1
	}
	current := conf.Read(vhost)
	// copying the account-suspended vhost would overwrite the real one in suspended_dir
	if suspUserRe.MatchString(current) {
		fmt.Printf("ERROR: account owning %s is suspended, unsuspend it first\n", domain)
		return 1
	}

	// the live caddy file says whether it's suspended, a copy left in suspended_dir alone doesn't
	if suspendedRe.MatchString(current) {
		currentBy := ""
		for _, l := range strings.Split(current, "\n") {
			if strings.HasPrefix(l, "# suspended_by: ") {
				currentBy = strings.TrimPrefix(l, "# suspended_by: ")
				break
			}
		}
		// admin can take over or update a suspension, users can't touch an admin one
		if by != "admin" || (currentBy == "admin" && template == "" && comment == "") {
			stopSite(domain, by)
			if len(only) > 1 {
				notifySuspended(domain, what, by, reason, comment)
				fmt.Println("Domain suspended successfully.")
				return 0
			}
			fmt.Println("Domain is already suspended.")
			return 0
		}
	} else {
		os.MkdirAll(suspendedDir, 0o755)
		if st, err := os.Stat(vhost); err == nil {
			os.WriteFile(suspendedDir+domain+".conf", []byte(current), st.Mode().Perm()&^0o022)
		}
	}

	var b strings.Builder
	if comment != "" {
		fmt.Fprintf(&b, "# comment: %s\n", comment)
	}
	fmt.Fprintf(&b, "# suspended_by: %s\n", by)
	if reason != "" {
		fmt.Fprintf(&b, "# reason: %s\n", reason)
	}
	if tpl, err := os.ReadFile(confTemplate); err == nil {
		original := current
		if suspendedRe.MatchString(current) {
			original = conf.Read(suspendedDir + domain + ".conf")
		}
		s := suspendedsite.Render(string(tpl), domain, original)
		b.WriteString(strings.ReplaceAll(s, "/suspended_domain.html", page))
	} else {
		fmt.Fprintf(os.Stderr, "sed: can't read %s: No such file or directory\n", confTemplate)
	}
	conf.WriteInPlace(vhost, b.String())
	stopSite(domain, by)

	sh.C("podman", "exec", "caddy", "sh", "-c", "caddy validate && caddy reload").Quiet().Background()

	notifySuspended(domain, what, by, reason, comment)

	fmt.Println("Domain suspended successfully.")
	return 0
}

func notifySuspended(domain, what, by, reason, comment string) {
	message := fmt.Sprintf("%s has been suspended by %s.", what, by)
	if reason != "" {
		message += " Reason: " + reason + "."
	}
	if comment != "" {
		message += " Comment: " + comment
	}
	sh.Opencli("sentinel", "--action=domains_status", "--title=Domain name "+domain+" suspended", "--message="+message).Quiet().Background()
}

func suspendedWhat(domain string, only []string) string {
	if len(only) == 1 && only[0] == domainlock.Web {
		return "Domain name " + domain
	}
	names := map[string]string{domainlock.Web: "Website", domainlock.Mail: "Email", domainlock.FTP: "FTP"}
	var list []string
	for _, s := range []string{domainlock.Web, domainlock.Mail, domainlock.FTP} {
		if slices.Contains(only, s) {
			list = append(list, names[s])
		}
	}
	return strings.Join(list, ", ") + " of domain " + domain
}

// domainContext is the server name of the account that has the domain
func domainContext(domain string) string {
	return db.Value("SELECT u.server FROM domains d JOIN users u ON u.id = d.user_id WHERE d.domain_url = '" + db.Escape(domain) + "' LIMIT 1")
}

// lockServices adds to what's suspended already, an admin's suspension stays an admin's
func lockServices(domain string, only []string, st domainlock.State) error {
	context := domainContext(domain)
	if context == "" {
		return errors.New("no account has the domain " + domain)
	}
	old := domainlock.Load(domain)
	st.Services, st.Stopped, st.Context, st.Account = old.Services, old.Stopped, old.Context, old.Account
	for _, s := range only {
		if s != domainlock.Web && !st.Has(s) {
			st.Services = append(st.Services, s)
		}
	}
	if len(old.Services) > 0 && old.By == "admin" {
		st.By = "admin"
	}
	// saved first, unsuspend can then take back a half done one
	if err := domainlock.Save(domain, st); err != nil {
		return err
	}
	if slices.Contains(only, domainlock.Mail) {
		if err := domainlock.SetMail(domain); err != nil {
			return fmt.Errorf("email could not be suspended: %w", err)
		}
	}
	if slices.Contains(only, domainlock.FTP) {
		if _, err := ftplock.SetDomain(context, domain, true); err != nil {
			return fmt.Errorf("FTP accounts could not be suspended: %w", err)
		}
	}
	return nil
}

func unlockServices(domain string) error {
	st := domainlock.Load(domain)
	if err := domainlock.Save(domain, domainlock.State{Stopped: st.Stopped, Context: st.Context, Account: st.Account}); err != nil {
		return err
	}
	var err error
	if st.Has(domainlock.Mail) {
		err = domainlock.SetMail(domain)
	}
	// those of a suspended account open with the account
	if st.Has(domainlock.FTP) && !st.Account {
		_, ftpErr := ftplock.SetDomain(domainContext(domain), domain, false)
		err = errors.Join(err, ftpErr)
	}
	if err != nil {
		domainlock.Save(domain, st)
	}
	return err
}
