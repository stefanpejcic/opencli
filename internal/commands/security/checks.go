// ##############################################################################
// Script Name: internal/commands/security/checks.go
// Description: The checks behind opencli security status, one per layer.
// Usage: opencli security status [--json]
// Author: Stefan Pejcic
// Created: 04.12.2026
// Last Modified: 16.12.2026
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
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	clamavpkg "opencli/internal/clamav"
	"opencli/internal/conf"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/waflog"
)

// paths are vars so tests can point them at fixtures
var (
	csfConf        = "/etc/csf/csf.conf"
	csfDeny        = "/etc/csf/csf.deny"
	csfBlocklists  = "/etc/csf/csf.blocklists"
	lfdLog         = "/var/log/lfd.log"
	caddyDomains   = "/etc/openpanel/caddy/domains"
	wafLogDir      = "/var/log/caddy/coraza_waf"
	crsDir         = "/etc/openpanel/caddy/coreruleset"
	rblDir         = "/var/lib/openpanel/rbl"
	notificationsI = "/etc/openpanel/openadmin/config/notifications.ini"
	sshdConfig     = "/etc/ssh/sshd_config"
	now            = time.Now
	// a var so tests run on machines without csf
	csfInstalled = func() bool { return sh.Has("csf") }
)

const quick = 15 * time.Second

var csfLineRe = rx.New(`^\s*([A-Z0-9_]+)\s*=\s*"(.*)"`)

func csfValues() map[string]string {
	m := map[string]string{}
	for _, l := range conf.Lines(csfConf) {
		if g := csfLineRe.FindStringSubmatch(l); g != nil {
			m[g[1]] = g[2]
		}
	}
	return m
}

func atoi(s string) int { n, _ := strconv.Atoi(strings.TrimSpace(s)); return n }

func active(unit string) bool {
	return sh.C("systemctl", "is-active", "--quiet", unit).Timeout(quick).Quiet().OK()
}

// memory of a unit's main process with swap, 0 when it isn't running
func unitMemMB(unit string) int {
	pid := strings.TrimSpace(sh.C("systemctl", "show", "-p", "MainPID", "--value", unit).Timeout(quick).NoErr().Str())
	if pid == "" || pid == "0" {
		return 0
	}
	// swapped-out pages count too, or the figure drops whenever the server is short on memory
	kb := 0
	for _, l := range conf.Lines("/proc/" + pid + "/status") {
		if strings.HasPrefix(l, "VmRSS:") || strings.HasPrefix(l, "VmSwap:") {
			if f := strings.Fields(l); len(f) >= 2 {
				kb += atoi(f[1])
			}
		}
	}
	return (kb + 512) / 1024
}

func containerMemMB(name string) int {
	// the cgroup files include swap, podman stats does not
	if cg := strings.TrimSpace(sh.C("podman", "inspect", "-f", "{{.State.CgroupPath}}", name).Timeout(quick).NoErr().Str()); cg != "" {
		if b := atoi(strings.TrimSpace(conf.Read("/sys/fs/cgroup" + cg + "/memory.current"))); b > 0 {
			b += atoi(strings.TrimSpace(conf.Read("/sys/fs/cgroup" + cg + "/memory.swap.current")))
			return (b + 512*1024) / (1024 * 1024)
		}
	}
	out := sh.C("podman", "stats", "--no-stream", "--format", "{{.MemUsage}}", name).Timeout(quick).NoErr().Str()
	used, _, _ := strings.Cut(out, "/")
	used = strings.TrimSpace(used)
	mult := 1.0
	switch {
	case strings.HasSuffix(used, "GB"):
		mult = 1000
	case strings.HasSuffix(used, "kB"):
		mult = 0.001
	}
	v, err := strconv.ParseFloat(strings.TrimRight(used, "kKMGB"), 64)
	if err != nil {
		return 0
	}
	return int(v*mult + 0.5)
}

func countLines(path string, keep func(string) bool) int {
	n := 0
	for _, l := range conf.Lines(path) {
		if keep(l) {
			n++
		}
	}
	return n
}

func notComment(l string) bool {
	l = strings.TrimSpace(l)
	return l != "" && !strings.HasPrefix(l, "#")
}

