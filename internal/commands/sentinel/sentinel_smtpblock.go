// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_smtpblock.go
// Description: Check system services, traffic and resource usage, and log/send custom notifications on request.
// Usage: opencli sentinel [--startup] [--report] [--action=<name> --title=<title> --message=<msg> [--severity=<level>] [--details=<json> [--merge-key=<key>]] [--no-send]]
// Author: Archil Gogia
// Created: 30.11.2026
// Last Modified: 30.11.2026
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

package sentinel

import (
	"fmt"
	"os"
	"os/user"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/ojson"
)

const (
	smtpBlockTitle = "Websites tried to send mail on port 25"
	// every detection goes here too, an unread alert keeps its first message
	smtpBlockLog = "/var/log/openpanel/admin/smtp_block.log"
)

var (
	smtpBlockCSF = "/etc/csf/csf.conf"
	// unix time the kernel log was read up to, not in /tmp so a reboot doesn't start over
	smtpBlockStateFile = "/var/lib/openpanel/sentinel.smtp_block"

	smtpDropRe  = regexp.MustCompile(`\*TCP6?_?OUT Blocked\*`)
	smtpFieldRe = regexp.MustCompile(`\b(DST|DPT|UID)=(\S+)`)
	smtpCSFRe   = regexp.MustCompile(`^(SMTP_BLOCK|SMTP_PORTS)\s*=\s*"(.*)"`)
)

// smtpHit is one linux user's blocked attempts in the window
type smtpHit struct {
	uid         string
	attempts    int
	dsts        map[string]bool
	first, last string
}

// smtpBlockSettings reads whether CSF's SMTP_BLOCK is on and which ports it covers
func smtpBlockSettings(lines []string) (bool, map[string]bool) {
	on, ports := false, map[string]bool{}
	for _, l := range lines {
		m := smtpCSFRe.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		if m[1] == "SMTP_BLOCK" {
			on = m[2] == "1"
			continue
		}
		for _, p := range strings.Split(m[2], ",") {
			if p = strings.TrimSpace(p); p != "" {
				ports[p] = true
			}
		}
	}
	if len(ports) == 0 {
		ports["25"] = true
	}
	return on, ports
}

// parseSMTPBlocked groups CSF's blocked outgoing lines for the SMTP ports by UID, most attempts first
func parseSMTPBlocked(klog string, ports map[string]bool) []*smtpHit {
	byUID := map[string]*smtpHit{}
	var out []*smtpHit
	for _, line := range lines(klog) {
		if !smtpDropRe.MatchString(line) {
			continue
		}
		f := map[string]string{}
		for _, m := range smtpFieldRe.FindAllStringSubmatch(line, -1) {
			f[m[1]] = m[2]
		}
		if !ports[f["DPT"]] {
			continue
		}
		h := byUID[f["UID"]]
		if h == nil {
			h = &smtpHit{uid: f["UID"], dsts: map[string]bool{}}
			byUID[f["UID"]] = h
			out = append(out, h)
		}
		h.attempts++
		if f["DST"] != "" {
			h.dsts[f["DST"]] = true
		}
		ts, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		if when := isoMinute(ts); when != "" {
			if h.first == "" {
				h.first = when
			}
			h.last = when
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].attempts > out[j].attempts })
	return out
}

// smtpHitWho names the account behind a UID, panel is false for linux users that aren't OpenPanel accounts
func smtpHitWho(uid string, panelUser map[string]bool) (name string, panel bool) {
	if uid == "" {
		return "unknown user (DROP_UID_LOGGING is off in csf.conf)", false
	}
	u, err := user.LookupId(uid)
	if err != nil {
		return "UID " + uid, false
	}
	if panelUser[u.Username] {
		return u.Username, true
	}
	return "system user " + u.Username, false
}

