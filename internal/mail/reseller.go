// ##############################################################################
// Script Name: internal/mail/reseller.go
// Description: Notifications for resellers about their own accounts.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 31.12.2026
// Last Modified: 31.12.2026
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

package mail

import (
	"os"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/notify"
	"opencli/internal/ojson"
	"opencli/internal/reseller"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

// adminDB has the OpenAdmin accounts, a var for tests
var adminDB = "/etc/openpanel/openadmin/users.db"

// resellerKinds are the user emails a reseller also gets, with the setting that turns each off
var resellerKinds = map[string]string{
	"notify_disk_limit":    "disk",
	"notify_malware_found": "malware",
	"notify_ssl_expiry":    "ssl",
}

// a problem that lasts is repeated after this long
const resellerRepeat = 7*24*time.Hour - time.Hour

var (
	timeLeftRe  = rx.New(`\s*\([^()]*(?:\([^()]*\))?[^()]*left\)`)
	lastErrorRe = rx.New(`(?m) Last error: .*$`)
	checkTimeRe = rx.New(`(?m)^(?:Checked|Scanned): .*$|, checked [0-9-]+ [0-9:]+ [A-Z0-9+-]+`)
)

// sameProblem compares without the parts that change on every check
func sameProblem(a, b string) bool {
	clean := func(s string) string {
		s = timeLeftRe.ReplaceAllStringFunc(s, func(left string) string {
			// the last day is worth another email
			if strings.Contains(left, "less than") || strings.Contains(left, "(1 day") {
				return " (last day)"
			}
			return ""
		})
		return strings.TrimSpace(lastErrorRe.ReplaceAllString(s, ""))
	}
	return clean(a) == clean(b)
}

func activeReseller(name string) bool {
	if name == "" || !safeUser.MatchString(name) {
		return false
	}
	return sh.C("sqlite3", "-readonly", adminDB, "SELECT COUNT(*) FROM user WHERE role='reseller' AND is_active=1 AND username='"+name+"';").NoErr().Str() == "1"
}

// tellReseller passes a user's alert on to the reseller who owns the account
func tellReseller(username, subject, body, key string, extra []string) {
	kind := resellerKinds[key]
	if kind == "" || !safeUser.MatchString(username) {
		return
	}
	owner := db.Value("SELECT owner FROM users WHERE username = '" + db.Escape(username) + "' LIMIT 1")
	if !activeReseller(owner) {
		return
	}
	severity := "warning"
	if kind == "disk" && strings.Contains(subject, "almost") {
		severity = "info"
	}
	// the notification has its own time
	body = strings.TrimSpace(checkTimeRe.ReplaceAllString(body, ""))
	if len(extra) > 0 {
		body += usageText(extra[0])
	}
	// the disk check already reports each account only once until it has space again
	NotifyReseller(owner, kind, severity, subject, body, username, func(old string) bool { return kind != "disk" && sameProblem(old, body) })
}

// usageText is the usage bars of a user's email as plain lines
func usageText(raw string) string {
	v, err := ojson.Parse(raw)
	arr, ok := v.([]any)
	if err != nil || !ok {
		return ""
	}
	out := ""
	for _, it := range arr {
		if o, ok := it.(*ojson.Object); ok {
			pct, _ := o.Get("percent")
			out += "\n- " + o.Str("title") + ": " + o.Str("used") + " of " + o.Str("total") + " (" + ojson.Text(pct) + "%)"
		}
	}
	if out != "" {
		out = "\n" + out
	}
	return out
}

// NotifyReseller writes to the reseller's own notifications and emails them, same says whether an earlier message with this title is about the same thing
func NotifyReseller(name, kind, severity, title, message, account string, same func(old string) bool) bool {
	settings := reseller.NotifySettings(name)
	if conf.Get(settings, kind) == "no" {
		return false
	}
	os.MkdirAll(notify.ResellerDir, 0o750)
	if !notify.AddReseller(name, kind, severity, title, message, account, time.Now().Add(-resellerRepeat), same) {
		return false
	}
	if to := conf.Get(settings, "email"); to != "" {
		Send(to, title, message)
	}
	return true
}