func firewall() Layer {
	l := Layer{ID: "firewall", Facts: map[string]any{}}
	if !csfInstalled() {
		l.State = stMissing
		return l
	}
	c := csfValues()
	running := active("csf")
	testing := c["TESTING"] == "1"
	l.Facts["running"] = running
	l.Facts["testing"] = testing
	l.Facts["deny_count"] = countLines(csfDeny, notComment)
	switch {
	case !running:
		l.State = stOff
	case testing:
		l.State = stWarn
	default:
		l.State = stOn
	}
	return l
}

// lfd.log lines start with a syslog date that has no year
var lfdBlockRe = rx.New(`^(\w{3}\s+\d+ \d\d:\d\d:\d\d) .*Blocked in csf`)

func bruteForce() Layer {
	l := Layer{ID: "brute_force", Facts: map[string]any{}}
	if !csfInstalled() {
		l.State = stMissing
		return l
	}
	c := csfValues()
	l.Facts["ssh_tries"] = atoi(c["LF_SSHD"])
	l.Facts["ftp_tries"] = atoi(c["LF_FTPD"])
	l.Facts["mail_tries"] = atoi(c["LF_SMTPAUTH"])
	total, day := 0, 0
	cut := now().Add(-24 * time.Hour)
	// the whole log can be big on a busy server, the total only covers what fits in the cap
	_, short := reverseLines(lfdLog, lfdLogTailBytes, func(line []byte) bool {
		g := lfdBlockRe.FindSubmatch(line)
		if g == nil {
			return false
		}
		total++
		if t, err := time.ParseInLocation("Jan _2 15:04:05", strings.Join(strings.Fields(string(g[1])), " "), time.Local); err == nil {
			t = t.AddDate(now().Year(), 0, 0)
			if t.After(now()) {
				t = t.AddDate(-1, 0, 0)
			}
			if t.After(cut) {
				day++
			}
		}
		return false
	})
	l.Facts["blocks_total"] = total
	l.Facts["blocks_24h"] = day
	if short {
		l.Facts["blocks_total_capped"] = true
	}
	l.MemoryMB = unitMemMB("lfd")
	if active("lfd") && atoi(c["LF_SSHD"]) > 0 {
		l.State = stOn
	} else {
		l.State = stOff
	}
	return l
}

func blocklists() Layer {
	l := Layer{ID: "blocklists", Facts: map[string]any{}}
	if !csfInstalled() {
		l.State = stMissing
		return l
	}
	on := []string{}
	for _, line := range conf.Lines(csfBlocklists) {
		if notComment(line) && strings.Contains(line, "|") {
			on = append(on, strings.SplitN(strings.TrimSpace(line), "|", 2)[0])
		}
	}
	l.Facts["enabled"] = on
	if len(on) > 0 {
		l.State = stOn
	} else {
		l.State = stOff
	}
	return l
}

var (
	engineOnRe      = rx.New(`(?im)^\s*SecRuleEngine\s+On\b`)
	engineMonitorRe = rx.New(`(?im)^\s*SecRuleEngine\s+DetectionOnly\b`)
)

func waf() Layer {
	l := Layer{ID: "waf", Facts: map[string]any{}}
	files, _ := filepath.Glob(caddyDomains + "/*.conf")
	module := conf.ModuleEnabled("waf")
	image := strings.Contains(conf.Read(conf.RootEnv), `CADDY_IMAGE="openpanel/caddy-coraza"`)
	var off, monitor []string
	for _, f := range files {
		s, name := conf.Read(f), strings.TrimSuffix(filepath.Base(f), ".conf")
		switch {
		case engineOnRe.MatchString(s):
		case engineMonitorRe.MatchString(s):
			// monitor mode logs attacks but lets them through
			monitor = append(monitor, name)
		default:
			off = append(off, name)
		}
	}
	sort.Strings(off)
	sort.Strings(monitor)
	l.Facts["module"] = module
	l.Facts["image"] = image
	l.Facts["domains"] = len(files)
	l.Facts["domains_on"] = len(files) - len(off) - len(monitor)
	l.Facts["domains_off"] = off
	l.Facts["domains_monitor"] = monitor
	blocked, logged, capped := wafBlocks24h()
	l.Facts["blocked_24h"] = blocked
	l.Facts["logged_24h"] = logged
	if capped {
		// busy logs were not read to the end of the day, the real numbers are higher
		l.Facts["blocked_24h_capped"] = true
	}
	l.MemoryMB = containerMemMB("caddy")
	switch {
	case !module || !image:
		l.State = stOff
	case len(files) > 0 && len(off) == len(files):
		l.State = stOff
	case len(off) > 0 || len(monitor) > 0:
		l.State = stPartial
	default:
		l.State = stOn
	}
	return l
}

