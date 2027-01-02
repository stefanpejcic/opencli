// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_reboot.go
// Description: Check system services, traffic and resource usage, and log/send custom notifications on request.
// Usage: opencli sentinel [--startup] [--report] [--action=<name> --title=<title> --message=<msg> [--severity=<level>] [--details=<json> [--merge-key=<key>]] [--no-send]] [--relay=<server> [--relay-ip=<ip>]]
// Author: Stefan Pejcic
// Created: 01.01.2027
// Last Modified: 01.01.2027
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
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"opencli/internal/rx"
)

// one log per administrator and reseller, written by OpenAdmin, lines are "2006-01-02 15:04:05  IP  action" in the server's timezone
var adminActivityDir = "/var/log/openpanel/admin/activity"

const (
	// OpenAdmin runs reboot 15 seconds after the click, the rest is for a busy server
	rebootRequestWindow = 5 * time.Minute
	// systemd can hold a requested reboot back this long, for example while unattended-upgrades finishes
	rebootDelayMax = 45 * time.Minute
)

// OpenAdmin adds " (failed)" when the reboot didn't start, those are not matched
var adminRebootActions = map[string]string{
	"Rebooted the server":               "OpenAdmin",
	"POST /api/server/reboot (via API)": "the OpenAdmin API",
}

var activityFileRe = rx.New(`^([A-Za-z0-9._-]+)\.log([.-][0-9]+(\.gz)?)?$`)

// adminReboot is what the activity logs say about a reboot
type adminReboot struct {
	found bool
	known bool // the logs reach back to the shutdown, so no entry means it wasn't OpenAdmin
	via   string
	user  string
	ip    string
	at    time.Time
}

func (a adminReboot) by() string {
	s := a.via + " by administrator " + a.user
	if ip := net.ParseIP(a.ip); ip != nil && !ip.IsUnspecified() {
		s += " (IP " + a.ip + ")"
	}
	return s + " at " + a.at.Format("2006-01-02 15:04:05")
}

// findAdminReboot looks for a reboot from OpenAdmin shortly before down, between the start of the previous boot and this one
func findAdminReboot(dir string, prevBoot, down, boot time.Time) adminReboot {
	var res adminReboot
	files, err := os.ReadDir(dir)
	if err != nil || down.IsZero() {
		return res
	}
	known, delayed := true, false
	covered := map[string]bool{}
	for _, f := range files {
		m := activityFileRe.FindStringSubmatch(f.Name())
		if m == nil {
			continue
		}
		user, path := m[1], filepath.Join(dir, f.Name())
		covered[user] = covered[user] || false
		info, err := os.Stat(path)
		if err != nil {
			known = false
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			known = false
			continue
		}
		text := string(b)
		if strings.HasSuffix(path, ".gz") {
			text = readMaybeGz(path)
		}
		ls := strings.Split(strings.TrimRight(text, "\n\x00"), "\n")
		for i, l := range ls {
			// a hard reset can leave zero bytes in the file
			p := strings.SplitN(strings.Trim(l, "\x00\r"), "  ", 3)
			if len(p) != 3 {
				continue
			}
			at, err := time.ParseInLocation("2006-01-02 15:04:05", p[0], time.Local)
			if err != nil {
				continue
			}
			via := adminRebootActions[p[2]]
			// the time of the file stays right when the timezone or the clock changed since
			if via != "" && i == len(ls)-1 && info.ModTime().Before(boot) {
				at = info.ModTime()
			}
			if !at.Before(boot) {
				continue
			}
			covered[user] = true
			if via == "" || at.Before(prevBoot) {
				continue
			}
			if at.Before(down.Add(-rebootRequestWindow)) {
				delayed = delayed || !at.Before(down.Add(-rebootDelayMax))
				continue
			}
			// the first request is the one that restarted it
			if !res.found || at.Before(res.at) {
				res = adminReboot{found: true, via: via, user: user, ip: p[1], at: at}
			}
		}
	}
	for _, ok := range covered {
		known = known && ok
	}
	res.known = known && !delayed && len(covered) > 0
	return res
}

// logTime is the time at the start of a journal or syslog line, zero when there is none
func logTime(line string) time.Time {
	ts := field(line, 1)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05-0700"} {
		if t, err := time.Parse(layout, ts); err == nil {
			return t
		}
	}
	t, _ := time.ParseInLocation("2006-01-02T15:04:05", prefix19(ts), time.Local)
	return t
}
