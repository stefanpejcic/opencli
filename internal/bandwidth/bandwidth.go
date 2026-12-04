// ##############################################################################
// Script Name: internal/bandwidth/bandwidth.go
// Description: Port speed limit (plan bandwidth, Mbit/s) and traffic counter for an account.
// Author: Stefan Pejcic
// Created: 04.12.2026
// Last Modified: 04.12.2026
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

// Package bandwidth enforces the plan's port speed and counts an account's traffic.
//
// Under rootless podman all of an account's traffic leaves through rootlessport (sites over lo) or pasta (the NIC), both running as its uid, so nft marks packets by socket uid and a fw filter on those devices sends them to a per-account ifb shaped with HTB.
package bandwidth

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"opencli/internal/sh"
)

const (
	table    = "openpanel_bandwidth"
	markBase = 0x0f000000
	markMask = 0xff000000
	// filter priority on the clsact egress hook, high enough to stay out of other tools' way
	pref = "4900"
	lock = "/run/lock/openpanel-bandwidth.lock"
)

// Mark is the packet mark for the account's uid
func Mark(uid int) uint32 { return markBase | uint32(uid)&^markMask }

func markHex(uid int) string { return fmt.Sprintf("0x%x", Mark(uid)) }

// Dev is the account's ifb device, under the 15 char limit for any uid
func Dev(uid int) string { return "opbw" + strconv.Itoa(uid) }

// Supported is false when tc or nft is missing on the host
func Supported() bool { return sh.Has("tc") && sh.Has("nft") }

var ruleset = fmt.Sprintf(`table inet %s {
	map users { type uid : mark; }
	chain output {
		type filter hook output priority mangle; policy accept;
		ct mark & 0x%x == 0x%x meta mark set ct mark return
		meta mark set meta skuid map @users ct mark set meta mark
	}
}
`, table, markMask, markBase)

// Apply limits the account to mbit Mbit/s, 0 means no limit but its traffic is still counted
func Apply(uid, mbit int) error {
	if !Supported() {
		return fmt.Errorf("tc or nft is not installed")
	}
	unlock := lockFile()
	defer unlock()

	// nft -f on an existing table would add the rules a second time
	if !sh.C("nft", "list", "table", "inet", table).Quiet().OK() {
		if out, err := sh.C("nft", "-f", "-").Stdin(ruleset).Combined(); err != nil {
			return fmt.Errorf("nft table: %s", strings.TrimSpace(out))
		}
	}
	if out, err := sh.C("nft", "add", "element", "inet", table, "users", fmt.Sprintf("{ %d : %s }", uid, markHex(uid))).Combined(); err != nil {
		return fmt.Errorf("nft element: %s", strings.TrimSpace(out))
	}

	dev := Dev(uid)
	action := []string{"action", "pass"}
	if mbit > 0 {
		if err := shaper(dev, mbit); err != nil {
			return err
		}
		action = []string{"action", "mirred", "egress", "redirect", "dev", dev}
	}
	for _, d := range Devices() {
		sh.C("tc", "qdisc", "add", "dev", d, "clsact").Quiet().Run()
		args := append([]string{"filter", "replace", "dev", d, "egress", "protocol", "all", "pref", pref, "handle", markHex(uid), "fw"}, action...)
		if out, err := sh.C("tc", args...).Combined(); err != nil {
			return fmt.Errorf("tc filter on %s: %s", d, strings.TrimSpace(out))
		}
	}
	// only after the filters stopped pointing at it
	if mbit <= 0 {
		sh.C("ip", "link", "del", dev).Quiet().Run()
	}
	return nil
}