// audit logs are read from the end and only as far back as 24 hours, with a cap per log and for the whole run
const (
	wafLogTailBytes = 8 * 1024 * 1024
	wafLogBudget    = 256 * 1024 * 1024
	wafLogChunk     = 256 * 1024
	lfdLogTailBytes = 16 * 1024 * 1024
)

var wafUnixRe = rx.New(`"unix_timestamp":\s*(\d+)`)

// audit logs keep every 4xx/5xx, only is_interrupted ones were stopped by the WAF, capped is true when a cap cut the count short
func wafBlocks24h() (blocked, logged int, capped bool) {
	cut := now().Add(-24 * time.Hour).UnixNano()
	budget := int64(wafLogBudget)
	files, _ := filepath.Glob(wafLogDir + "/*.log")
	for _, f := range files {
		if budget <= 0 {
			return blocked, logged, true
		}
		limit := int64(wafLogTailBytes)
		// every domain writes to all.log, so it gets what the per-domain tails used to add up to
		if filepath.Base(f) == waflog.SharedName {
			limit = budget
		}
		if budget < limit {
			limit = budget
		}
		b, l, read, short := wafBlocksIn(f, cut, limit)
		blocked, logged, budget = blocked+b, logged+l, budget-read
		capped = capped || short
	}
	return
}

// reverseLines hands fn the lines of a file from the last one up, until fn says stop or limit bytes were read, short is true when the limit cut it off
func reverseLines(path string, limit int64, fn func(line []byte) (stop bool)) (read int64, short bool) {
	fh, err := os.Open(path)
	if err != nil {
		return
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return
	}
	var carry []byte
	buf := make([]byte, wafLogChunk)
	for pos := st.Size(); pos > 0; {
		if read >= limit {
			return read, true
		}
		n := int64(len(buf))
		if n > pos {
			n = pos
		}
		pos -= n
		if _, err := fh.ReadAt(buf[:n], pos); err != nil && err != io.EOF {
			return
		}
		read += n
		data := append(append([]byte{}, buf[:n]...), carry...)
		// the piece before the first newline is the tail of a line that starts in the next chunk
		first := bytes.IndexByte(data, '\n')
		if pos == 0 {
			first = -1
		} else if first < 0 {
			carry = data
			continue
		}
		carry = append(carry[:0], data[:first+1]...)
		lines := bytes.Split(data[first+1:], []byte{'\n'})
		for i := len(lines) - 1; i >= 0; i-- {
			if len(lines[i]) > 0 && fn(lines[i]) {
				return read, false
			}
		}
	}
	return read, false
}

// wafBlocksIn walks one log backwards, entries are in time order so the first old one ends the read
func wafBlocksIn(path string, cut, limit int64) (blocked, logged int, read int64, short bool) {
	if st, err := os.Stat(path); err != nil || st.ModTime().UnixNano() < cut {
		return
	}
	read, short = reverseLines(path, limit, func(line []byte) bool {
		g := wafUnixRe.FindSubmatch(line)
		if g == nil {
			return false
		}
		ts, err := strconv.ParseInt(string(g[1]), 10, 64)
		if err != nil {
			return false
		}
		if ts < cut {
			return true
		}
		logged++
		// the field is matched as text, decoding every entry is the slow part
		if bytes.Contains(line, []byte(`"is_interrupted":true`)) {
			blocked++
		}
		return false
	})
	return
}

var crsVersionRe = rx.New(`(?m)^## Version ([0-9.]+)`)

func wafRules() Layer {
	l := Layer{ID: "waf_rules", Facts: map[string]any{}}
	st, err := os.Stat(crsDir + "/rules")
	if err != nil {
		l.State = stMissing
		return l
	}
	if g := crsVersionRe.FindStringSubmatch(conf.Read(crsDir + "/CHANGES.md")); g != nil {
		l.Facts["version"] = g[1]
	}
	l.Facts["updated"] = st.ModTime().UTC().Format("2006-01-02")
	age := int(now().Sub(st.ModTime()).Hours() / 24)
	l.Facts["age_days"] = age
	// the monthly cron keeps them under ~31 days, two months means it stopped
	if age > 62 {
		l.State = stWarn
	} else {
		l.State = stOn
	}
	return l
}

