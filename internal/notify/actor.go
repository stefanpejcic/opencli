// ##############################################################################
// Script Name: internal/notify/actor.go
// Description: Who started a command, and log lines without passwords for notifications.
// Usage: imported by command packages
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

package notify

import (
	"net"
	"os"
	"strings"
	"unicode"

	"opencli/internal/ojson"
	"opencli/internal/rx"
)

// ActorEnv is set by whatever starts opencli for someone, "via|name|ip", every opencli it runs inherits it
const ActorEnv = "OPENCLI_ACTOR"

var actorVia = map[string]bool{"openadmin": true, "api": true, "whmcs": true, "panel": true, "cluster": true, "webterminal": true}

// Actor is who started this command, nil when nothing says so (cron, an update or a script)
func Actor() *ojson.Object {
	via, rest, _ := strings.Cut(os.Getenv(ActorEnv), "|")
	name, ip, _ := strings.Cut(rest, "|")
	// the broker runs what users do in OpenPanel, who it was is in the account's activity log
	if os.Getenv("OPENCLI_CALLER") == "openpanel" {
		via, name, ip = "panel", "", ""
	}
	if !actorVia[via] {
		if os.Getenv("SSH_CONNECTION")+os.Getenv("SSH_CLIENT") == "" && os.Getenv("SUDO_USER") == "" {
			return nil
		}
		via, name = "terminal", os.Getenv("SUDO_USER")
		if name == "" {
			name = "root"
		}
		ip, _, _ = strings.Cut(os.Getenv("SSH_CONNECTION")+os.Getenv("SSH_CLIENT"), " ")
	}
	o := ojson.New().Set("via", via)
	if name = short(name, 64); name != "" {
		o.Set("name", name)
	}
	if addr := net.ParseIP(ip); addr != nil {
		o.Set("ip", addr.String())
	}
	return o
}

// actorPlace is how the emails name the place, OpenAdmin has its own words
var actorPlace = map[string]string{"openadmin": "in OpenAdmin", "api": "through the API", "whmcs": "from WHMCS", "panel": "in OpenPanel",
	"cluster": "from the master server", "webterminal": "in the OpenAdmin terminal", "terminal": "in a terminal"}

// ActorText is one sentence for the email and webhook, empty without an actor
func ActorText(o *ojson.Object) string {
	if o == nil {
		return ""
	}
	s := "Done"
	if n := o.Str("name"); n != "" {
		s += " by " + n
	}
	s += " " + actorPlace[o.Str("via")]
	if ip := o.Str("ip"); ip != "" {
		s += " from " + ip
	}
	return s + "."
}

func short(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

var (
	secretURLRe = rx.New(`(\w+://[^\s:/@]*):[^\s@]+@`)
	secretKVRe  = rx.New(`(?i)([\w-]*(?:passw(?:or)?d|passphrase|pwd|secret|token|api[_-]?key|private[_-]?key|license[_-]?key)["']?\s*(?:[:=]>?|\bis\b)\s*)("[^"]*"|'[^']*'|[^\s,;]+)`)
	secretHdrRe = rx.New(`(?i)(authorization:?\s*|\b)((?:bearer|basic)\s+)[\w.~+/=-]{8,}`)
	secretKeyRe = rx.New(`\b(eyJ[\w-]{10,}\.[\w.-]+|enterprise-[\w-]+)`)
)

const (
	logLine  = 400
	logTotal = 3000
)

// CleanLog removes passwords, tokens and keys from log lines and keeps the newest part when there's too much
func CleanLog(s string) string {
	s = secretURLRe.ReplaceAllString(s, "$1:***@")
	s = secretHdrRe.ReplaceAllString(s, "$1$2***")
	s = secretKVRe.ReplaceAllString(s, "$1***")
	s = secretKeyRe.ReplaceAllString(s, "***")
	lines := strings.Split(strings.ReplaceAll(s, "\r", ""), "\n")
	size := 0
	for i := len(lines) - 1; i >= 0; i-- {
		if r := []rune(lines[i]); len(r) > logLine {
			lines[i] = string(r[:logLine]) + "..."
		}
		if size += len(lines[i]) + 1; size > logTotal {
			lines = lines[i+1:]
			break
		}
	}
	return strings.Join(lines, "\n")
}