// shaper sets up the ifb with one HTB class at the rate, an existing one keeps its class and counters
func shaper(dev string, mbit int) error {
	sh.C("ip", "link", "add", dev, "type", "ifb").Quiet().Run()
	rate := strconv.Itoa(mbit) + "mbit"
	// lo hands over 64K GSO packets, a burst smaller than that makes HTB undershoot the rate
	burst := strconv.Itoa(max(mbit*125000/100, 70000))
	// htb can't be changed in place, so the qdiscs are only added when missing and a new rate goes through class replace
	qdiscs := sh.C("tc", "qdisc", "show", "dev", dev).NoErr().Str()
	steps := [][]string{{"ip", "link", "set", dev, "up"}}
	if !strings.Contains(qdiscs, "qdisc htb 1: root") {
		steps = append(steps, []string{"tc", "qdisc", "replace", "dev", dev, "root", "handle", "1:", "htb", "default", "10"})
	}
	steps = append(steps, []string{"tc", "class", "replace", "dev", dev, "parent", "1:", "classid", "1:10", "htb", "rate", rate, "ceil", rate, "burst", burst, "cburst", burst, "quantum", "65536"})
	if !strings.Contains(qdiscs, "qdisc sfq 10: parent 1:10") {
		steps = append(steps, []string{"tc", "qdisc", "replace", "dev", dev, "parent", "1:10", "handle", "10:", "sfq", "perturb", "10"})
	}
	for _, s := range steps {
		if out, err := sh.C(s[0], s[1:]...).Combined(); err != nil {
			return fmt.Errorf("%s: %s", strings.Join(s, " "), strings.TrimSpace(out))
		}
	}
	return nil
}

// Remove drops the account's mark, filters and ifb, for a deleted account whose uid may be reused
func Remove(uid int) {
	if !Supported() {
		return
	}
	unlock := lockFile()
	defer unlock()
	sh.C("nft", "delete", "element", "inet", table, "users", fmt.Sprintf("{ %d }", uid)).Quiet().Run()
	for _, d := range Devices() {
		sh.C("tc", "filter", "del", "dev", d, "egress", "protocol", "all", "pref", pref, "handle", markHex(uid), "fw").Quiet().Run()
	}
	sh.C("ip", "link", "del", Dev(uid)).Quiet().Run()
}

// Missing is true when a reboot, a firewall flush or a new default route left the account without its mark or filters
func Missing(uid int) bool {
	if !sh.C("nft", "get", "element", "inet", table, "users", fmt.Sprintf("{ %d }", uid)).Quiet().OK() {
		return true
	}
	for _, d := range Devices() {
		if _, ok := filterSent(sh.C("tc", "-s", "filter", "show", "dev", d, "egress", "pref", pref).NoErr().Str(), Mark(uid)); !ok {
			return true
		}
	}
	return false
}

// Sent is the bytes the account's filters passed on, both directions, since they were set up
func Sent(uid int) uint64 {
	var total uint64
	for _, d := range Devices() {
		n, _ := filterSent(sh.C("tc", "-s", "filter", "show", "dev", d, "egress", "pref", pref).NoErr().Str(), Mark(uid))
		total += n
	}
	return total
}

var sentRe = regexp.MustCompile(`Sent (\d+) bytes`)

// filterSent finds the fw filter with the mark in `tc -s filter show` output and returns its action's byte count
func filterSent(out string, mark uint32) (uint64, bool) {
	want := fmt.Sprintf("handle 0x%x", mark)
	found := false
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "filter ") {
			found = strings.HasSuffix(strings.TrimSpace(l), want) || strings.Contains(l, want+" ")
			continue
		}
		if found {
			if m := sentRe.FindStringSubmatch(l); m != nil {
				n, _ := strconv.ParseUint(m[1], 10, 64)
				return n, true
			}
		}
	}
	return 0, found
}

// Devices is lo plus every device a default route goes out of
func Devices() []string {
	out := sh.C("ip", "-o", "route", "show", "default").NoErr().Str() + "\n" + sh.C("ip", "-o", "-6", "route", "show", "default").NoErr().Str()
	return routeDevices(out)
}

func routeDevices(routes string) []string {
	devs := []string{"lo"}
	seen := map[string]bool{"lo": true}
	for _, l := range strings.Split(routes, "\n") {
		f := strings.Fields(l)
		for i := 0; i+1 < len(f); i++ {
			if f[i] == "dev" && !seen[f[i+1]] {
				seen[f[i+1]] = true
				devs = append(devs, f[i+1])
			}
		}
	}
	return devs
}

// lockFile keeps parallel collect_stats jobs from creating the table twice
func lockFile() func() {
	os.MkdirAll("/run/lock", 0o755)
	f, err := os.OpenFile(lock, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return func() {}
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	return func() { f.Close() }
}