func botControl() Layer {
	l := Layer{ID: "bot_control", Facts: map[string]any{}}
	files, _ := filepath.Glob(caddyDomains + "/*.conf")
	block, limit := 0, 0
	for _, f := range files {
		s := conf.Read(f)
		switch {
		case strings.Contains(s, "import botcontrol_block"):
			block++
		case strings.Contains(s, "import botcontrol_ratelimit"):
			limit++
		}
	}
	l.Facts["domains"] = len(files)
	l.Facts["blocked"] = block
	l.Facts["rate_limited"] = limit
	if !conf.IsFile("/etc/openpanel/caddy/botcontrol.conf") {
		l.State = stMissing
	} else {
		l.State = stOn
	}
	return l
}

func realtimeScan() Layer {
	l := Layer{ID: "realtime_scan", Facts: map[string]any{}}
	raw := sh.Opencli("malware-realtime", "status", "--json").Timeout(30 * time.Second).NoErr().Str()
	var s struct {
		Enabled  bool   `json:"enabled"`
		Scanner  string `json:"scanner"`
		License  string `json:"imunify_license"`
		Scanners []struct {
			Name      string `json:"name"`
			Available bool   `json:"available"`
		} `json:"scanners"`
		State *struct {
			Detections  int64 `json:"detections"`
			Quarantined int64 `json:"quarantined"`
			Scanned     int64 `json:"scanned"`
		} `json:"state"`
	}
	if json.Unmarshal([]byte(raw), &s) != nil {
		l.State = stMissing
		return l
	}
	l.Facts["scanner"] = s.Scanner
	available := []string{}
	for _, x := range s.Scanners {
		if x.Available {
			available = append(available, x.Name)
		}
	}
	l.Facts["available"] = available
	if s.State != nil {
		l.Facts["scanned"] = s.State.Scanned
		l.Facts["detections"] = s.State.Detections
		l.Facts["quarantined"] = s.State.Quarantined
	}
	if s.Enabled {
		l.State = stOn
	} else {
		l.State = stOff
	}
	return l
}

type imunifyScanItem struct {
	Path      string `json:"path"`
	Completed int64  `json:"completed"`
	Malicious int    `json:"total_malicious"`
	Total     int    `json:"total"`
	ScanType  string `json:"scan_type"`
}

type imunifyInfo struct {
	scans    []imunifyScanItem
	interval string
	license  string
}

var (
	imunifyOnce sync.Once
	imunifyData imunifyInfo
)

// imunify-antivirus calls crawl when run side by side, so both layers share one sequential read
func imunify() imunifyInfo {
	imunifyOnce.Do(func() {
		var list struct {
			Items []imunifyScanItem `json:"items"`
		}
		json.Unmarshal([]byte(sh.C("imunify-antivirus", "malware", "on-demand", "list", "--json", "--limit", "200").Timeout(30*time.Second).NoErr().Str()), &list)
		var cfg struct {
			Items struct {
				Schedule struct {
					Interval string `json:"interval"`
				} `json:"MALWARE_SCAN_SCHEDULE"`
			} `json:"items"`
		}
		json.Unmarshal([]byte(sh.C("imunify-antivirus", "config", "show", "--json").Timeout(30*time.Second).NoErr().Str()), &cfg)
		var r struct {
			LicenseType string `json:"license_type"`
		}
		json.Unmarshal([]byte(sh.C("imunify-antivirus", "rstatus", "--json").Timeout(30*time.Second).NoErr().Str()), &r)
		imunifyData = imunifyInfo{scans: list.Items, interval: cfg.Items.Schedule.Interval, license: r.LicenseType}
	})
	return imunifyData
}