// smtpHitLine is one line of the alert, CSF logs at most 30 drops a minute so the count is a floor
func smtpHitLine(who string, h *smtpHit) string {
	servers := "mail servers"
	if len(h.dsts) == 1 {
		servers = "mail server"
	}
	attempts := "attempts"
	if h.attempts == 1 {
		attempts = "attempt"
	}
	s := fmt.Sprintf("- %s: at least %d %s to %d %s", who, h.attempts, attempts, len(h.dsts), servers)
	switch {
	case h.first == "":
	case h.first == h.last:
		s += ", at " + h.first
	default:
		s += ", " + h.first + " to " + h.last
	}
	return s
}

func (r *run) checkSMTPBlock() {
	if optSMTPBlock == "no" {
		r.warn++
		r.printf("%s Blocked outgoing mail checks are disabled.\n", cWarn)
		return
	}
	on, ports := smtpBlockSettings(conf.Lines(smtpBlockCSF))
	if !on {
		r.pass++
		r.printf("%s Outgoing port 25 block is off, nothing to check.\n", cOK)
		// so turning the block on later doesn't report whatever CSF dropped before
		os.Remove(smtpBlockStateFile)
		return
	}
	now := time.Now().Unix()
	since, err := strconv.ParseInt(readTrim(smtpBlockStateFile), 10, 64)
	if err != nil || since <= 0 || since > now {
		os.WriteFile(smtpBlockStateFile, []byte(fmt.Sprintf("%d\n", now)), 0o644)
		r.pass++
		r.printf("%s Watching for blocked outgoing mail from now on.\n", cOK)
		return
	}
	klog, err := tmo(30, "journalctl", "-k", "--since", fmt.Sprintf("@%d", since), "--until", fmt.Sprintf("@%d", now), "-o", "short-iso", "--no-pager").NoErr().Out()
	if err != nil {
		r.warn++
		r.printf("%s Could not read kernel log with journalctl, skipping blocked outgoing mail check.\n", cWarn)
		return
	}
	os.WriteFile(smtpBlockStateFile, []byte(fmt.Sprintf("%d\n", now)), 0o644)

	hits := parseSMTPBlocked(klog, ports)
	if len(hits) == 0 {
		r.pass++
		r.printf("%s No blocked outgoing mail since the last check.\n", cOK)
		return
	}

	panelUser := map[string]bool{}
	for _, c := range strings.Split(db.Cmd("SELECT server FROM users", "-N", "-B").Timeout(10*time.Second).NoErr().Str(), "\n") {
		if c = strings.TrimSpace(c); c != "" {
			panelUser[c] = true
		}
	}
	var msgLines, logLines []string
	var accounts []any
	stamp := time.Now().Format("2006-01-02 15:04:05")
	for i, h := range hits {
		who, panel := smtpHitWho(h.uid, panelUser)
		line := smtpHitLine(who, h)
		logLines = append(logLines, stamp+" "+strings.TrimPrefix(line, "- "))
		if i < 10 {
			msgLines = append(msgLines, line)
			accounts = append(accounts, ojson.New().Set("user", who).Set("panel_account", panel).Set("attempts", h.attempts).Set("servers", len(h.dsts)).Set("first", h.first).Set("last", h.last))
		}
	}
	if f, err := os.OpenFile(smtpBlockLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.WriteString(strings.Join(logLines, "\n") + "\n")
		f.Close()
	}

	r.warn++
	r.atLeast1()
	r.printf("%s Blocked outgoing mail from %d account(s) since the last check.\n", cWarn, len(hits))
	more := ""
	if len(hits) > 10 {
		more = fmt.Sprintf("\n...and %d more", len(hits)-10)
	}
	r.writeNotification("warning", "security", smtpBlockTitle,
		fmt.Sprintf("The outgoing port 25 block stopped these accounts from connecting straight to other mail servers:\n%s%s\nMalware on a hacked website sends spam this way, so scan the websites of those accounts. Later detections are added to %s. A website that really has to send on port 25 can be allowed with: opencli email-smtp-block allow <user>", strings.Join(msgLines, "\n"), more, smtpBlockLog),
		ojson.Compact(ojson.New().Set("kind", "smtp_block").Set("accounts", accounts)))
}
