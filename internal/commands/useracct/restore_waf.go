// ##############################################################################
// Script Name: internal/commands/useracct/restore_waf.go
// Description: Firewall settings of a domain (mode, protection level, app profiles, disabled rules), read from a backup as plain values.
// Usage: used by opencli user-restore
// Author: Stefan Pejcic
// Created: 23.12.2026
// Last Modified: 23.12.2026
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

package useracct

import (
	"slices"
	"sort"
	"strings"

	"opencli/internal/conf"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

var (
	wafModeRe    = rx.New(`^SecRuleEngine\s+(On|Off|DetectionOnly)$`)
	wafLevelRe   = rx.New(`^SecAction "id:10100,phase:1,pass,nolog,setvar:tx\.blocking_paranoia_level=[1-4],setvar:tx\.inbound_anomaly_score_threshold=[0-9]{1,4},setvar:tx\.outbound_anomaly_score_threshold=[0-9]{1,4}"$`)
	wafProfileRe = rx.New(`^Include\s+\S*/([a-z0-9]{1,32})-rule-exclusions-plugin/plugins/([a-z0-9]+)-rule-exclusions-(?:config|before|after)\.conf$`)
	wafRuleIDRe  = rx.New(`^[0-9]{1,10}$`)
	wafTagRe     = rx.New(`^[A-Za-z0-9._/:-]{1,128}$`)
	// CRS rules that only add up the score, without them the WAF shows as on and blocks nothing, the panel refuses them too
	wafScoringRe = rx.New(`^(?:949|959|980)`)

	wafPluginsDir = "/etc/openpanel/caddy/coreruleset-plugins/"
)

const wafPatchesInclude = "Include /etc/openpanel/caddy/virtual-patching/wordpress/*.conf"

type wafSettings struct {
	mode     string
	level    string
	profiles []string
	rules    []string
	tags     []string
}

// readWAF takes only values it knows from the directives of an archived Caddy file, anything else in there is ignored
func readWAF(content string) (s wafSettings) {
	add := func(list *[]string, v string) {
		if !slices.Contains(*list, v) {
			*list = append(*list, v)
		}
	}
	inside := false
	for _, l := range strings.Split(content, "\n") {
		l = strings.TrimSpace(l)
		if !inside {
			inside = strings.HasPrefix(l, "directives `")
			continue
		}
		if l == "`" {
			inside = false
			continue
		}
		f := strings.Fields(l)
		switch {
		case len(f) == 0:
		case f[0] == "SecRuleEngine":
			if m := wafModeRe.FindStringSubmatch(l); m != nil && s.mode == "" {
				s.mode = m[1]
			}
		case f[0] == "SecAction":
			if s.level == "" && wafLevelRe.MatchString(l) {
				s.level = l
			}
		case f[0] == "Include":
			if m := wafProfileRe.FindStringSubmatch(l); m != nil && m[1] == m[2] {
				add(&s.profiles, m[1])
			}
		case f[0] == "SecRuleRemoveById":
			for _, id := range f[1:] {
				if wafRuleIDRe.MatchString(id) && id != "007" && !wafScoringRe.MatchString(id) {
					add(&s.rules, id)
				}
			}
		case f[0] == "SecRuleRemoveByTag":
			for _, t := range f[1:] {
				if t = strings.Trim(t, `"`); wafTagRe.MatchString(t) && t != "example" {
					add(&s.tags, t)
				}
			}
		}
	}
	// same order as the panel, domains with the same directives share one WAF instance in caddy
	sort.Slice(s.rules, func(i, j int) bool {
		if len(s.rules[i]) != len(s.rules[j]) {
			return len(s.rules[i]) < len(s.rules[j])
		}
		return s.rules[i] < s.rules[j]
	})
	return s
}

// applyWAF writes the settings into a fresh Caddy file the way the panel does, module says if this server uses the WAF, missing are the profiles it has no plugin for
func applyWAF(content string, s wafSettings, module bool) (out string, missing []string) {
	var before, after []string
	if s.level != "" {
		before = append(before, s.level)
	}
	wordpress := false
	for _, p := range s.profiles {
		file := func(stage string) string {
			return wafPluginsDir + p + "-rule-exclusions-plugin/plugins/" + p + "-rule-exclusions-" + stage + ".conf"
		}
		if !conf.IsFile(file("before")) {
			missing = append(missing, p)
			continue
		}
		for _, stage := range []string{"config", "before"} {
			if conf.IsFile(file(stage)) {
				before = append(before, "Include "+file(stage))
			}
		}
		if conf.IsFile(file("after")) {
			after = append(after, "Include "+file("after"))
		}
		wordpress = wordpress || p == "wordpress"
	}
	if wordpress {
		before = append(before, wafPatchesInclude)
	}
	removals := len(s.rules)+len(s.tags) > 0

	var lines []string
	inside := false
	for _, l := range strings.Split(content, "\n") {
		t := strings.TrimSpace(l)
		if !inside {
			inside = strings.HasPrefix(t, "directives `")
			lines = append(lines, l)
			continue
		}
		indent := l[:len(l)-len(strings.TrimLeft(l, " \t"))]
		switch {
		case t == "`":
			inside = false
			if removals {
				in := strings.Repeat(" ", 12)
				lines = append(lines, in+strings.Join(append([]string{"SecRuleRemoveById 007"}, s.rules...), " "), in+`SecRuleRemoveByTag "example"`)
				for _, tag := range s.tags {
					lines = append(lines, in+`SecRuleRemoveByTag "`+tag+`"`)
				}
			}
			lines = append(lines, l)
		case removals && strings.HasPrefix(t, "SecRuleRemoveBy"):
			// written again at the end of the block
		case strings.HasPrefix(t, "Include") && strings.Contains(t, "/coreruleset/rules/"):
			for _, d := range before {
				lines = append(lines, indent+d)
			}
			lines = append(lines, l)
			for _, d := range after {
				lines = append(lines, indent+d)
			}
		case strings.HasPrefix(t, "SecRuleEngine ") && s.mode != "" && (module || s.mode == "Off"):
			// Off can also come from the account's waf.disabled, a single domain can still have it on
			lines = append(lines, indent+"SecRuleEngine "+s.mode)
		default:
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n"), missing
}

// restoreWAF brings back the firewall settings of a domain, domains-add gave it the defaults
func (r *restoreJob) restoreWAF(domain string) {
	// a suspended domain keeps its real Caddy file there
	src := r.work + "/caddy/suspended/" + domain + ".conf"
	if !restoreRegular(src) {
		src = r.work + "/caddy/domains/" + domain + ".conf"
	}
	if !restoreRegular(src) {
		return
	}
	vhost := "/etc/openpanel/caddy/domains/" + domain + ".conf"
	fresh := conf.Read(vhost)
	updated, missing := applyWAF(fresh, readWAF(conf.Read(src)), conf.ModuleEnabled("waf"))
	if len(missing) > 0 {
		r.warn("Firewall profiles of '" + domain + "' that this server doesn't have were left out: " + strings.Join(missing, ", ") + ".")
	}
	if updated == fresh {
		return
	}
	if err := conf.WriteInPlace(vhost, updated); err != nil {
		r.warn("Firewall settings of '" + domain + "' could not be restored: " + err.Error())
		return
	}
	r.log("Firewall settings restored: " + domain)
	if strings.Contains(updated, wafPatchesInclude) {
		// the rules aren't on servers without WordPress
		sh.Opencli("waf", "ruleset", "update").Quiet().Background()
	}
	if strings.Contains(fresh, "SecRuleEngine On") && strings.Contains(updated, "SecRuleEngine Off") {
		r.warn("The firewall of '" + domain + "' is off, as it was in the backup.")
	}
}