func imunifyScan() Layer {
	l := Layer{ID: "imunify_scan", Facts: map[string]any{}}
	if !sh.Has("imunify-antivirus") {
		l.State = stMissing
		return l
	}
	l.MemoryMB = unitMemMB("imunify-antivirus")
	info := imunify()
	for _, it := range info.scans {
		// realtime and user scans are single files or folders, background is the scheduled one
		if it.ScanType == "background" && it.Completed > 0 {
			l.Facts["last_scan"] = time.Unix(it.Completed, 0).UTC().Format("2006-01-02")
			l.Facts["last_scan_files"] = it.Total
			l.Facts["last_scan_malicious"] = it.Malicious
			break
		}
	}
	l.Facts["interval"] = info.interval
	switch {
	case info.interval == "" && info.license == "":
		l.State = stUnknown
	case info.interval == "" || info.interval == "none":
		l.State = stOff
	default:
		l.State = stOn
	}
	return l
}

func clamav() Layer {
	l := Layer{ID: "clamav", Facts: map[string]any{}}
	status := strings.TrimSpace(sh.C("podman", "inspect", "-f", "{{.State.Status}}", "clamav").Timeout(quick).NoErr().Str())
	l.Facts["module"] = conf.ModuleEnabled("malware_scan")
	switch {
	case status != "running" && clamavOnDemand():
		l.Facts["container"] = "stopped"
		l.Facts["on_demand"] = true
		l.State = stOn
	case status == "":
		l.State = stMissing
	case status != "running":
		l.Facts["container"] = status
		l.State = stOff
	default:
		l.Facts["container"] = status
		l.Facts["on_demand"] = clamavpkg.OnDemand()
		l.MemoryMB = containerMemMB("clamav")
		l.State = stOn
	}
	return l
}

// clamavOnDemand is true when a scan would start it
func clamavOnDemand() bool { return clamavpkg.OnDemand() && clamavpkg.Available() == nil }

func autoRepair() Layer {
	l := Layer{ID: "auto_repair", Facts: map[string]any{}}
	if !sh.Has("imunify-antivirus") {
		l.State = stMissing
		return l
	}
	lic := imunify().license
	l.Facts["license"] = lic
	// the free edition reports imunifyAV, anything else can clean
	switch {
	case lic == "":
		l.State = stUnknown
	case lic != "imunifyAV":
		l.State = stOn
	default:
		l.State = stOff
	}
	return l
}

func rblServer() Layer {
	l := Layer{ID: "rbl_server", Facts: map[string]any{}}
	if v := conf.Get(notificationsI, "rbl"); v == "no" {
		l.State = stOff
		return l
	}
	files, _ := filepath.Glob(rblDir + "/*.json")
	sort.Strings(files)
	if len(files) == 0 {
		// sentinel hasn't checked yet, so nothing is known
		l.State = stUnknown
		return l
	}
	var r struct {
		Checked   int      `json:"checked"`
		Listed    []string `json:"listed"`
		CheckedAt string   `json:"checked_at"`
	}
	if json.Unmarshal([]byte(conf.Read(files[len(files)-1])), &r) == nil {
		if r.Listed == nil {
			r.Listed = []string{}
		}
		l.Facts["checked"] = r.Checked
		l.Facts["listed"] = r.Listed
		l.Facts["checked_at"] = r.CheckedAt
	}
	if len(r.Listed) > 0 {
		l.State = stWarn
	} else {
		l.State = stOn
	}
	return l
}

func osUpdates() Layer {
	l := Layer{ID: "os_updates", Facts: map[string]any{}}
	var pkgs, kernel []string
	failed := false
	switch {
	case sh.Has("dnf"):
		// cached metadata first, the dnf-makecache timer keeps it fresh and a refresh on every check goes to the network
		out, err := sh.LowPrio("dnf", "-q", "-C", "updateinfo", "list", "--security").Timeout(90 * time.Second).NoErr().Out()
		if err != nil {
			out, err = sh.LowPrio("dnf", "-q", "updateinfo", "list", "--security").Timeout(90 * time.Second).NoErr().Out()
		}
		failed = err != nil
		pkgs, kernel = splitDnfSecurity(out)
		l.Facts["reboot_needed"] = sh.Has("needs-restarting") && sh.C("needs-restarting", "-r").Timeout(quick).Quiet().Code() == 1
	case sh.Has("apt-get"):
		// full-upgrade and not upgrade, a new kernel is a new package and plain upgrade never installs those
		out, err := aptSimulate()
		failed = err != nil
		pkgs, kernel = splitAptSecurity(out)
		if v := aptNewerKernel(out, runningKernel()); v != "" && !failed {
			l.Facts["kernel_available"] = v
		}
		l.Facts["reboot_needed"] = conf.Exists("/var/run/reboot-required")
	default:
		l.State = stMissing
		return l
	}
	if failed {
		// no answer isn't the same as no updates
		l.State = stUnknown
		return l
	}
	l.Facts["security_updates"] = len(pkgs)
	l.Facts["kernel_updates"] = len(kernel)
	if len(pkgs) > 5 {
		pkgs = pkgs[:5]
	}
	l.Facts["packages"] = pkgs
	if len(kernel) > 0 {
		l.Facts["kernel_packages"] = kernel
	}
	if len(pkgs) > 0 {
		l.State = stWarn
	} else {
		l.State = stOn
	}
	return l
}

