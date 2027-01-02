// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_traffic.go
// Description: What an IP or everyone did on the websites lately, from the end of the access logs, for the traffic alerts.
// Usage: opencli sentinel [--startup] [--report] [--action=<name> --title=<title> --message=<msg> [--severity=<level>] [--details=<json> [--merge-key=<key>]] [--no-send]] [--relay=<server> [--relay-ip=<ip>]]
// Author: Archil Gogia
// Created: 30.12.2026
// Last Modified: 30.12.2026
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
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"opencli/internal/ojson"
	"opencli/internal/owner"
)

const (
	trafficMinutes = 10
	trafficTop     = 5
	// only the end of each log is read, a busy one can be gigabytes
	trafficTail  = 8 << 20
	trafficTotal = 64 << 20
)

type hit struct {
	domain, ip, path, agent string
	status                  int
	bytes                   int64
}

// recentHits are the requests since the given time, partial when the logs have more than was read
func recentHits(base string, since time.Time) (hits []hit, partial bool) {
	files, _ := filepath.Glob(filepath.Join(base, "*", "access.log"))
	left := int64(trafficTotal)
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil || !st.Mode().IsRegular() || st.Size() == 0 || st.ModTime().Before(since) {
			continue
		}
		size := min(st.Size(), trafficTail, left)
		if size <= 0 {
			return hits, true
		}
		raw, err := tailBytes(f, st.Size(), size)
		if err != nil {
			continue
		}
		left -= size
		reached := size == st.Size()
		domain := filepath.Base(filepath.Dir(f))
		ls := bytes.Split(raw, []byte("\n"))
		// newest are last, a slow request is logged late so a few old ones don't stop it
		old := 0
		for i := len(ls) - 1; i >= 0; i-- {
			h, at, ok := parseHit(ls[i])
			if !ok {
				continue
			}
			if at.Before(since) {
				if old++; old > 20 {
					reached = true
					break
				}
				continue
			}
			h.domain = domain
			hits = append(hits, h)
		}
		partial = partial || !reached
	}
	return hits, partial
}

func tailBytes(path string, size, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.NewSectionReader(f, size-n, n))
}

