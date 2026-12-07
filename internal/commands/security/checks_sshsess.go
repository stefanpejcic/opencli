// ##############################################################################
// Script Name: internal/commands/security/checks_sshsess.go
// Description: Who is logged in over SSH right now and the logins of the last week, for opencli security status.
// Usage: opencli security status [--json]
// Author: Stefan Pejcic
// Created: 07.12.2026
// Last Modified: 07.12.2026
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

package security

import (
	"net"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"opencli/internal/sh"
)

var (
	sshSockets = func() string { return sh.C("ss", "-tnpH", "state", "established").Timeout(quick).NoErr().Str() }
	sshProc    = func(pid string) string {
		b, _ := os.ReadFile("/proc/" + pid + "/cmdline")
		return strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
	}
	// journalctl filters with -g itself, so only the matching lines come back instead of a week of sshd noise
	sshJournal = func(since, grep string) string {
		return sh.LowPrio("journalctl", "-q", "--since", since, "-o", "short-iso", "SYSLOG_IDENTIFIER=sshd", "SYSLOG_IDENTIFIER=sshd-session", "-g", grep).Timeout(30 * time.Second).NoErr().Str()
	}
	ssPIDRe     = regexp.MustCompile(`pid=(\d+)`)
	sshAcceptRe = regexp.MustCompile(`^(\S+) \S+ sshd(?:-session)?\[\d+\]: Accepted (\S+) for (\S+) from (\S+) port`)
	sshFailedRe = regexp.MustCompile(`^(\S+) \S+ sshd(?:-session)?\[\d+\]: (?:Failed \S+ for|Invalid user)`)
)

type sshSession struct {
	User  string `json:"user"`
	IP    string `json:"ip"`
	Count int    `json:"count"`
}

type sshLoginEntry struct {
	Time   string `json:"time"`
	User   string `json:"user"`
	IP     string `json:"ip"`
	Method string `json:"method"`
}

// activeSSH is the logged-in sessions per user and IP, the same way the OpenAdmin terminal tells them apart: an sshd monitor ([priv]) and its session process on one connection
func activeSSH() []sshSession {
	holders := map[string][]string{}
	for _, line := range strings.Split(sshSockets(), "\n") {
		if !strings.Contains(line, `"sshd`) {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		for _, m := range ssPIDRe.FindAllStringSubmatch(line, -1) {
			holders[f[3]] = append(holders[f[3]], m[1])
		}
	}
	counts := map[[2]string]int{}
	for peer, pids := range holders {
		user, monitor := "", false
		for _, pid := range pids {
			name, state, ok := strings.Cut(sshProc(pid), ": ")
			if !ok || !strings.HasPrefix(name, "sshd") {
				continue
			}
			if strings.HasSuffix(state, " [priv]") {
				monitor = true
			} else if !strings.Contains(state, "[") {
				// "root@pts/0" with a terminal, plain "root" without one
				user = strings.Fields(strings.SplitN(state, "@", 2)[0])[0]
			}
		}
		host, _, err := net.SplitHostPort(peer)
		if !monitor || user == "" || err != nil {
			continue
		}
		counts[[2]string{user, strings.TrimPrefix(host, "::ffff:")}]++
	}
	out := []sshSession{}
	for k, n := range counts {
		out = append(out, sshSession{User: k[0], IP: k[1], Count: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].User+out[i].IP < out[j].User+out[j].IP })
	return out
}

func sshSessions() Layer {
	l := Layer{ID: "ssh_sessions", Facts: map[string]any{}}
	l.Facts["active"] = activeSSH()
	var logins []sshLoginEntry
	ips := map[string]bool{}
	password, rootPassword, failed := 0, 0, 0
	for _, line := range strings.Split(sshJournal("-7d", "^Accepted "), "\n") {
		if m := sshAcceptRe.FindStringSubmatch(line); m != nil {
			logins = append(logins, sshLoginEntry{Time: m[1], Method: m[2], User: m[3], IP: m[4]})
			ips[m[4]] = true
			if m[2] == "password" || m[2] == "keyboard-interactive/pam" {
				password++
				if m[3] == "root" {
					rootPassword++
				}
			}
		}
	}
	for _, line := range strings.Split(sshJournal("-24h", "^(Failed \\S+ for|Invalid user) "), "\n") {
		if sshFailedRe.MatchString(line) {
			failed++
		}
	}
	l.Facts["logins_7d"] = len(logins)
	l.Facts["ips_7d"] = len(ips)
	l.Facts["password_logins_7d"] = password
	l.Facts["root_password_logins_7d"] = rootPassword
	l.Facts["failed_24h"] = failed
	// newest first, a handful is enough for the page
	recent := []sshLoginEntry{}
	for i := len(logins) - 1; i >= 0 && len(recent) < 5; i-- {
		recent = append(recent, logins[i])
	}
	l.Facts["recent"] = recent
	if rootPassword > 0 {
		// someone got in as root with only a password this week
		l.State = stWarn
	} else {
		l.State = stOn
	}
	return l
}