// what apt-get -s full-upgrade reads, it only answers differently once one of these changes
var aptInputs = []string{
	"/var/lib/dpkg/status",
	"/var/lib/apt/lists",
	"/var/lib/apt/extended_states",
	"/etc/apt",
	"/etc/apt/sources.list",
	"/etc/apt/sources.list.d",
	"/etc/apt/preferences.d",
	"/etc/apt/apt.conf.d",
}

// a var so tests don't run apt
var aptSimRun = func() (string, error) {
	out, err := sh.LowPrio("apt-get", "-s", "full-upgrade").Timeout(90 * time.Second).NoErr().Out()
	codename := conf.Get(osRelease, "VERSION_CODENAME")
	if err != nil || codename == "" {
		return out, err
	}
	// a newer version in -updates hides the security one, so ask for the security repo alone too
	sec, err := sh.LowPrio("apt-get", "-s", "-t", codename+"-security", "full-upgrade").Timeout(60 * time.Second).NoErr().Out()
	if err != nil {
		// fails when the server has no such repo, the first answer still counts
		return out, nil
	}
	return out + "\n" + sec, nil
}

func aptStamp() string {
	var b strings.Builder
	// bump when aptSimRun changes, so output cached by an older opencli isn't used
	b.WriteString("v2\n")
	for _, p := range aptInputs {
		if fi, err := os.Stat(p); err == nil {
			fmt.Fprintf(&b, "%s %d %d\n", p, fi.ModTime().UnixNano(), fi.Size())
		} else {
			fmt.Fprintf(&b, "%s -\n", p)
		}
	}
	return b.String()
}

// aptSimulate is apt-get -s full-upgrade, which spends about 5s of CPU solving dependencies, so its output is kept until the package lists, dpkg status or apt config change
func aptSimulate() (string, error) {
	path := filepath.Join(eolCache, "apt-full-upgrade.txt")
	stamp := aptStamp()
	if cached := conf.Read(path); strings.HasPrefix(cached, stamp+"\n") {
		return strings.TrimPrefix(cached, stamp+"\n"), nil
	}
	out, err := aptSimRun()
	if err != nil {
		return out, err
	}
	os.MkdirAll(eolCache, 0o755)
	os.WriteFile(path, []byte(stamp+"\n"+out), 0o644)
	return out, nil
}

// kernelPkgRe matches kernel packages on Debian, Ubuntu and RHEL-likes, headers and tools are only needed for building so they don't count
var kernelPkgRe = rx.New(`^(linux-image-|linux-modules-|linux-generic|linux-virtual|linux-kvm|linux-aws|linux-azure|linux-gcp|linux-oracle|kernel$|kernel-core$|kernel-modules)`)

// kernelImageRe takes the release off linux-image-6.8.0-163-generic, metapackages have none
var kernelImageRe = rx.New(`^linux-image-(?:unsigned-)?([0-9].*)$`)

// aptNewerKernel is the newest kernel apt offers above the running one, from any repo
func aptNewerKernel(out, running string) string {
	best := running
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "Inst" {
			continue
		}
		if m := kernelImageRe.FindStringSubmatch(f[1]); m != nil && running != "" && verCmp(m[1], best) > 0 {
			best = m[1]
		}
	}
	if best == running {
		return ""
	}
	return best
}

