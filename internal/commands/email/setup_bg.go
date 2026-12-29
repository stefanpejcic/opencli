// ##############################################################################
// Script Name: internal/commands/email/setup_bg.go
// Description: Background steps of email-setup that bash ran with nohup.
// Usage: opencli email-setup-bg (internal)
// Author: Stefan Pejcic
// Created: 21.11.2026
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

package email

import (
	"fmt"
	"math/rand"
	"os"
	"strings"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/domainlock"
	"opencli/internal/hostcert"
	"opencli/internal/mailforward"
	"opencli/internal/podman"
	"opencli/internal/sh"
	wm "opencli/internal/webmail"
)

// these steps are detached so they outlive the command
func setupBg(args []string) int {
	switch cli.Arg(args, 0) {
	case "start-mailserver":
		time.Sleep(15 * time.Second)
		if podman.CanExec(container) {
			return 0
		}
		podman.ForceRemove(container, wm.Container())
		sh.C("timeout", "120", "podman-compose", "up", "-d", "mailserver", wm.Service()).Dir(mailDir).Run()
	case "chown":
		uid, domain, user := cli.Arg(args, 1), cli.Arg(args, 2), cli.Arg(args, 3)
		// a mailbox named ".." would turn this into chown -R of all of /var/mail
		if !suDigitsRe.MatchString(uid) || !safeMailPathPart(domain) || !safeMailPathPart(user) {
			return 1
		}
		sh.C("podman", "exec", container, "chown", "-R", uid+":"+uid, "/var/mail/"+domain+"/"+user).Timeout(300 * time.Second).Quiet().Run()
		suWaitOwner(user+"@"+domain, uid)
	case "uids":
		suWaitOwners(args[1:])
	case "welcome":
		suWelcome(cli.Arg(args, 1), cli.Arg(args, 2))
	case "domain-lock":
		suDomainLock(args[1:])
	case "send-access":
		// the 2.1.0 update runs it where addresses were suspended before
		if !podman.CanExec(container) || !suEnforceSendList() {
			return 1
		}
	}
	return 0
}

// suForceReload makes the mailserver see the accounts file as changed, its change detector compares these checksums
const suForceReload = `sed -i -E 's|^[0-9a-f]+( +/tmp/docker-mailserver/postfix-accounts\.cf)$|0\1|' /tmp/docker-mailserver-config-chksum`

// suWaitOwner checks that dovecot delivers as the account's user. A mailserver that is still starting can read the accounts file before the
// uid is in it and takes the file with the uid as already applied, every mail to that mailbox then fails.
func suWaitOwner(address, uid string) bool {
	for i := 1; i <= 12; i++ {
		time.Sleep(5 * time.Second)
		out, err := sh.C("podman", "exec", container, "doveadm", "user", "-f", "uid", address).Quiet().Out()
		if err != nil {
			continue
		}
		if strings.TrimSpace(out) == uid {
			return true
		}
		if i%4 == 0 {
			sh.C("podman", "exec", container, "sh", "-c", suForceReload).Quiet().Run()
		}
	}
	return false
}

// suDomainLock makes the mailserver use what a suspension changed, sessions that are open would go on without this
func suDomainLock(domains []string) {
	sh.Opencli("email-default_sync").NoOut().Run()
	if !podman.CanExec(container) {
		return
	}
	locked := map[string]bool{}
	for _, d := range domains {
		if domainlock.Load(d).MailOff() {
			locked[strings.ToLower(d)] = true
		}
	}
	if len(locked) > 0 {
		suEnforceSendList()
	}
	sh.C("podman", "exec", container, "postfix", "reload").Quiet().Run()
	suHoldQueue()
	if len(locked) == 0 {
		return
	}
	// once more after open connections are closed
	defer suHoldQueue()
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(time.Second) {
		var names []string
		open := false
		for _, l := range strings.Split(mailforward.Loaded(), "\n") {
			f := strings.SplitN(l, ":", 3)
			if len(f) < 3 || !suOfDomains(f[0], f[2], locked) {
				continue
			}
			names = append(names, f[0])
			open = open || domainlock.Hash(f[1], true) != f[1]
		}
		if !open {
			mailforward.Reconnect(names)
			return
		}
	}
}

// suOfDomains tells if a dovecot user is a mailbox of the domains, or an alias of one, which has the mailbox's hash and folder
func suOfDomains(name, rest string, domains map[string]bool) bool {
	if domains[strings.ToLower(name[strings.LastIndex(name, "@")+1:])] {
		return true
	}
	for _, part := range strings.Split(rest, "/") {
		if domains[part] {
			return true
		}
	}
	return false
}

// drops a setup guide straight into the new mailbox with doveadm, nothing goes out over smtp
func suWelcome(email, opUID string) {
	domain := email
	if i := strings.Index(email, "@"); i >= 0 {
		domain = email[i+1:]
	}
	const template = "/etc/openpanel/openpanel/custom_code/welcome.html"
	if !conf.IsFile(template) {
		return
	}
	// wait for dovecot to pick up the account with the right uid, otherwise the mailbox gets created as the wrong owner
	uid := ""
	for i := 0; i < 90; i++ {
		uid, _ = sh.C("podman", "exec", container, "doveadm", "user", "-f", "uid", email).NoErr().Out()
		if uid != "" && (opUID == "" || uid == opUID) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if uid == "" {
		return
	}

	// same host and ports as /emails/info in the panel
	imap, smtp, security := "143", "587", "No encryption"
	host := sh.Opencli("domain").NoErr().Str()
	if hostcert.Has(host) {
		imap, smtp, security = "993", "465", "SSL/TLS"
	}
	webmailURL := ""
	for _, l := range recLines(conf.Read("/etc/openpanel/caddy/redirects.conf")) {
		if strings.HasPrefix(l, "redir @webmail") {
			if f := awkFields(l); len(f) > 2 {
				webmailURL = f[2]
			}
			break
		}
	}
	if webmailURL == "" {
		webmailURL = "http://" + host + ":8080/"
	}

	b, _ := os.ReadFile(template)
	body := strings.TrimRight(string(b), "\n")
	body = strings.NewReplacer("{{EMAIL}}", email, "{{DOMAIN}}", domain, "{{MAIL_HOST}}", host, "{{WEBMAIL_URL}}", webmailURL, "{{IMAP_PORT}}", imap, "{{SMTP_PORT}}", smtp, "{{SECURITY}}", security).Replace(body)

	now := time.Now()
	var msg strings.Builder
	msg.WriteString("From: Mail Setup <postmaster@" + domain + ">\r\n")
	msg.WriteString("To: <" + email + ">\r\n")
	msg.WriteString("Subject: Set up " + email + " on your devices\r\n")
	msg.WriteString("Date: " + now.Format("Mon, 02 Jan 2006 15:04:05 -0700") + "\r\n")
	msg.WriteString(fmt.Sprintf("Message-ID: <welcome.%d.%d@%s>\r\n", now.Unix(), rand.Intn(32768), domain))
	msg.WriteString("MIME-Version: 1.0\r\nContent-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n")
	msg.WriteString(body + "\r\n")
	sh.C("podman", "exec", "-i", container, "doveadm", "save", "-u", email).Stdin(msg.String()).Quiet().Run()
}

// safeMailPathPart is one plain path segment under /var/mail, never "." or ".."
func safeMailPathPart(s string) bool {
	if s == "" || s == "." || s == ".." || strings.HasPrefix(s, "-") || strings.HasPrefix(s, ".") || strings.Contains(s, "..") {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._%+-", r)) {
			return false
		}
	}
	return true
}
