// ##############################################################################
// Script Name: internal/commands/security/checks_os.go
// Description: Operating system support end, a newer kernel waiting for a reboot and kernel livepatching, for opencli security status.
// Usage: opencli security status [--json]
// Author: Stefan Pejcic
// Created: 07.12.2026
// Last Modified: 21.12.2026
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
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/livepatch"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

var (
	osRelease = "/etc/os-release"
	bootDir   = "/boot"
	eolCache  = "/var/cache/openpanel/security"
	// a var so tests don't go to the network
	eolFetch = fetchEOL
)

// os-release names to endoflife.date products, same list as the OpenAdmin dashboard
var eolProducts = []struct {
	re      *regexp.Regexp
	product string
}{
	{regexp.MustCompile(`^Ubuntu (\d+\.\d+)`), "ubuntu"},
	{regexp.MustCompile(`^Debian GNU/Linux (\d+)`), "debian"},
	{regexp.MustCompile(`^AlmaLinux (\d+)`), "almalinux"},
	{regexp.MustCompile(`^Rocky Linux (\d+)`), "rocky-linux"},
	{regexp.MustCompile(`^CentOS Stream (\d+)`), "centos-stream"},
	{regexp.MustCompile(`^CentOS Linux (\d+)`), "centos"},
	{regexp.MustCompile(`^Red Hat Enterprise Linux[^\d]*(\d+)`), "rhel"},
}

type eolInfo struct {
	EOL             string `json:"eol"`
	ExtendedSupport string `json:"extendedSupport"`
	FetchedAt       int64  `json:"fetched_at"`
}

func fetchEOL(product, cycle string) (eolInfo, error) {
	var e eolInfo
	c := &http.Client{Timeout: 10 * time.Second}
	resp, err := c.Get("https://endoflife.date/api/" + product + "/" + cycle + ".json")
	if err != nil {
		return e, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return e, os.ErrNotExist
	}
	// the api gives eol and extendedSupport as a date, or false when there is none
	var raw map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return e, err
	}
	e.EOL, _ = raw["eol"].(string)
	e.ExtendedSupport, _ = raw["extendedSupport"].(string)
	return e, nil
}

// eolFor is cached a week on disk, support dates don't move and the check runs every time the page is opened
func eolFor(product, cycle string) eolInfo {
	path := filepath.Join(eolCache, "eol-"+product+"-"+cycle+".json")
	var cached eolInfo
	if json.Unmarshal([]byte(conf.Read(path)), &cached) == nil && now().Unix()-cached.FetchedAt < 7*86400 {
		return cached
	}
	e, err := eolFetch(product, cycle)
	if err != nil {
		// an old answer beats none when endoflife.date is down
		return cached
	}
	e.FetchedAt = now().Unix()
	os.MkdirAll(eolCache, 0o755)
	if b, err := json.Marshal(e); err == nil {
		os.WriteFile(path, b, 0o644)
	}
	return e
}

// verCmp compares kernel versions number by number, 6.12.0-55 sorts after 6.12.0-9
var verPartRe = rx.New(`\d+|[^\d]+`)

func verCmp(a, b string) int {
	x, y := verPartRe.FindAllString(a, -1), verPartRe.FindAllString(b, -1)
	for i := 0; i < len(x) && i < len(y); i++ {
		if x[i] == y[i] {
			continue
		}
		xn, e1 := strconv.Atoi(x[i])
		yn, e2 := strconv.Atoi(y[i])
		if e1 == nil && e2 == nil {
			if xn < yn {
				return -1
			}
			return 1
		}
		if x[i] < y[i] {
			return -1
		}
		return 1
	}
	return len(x) - len(y)
}

// newestKernel is the highest vmlinuz in /boot, the rescue image doesn't count
func newestKernel() string {
	files, _ := filepath.Glob(filepath.Join(bootDir, "vmlinuz-*"))
	best := ""
	for _, f := range files {
		v := strings.TrimPrefix(filepath.Base(f), "vmlinuz-")
		if strings.Contains(v, "rescue") {
			continue
		}
		if best == "" || verCmp(v, best) > 0 {
			best = v
		}
	}
	return best
}

var runningKernel = func() string { return strings.TrimSpace(sh.C("uname", "-r").Timeout(quick).NoErr().Str()) }

var livepatchTool = livepatch.Tool

func osLayer() Layer {
	l := Layer{ID: "os", Facts: map[string]any{}}
	name := conf.Get(osRelease, "PRETTY_NAME")
	l.Facts["name"] = name

	running, newest := runningKernel(), newestKernel()
	l.Facts["kernel_running"] = running
	pending := running != "" && newest != "" && verCmp(newest, running) > 0
	l.Facts["kernel_pending"] = pending
	if pending {
		l.Facts["kernel_newest"] = newest
	}
	lp := livepatchTool()
	if lp != "" {
		l.Facts["livepatch"] = lp
	}

	days := 0
	known := false
	for _, p := range eolProducts {
		g := p.re.FindStringSubmatch(name)
		if g == nil {
			continue
		}
		l.Facts["product"], l.Facts["cycle"] = p.product, g[1]
		e := eolFor(p.product, g[1])
		if t, err := time.Parse("2006-01-02", e.EOL); err == nil {
			known = true
			days = int(t.Sub(now()).Hours() / 24)
			l.Facts["eol"] = e.EOL
			l.Facts["eol_days"] = days
			if es, err := time.Parse("2006-01-02", e.ExtendedSupport); err == nil && es.After(now()) {
				l.Facts["extended_support"] = e.ExtendedSupport
			}
		}
		break
	}

	switch {
	case known && days < 0, pending && lp == "":
		l.State = stWarn
	case known && days < 183:
		// about six months, the same warning the dashboard shows
		l.State = stPartial
	case name == "":
		l.State = stUnknown
	default:
		l.State = stOn
	}
	return l
}