func parseHit(l []byte) (h hit, at time.Time, ok bool) {
	var e struct {
		TS      float64 `json:"ts"`
		Status  int     `json:"status"`
		Size    int64   `json:"size"`
		Request struct {
			IP      string              `json:"remote_ip"`
			Method  string              `json:"method"`
			URI     string              `json:"uri"`
			Headers map[string][]string `json:"headers"`
		} `json:"request"`
	}
	if len(l) == 0 || json.Unmarshal(l, &e) != nil || e.Request.IP == "" {
		return h, at, false
	}
	// what comes after ? can hold tokens and makes every request look different
	path, _, _ := strings.Cut(e.Request.URI, "?")
	h = hit{ip: strings.TrimPrefix(e.Request.IP, "::ffff:"), path: cut(e.Request.Method+" "+path, 120), status: e.Status, bytes: e.Size}
	if ua := e.Request.Headers["User-Agent"]; len(ua) > 0 {
		h.agent = cut(ua[0], 120)
	}
	return h, time.UnixMilli(int64(e.TS * 1000)), true
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// tally counts keys, top are the most common ones
type tally map[string]int

func (t tally) top(n int) []string {
	keys := make([]string, 0, len(t))
	for k := range t {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if t[keys[i]] != t[keys[j]] {
			return t[keys[i]] > t[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys[:min(n, len(keys))]
}

type trafficInfo struct {
	requests, refused    int
	bytes                int64
	partial              bool
	sites, paths, agents tally
	codes                map[string]tally
	missing              tally
}

// describe sums up the requests of one IP, or of everyone when ip is empty
func describe(hits []hit, ip string, partial bool) *trafficInfo {
	t := &trafficInfo{partial: partial, sites: tally{}, paths: tally{}, agents: tally{}, codes: map[string]tally{}, missing: tally{}}
	for _, h := range hits {
		if ip != "" && h.ip != ip {
			continue
		}
		key := h.domain + " " + h.path
		t.requests++
		t.bytes += h.bytes
		if h.status >= 400 && h.status < 500 {
			t.refused++
		}
		if h.status == 404 {
			t.missing[key]++
		}
		t.sites[h.domain]++
		t.paths[key]++
		if h.agent != "" {
			t.agents[h.agent]++
		}
		if t.codes[key] == nil {
			t.codes[key] = tally{}
		}
		t.codes[key][fmt.Sprint(h.status)]++
	}
	return t
}

// guess is said only when most of the requests are clearly the same thing
func (t *trafficInfo) guess() string {
	if t.requests == 0 {
		return fmt.Sprintf("It finished no request in the last %d minutes, so these may be connections that are only held open.", trafficMinutes)
	}
	if t.requests < 20 {
		return ""
	}
	login, target := 0, tally{}
	for k, n := range t.paths {
		domain, path, _ := strings.Cut(k, " ")
		if strings.HasPrefix(path, "POST ") && (strings.HasSuffix(path, "/wp-login.php") || strings.HasSuffix(path, "/xmlrpc.php")) {
			login += n
			target[domain] += n
		}
	}
	gone := 0
	for _, n := range t.missing {
		gone += n
	}
	page := t.paths.top(1)[0]
	switch {
	case login*10 >= t.requests*6:
		if len(target) > 1 {
			return fmt.Sprintf("Looks like password guessing on the WordPress login of %d websites.", len(target))
		}
		return "Looks like password guessing on the WordPress login of " + target.top(1)[0] + "."
	case gone*10 >= t.requests*6 && len(t.missing) >= 20:
		return fmt.Sprintf("Looks like a scan for weak spots: it asked for %d pages that don't exist.", len(t.missing))
	case t.paths[page]*10 >= t.requests*8 && t.requests >= 300:
		domain, path, _ := strings.Cut(page, " ")
		return "Opens the same page of " + domain + " over and over: " + path + "."
	}
	if a := t.agents.top(1); len(a) > 0 && t.agents[a[0]]*10 >= t.requests*8 {
		if l := strings.ToLower(a[0]); strings.Contains(l, "bot") || strings.Contains(l, "crawl") || strings.Contains(l, "spider") {
			return "It says it is a crawler that indexes websites."
		}
	}
	return ""
}

// object is what OpenAdmin shows on the Notifications page
func (t *trafficInfo) object(owners map[string]string) *ojson.Object {
	o := ojson.New().Set("minutes", trafficMinutes).Set("requests", t.requests).Set("refused", t.refused).Set("bytes", t.bytes).Set("partial", t.partial)
	var sites, paths, agents []any
	for _, d := range t.sites.top(trafficTop) {
		sites = append(sites, ojson.New().Set("domain", d).Set("user", strings.TrimSpace(owners[strings.ToLower(d)])).Set("requests", t.sites[d]))
	}
	for _, k := range t.paths.top(trafficTop) {
		domain, path, _ := strings.Cut(k, " ")
		paths = append(paths, ojson.New().Set("path", path).Set("domain", domain).Set("requests", t.paths[k]).Set("status", atoi(t.codes[k].top(1)[0])))
	}
	for _, a := range t.agents.top(3) {
		agents = append(agents, ojson.New().Set("name", a).Set("requests", t.agents[a]))
	}
	return o.Set("sites", sites).Set("paths", paths).Set("agents", agents)
}

// text is the same for the email and webhook
func (t *trafficInfo) text(owners map[string]string) string {
	if t.requests == 0 {
		return ""
	}
	more := ""
	if t.partial {
		more = "+"
	}
	out := fmt.Sprintf("%d%s requests in the last %d minutes, %d refused.", t.requests, more, trafficMinutes, t.refused)
	var l []string
	for _, d := range t.sites.top(trafficTop) {
		who := ""
		if u := owners[strings.ToLower(d)]; u != "" {
			who = " (" + u + ")"
		}
		l = append(l, fmt.Sprintf("%s%s %d", d, who, t.sites[d]))
	}
	out += "\nWebsites: " + strings.Join(l, ", ")
	l = nil
	for _, k := range t.paths.top(trafficTop) {
		domain, path, _ := strings.Cut(k, " ")
		l = append(l, fmt.Sprintf("%s on %s %d (answered %s)", path, domain, t.paths[k], t.codes[k].top(1)[0]))
	}
	return out + "\nMost opened: " + strings.Join(l, ", ")
}

func sources(t tally) []any {
	var out []any
	for _, ip := range t.top(trafficTop) {
		out = append(out, ojson.New().Set("ip", ip).Set("count", t[ip]))
	}
	return out
}

// synGuess says if the addresses are worth blocking, a flood with fake ones has a few connections from each
func synGuess(from tally, count int) string {
	if len(from) == 0 {
		return ""
	}
	top := from.top(1)[0]
	switch {
	case from[top]*2 >= count:
		return fmt.Sprintf("Most of them are from %s, so blocking it should help.", top)
	case len(from)*5 >= count:
		return fmt.Sprintf("They come from %d different addresses with only a few each, so the addresses are most likely fake and blocking them doesn't help.", len(from))
	}
	return ""
}

// peerIP is the address of the other side in a line of ss
func peerIP(l string) string {
	p := field(l, 5)
	if i := strings.LastIndex(p, ":"); i > 0 {
		p = p[:i]
	}
	p, _, _ = strings.Cut(strings.Trim(p, "[]"), "%")
	return strings.TrimPrefix(p, "::ffff:")
}

var domainOwners = func() map[string]string {
	m, err := owner.All()
	if err != nil {
		return map[string]string{}
	}
	return m
}