// splitAptSecurity reads apt-get -s output, Inst lines from a -security pocket, kernel packages apart
func splitAptSecurity(out string) (pkgs, kernel []string) {
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "Inst ") || !strings.Contains(line, "-security") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 || seen[f[1]] {
			continue
		}
		seen[f[1]] = true
		if kernelPkgRe.MatchString(f[1]) {
			kernel = append(kernel, f[1])
		} else {
			pkgs = append(pkgs, f[1])
		}
	}
	return pkgs, kernel
}

var dateRe = rx.New(`^[0-9]{4}-[0-9]{2}-[0-9]{2}`)

// rpmNameRe takes the name off kernel-core-6.12.0-55.el10.x86_64
var rpmNameRe = rx.New(`^(.+?)-[0-9][^-]*-[^-]+$`)

// splitDnfSecurity reads dnf updateinfo list --security, one advisory and package per line
func splitDnfSecurity(out string) (pkgs, kernel []string) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !advisoryRe.MatchString(line + " ") {
			continue
		}
		// dnf4 ends with the package, dnf5 adds an issued date after it
		f := strings.Fields(line)
		pkg := f[len(f)-1]
		if dateRe.MatchString(pkg) && len(f) > 2 {
			pkg = f[len(f)-2]
		}
		name := strings.TrimSuffix(strings.TrimSuffix(pkg, ".x86_64"), ".aarch64")
		name = strings.TrimSuffix(name, ".noarch")
		if m := rpmNameRe.FindStringSubmatch(name); m != nil {
			name = m[1]
		}
		if kernelPkgRe.MatchString(name) {
			kernel = append(kernel, pkg)
		} else {
			pkgs = append(pkgs, pkg)
		}
	}
	return pkgs, kernel
}

// advisory ids like ALSA-2025:1234 or FEDORA-2025-1a2b, so dnf5's table header and notices don't count
var advisoryRe = rx.New(`^[A-Z][A-Z0-9]*-[0-9]{4}[-:][0-9A-Za-z]+\s`)

// sshEffective is what sshd really uses, a var so tests can make it fail
var sshEffective = func() map[string]string {
	v := map[string]string{}
	for _, line := range strings.Split(sh.C("sshd", "-T").Timeout(quick).NoErr().Str(), "\n") {
		if k, val, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			if _, seen := v[k]; !seen {
				v[k] = strings.TrimSpace(val)
			}
		}
	}
	return v
}

// sshFromConfig reads sshd_config when sshd -T gives nothing, sshd keeps the first value it meets and reads Include files in place
func sshFromConfig(path string, v map[string]string, depth int) {
	for _, line := range conf.Lines(path) {
		f := strings.Fields(strings.ReplaceAll(line, "=", " "))
		if len(f) < 2 || strings.HasPrefix(f[0], "#") {
			continue
		}
		k := strings.ToLower(f[0])
		switch k {
		case "match":
			// Match blocks only apply to some logins, the global values end here
			return
		case "include":
			if depth >= 3 {
				continue
			}
			for _, pat := range f[1:] {
				if !filepath.IsAbs(pat) {
					pat = filepath.Join(filepath.Dir(sshdConfig), pat)
				}
				inc, _ := filepath.Glob(pat)
				sort.Strings(inc)
				for _, i := range inc {
					sshFromConfig(i, v, depth+1)
				}
			}
		case "port", "permitrootlogin", "passwordauthentication":
			if _, seen := v[k]; !seen {
				v[k] = strings.ToLower(strings.Trim(f[1], `"`))
			}
		}
	}
}

func sshLogin() Layer {
	l := Layer{ID: "ssh", Facts: map[string]any{}}
	v := sshEffective()
	if v["port"] == "" {
		if !conf.IsFile(sshdConfig) {
			l.State = stMissing
			return l
		}
		v = map[string]string{}
		sshFromConfig(sshdConfig, v, 0)
		// OpenSSH defaults for what the file leaves out
		for k, d := range map[string]string{"port": "22", "permitrootlogin": "prohibit-password", "passwordauthentication": "yes"} {
			if v[k] == "" {
				v[k] = d
			}
		}
	}
	root, pass := v["permitrootlogin"], v["passwordauthentication"]
	l.Facts["port"] = atoi(v["port"])
	l.Facts["root_login"] = root
	l.Facts["password_login"] = pass == "yes"
	if root == "yes" && pass == "yes" {
		l.State = stWarn
	} else {
		l.State = stOn
	}
	return l
}
