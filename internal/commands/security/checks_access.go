// ##############################################################################
// Script Name: internal/commands/security/checks_access.go
// Description: Who can reach OpenAdmin and its API, for opencli security status.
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
	"regexp"
	"strconv"
	"strings"

	"opencli/internal/conf"
)

var (
	caddyfile     = conf.Caddyfile
	adminINI      = conf.AdminINI
	panelConfig   = "/etc/openpanel/openpanel/conf/openpanel.config"
	csfAllow      = "/etc/csf/csf.allow"
	adminDisabled = "/root/openadmin_is_disabled"
	adminOn443    = "/root/disable_2087_port"
	adminRunning  = func() bool { return active("admin") }
	caddyPortRe   = regexp.MustCompile(`reverse_proxy\s+localhost:(\d+)`)
	caddySiteRe   = regexp.MustCompile(`^\s*(?:https?://)?([A-Za-z0-9.-]+)\s*\{`)
)

// adminProxy is the OpenAdmin port and the hostname caddy serves it on over 443, from the HOSTNAME DOMAIN block
func adminProxy() (port int, host string) {
	in := false
	for _, l := range conf.Lines(caddyfile) {
		switch {
		case strings.Contains(l, "# START HOSTNAME DOMAIN #"):
			in = true
			continue
		case strings.Contains(l, "# END HOSTNAME DOMAIN #"):
			in = false
		}
		if !in {
			continue
		}
		if m := caddySiteRe.FindStringSubmatch(l); m != nil && host == "" && m[1] != "example.net" {
			host = m[1]
		}
		if m := caddyPortRe.FindStringSubmatch(l); m != nil && port == 0 {
			port, _ = strconv.Atoi(m[1])
		}
	}
	if port == 0 {
		port = 2087
	}
	return
}

// csfPortOpen is true when the port is open to everyone in TCP_IN, ranges like 32768:60999 included
func csfPortOpen(tcpIn string, port int) bool {
	for _, p := range strings.Split(tcpIn, ",") {
		p = strings.TrimSpace(p)
		if lo, hi, ok := strings.Cut(p, ":"); ok {
			if atoi(lo) <= port && port <= atoi(hi) {
				return true
			}
		} else if p != "" && atoi(p) == port {
			return true
		}
	}
	return false
}

// csfAllowRules counts csf.allow lines that open the port for some IPs only, like tcp|in|d=2087|s=203.0.113.5
func csfAllowRules(port int) int {
	re := regexp.MustCompile(`(^|\|)d=` + strconv.Itoa(port) + `(\||$)`)
	n := 0
	for _, l := range conf.Lines(csfAllow) {
		if f := strings.Fields(strings.SplitN(l, "#", 2)[0]); len(f) > 0 && re.MatchString(f[0]) {
			n++
		}
	}
	return n
}

// adminExposure is shared by the admin and api layers: whether OpenAdmin answers anyone on its port or on the hostname
func adminExposure() (facts map[string]any, open bool, disabled bool) {
	port, host := adminProxy()
	facts = map[string]any{"port": port}
	disabled = conf.Exists(adminDisabled) || !adminRunning()
	facts["disabled"] = disabled
	portOpen := true
	if csfInstalled() {
		portOpen = csfPortOpen(csfValues()["TCP_IN"], port)
		facts["allow_rules"] = csfAllowRules(port)
	} else {
		facts["no_firewall"] = true
	}
	if conf.Exists(adminOn443) {
		// served only on 443 behind the hostname, the port itself isn't public
		portOpen = false
	}
	facts["port_open"] = portOpen
	if host != "" {
		// caddy serves OpenAdmin on the hostname over 443, which a firewall rule for the port doesn't cover
		facts["hostname"] = host
	}
	return facts, portOpen || host != "", disabled
}

func adminAccess() Layer {
	l := Layer{ID: "admin_access"}
	facts, open, disabled := adminExposure()
	basic := conf.Get(adminINI, "basic_auth") == "yes"
	facts["basic_auth"] = basic
	l.Facts = facts
	switch {
	case disabled, !open, basic:
		l.State = stOn
	default:
		// anyone can reach the login page, only the password and 2FA are in the way
		l.State = stPartial
	}
	return l
}

func apiAccess() Layer {
	l := Layer{ID: "api_access"}
	facts, open, disabled := adminExposure()
	enabled := conf.Get(panelConfig, "api") == "on"
	facts["enabled"] = enabled
	l.Facts = facts
	switch {
	case !enabled || disabled:
		l.State = stOn
	case open:
		// basic auth skips /api, so an open port means the api answers the whole internet
		l.State = stWarn
	default:
		l.State = stOn
	}
	return l
}
