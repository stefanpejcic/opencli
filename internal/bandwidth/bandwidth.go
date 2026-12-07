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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/db"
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

// MinUID is the lowest uid an account can have, anything below is root or a system user
const MinUID = 1000

// Account is false for root and system users, a home folder owned by root must never get the plan's limit
func Account(uid int) bool { return uid >= MinUID }

// Supported is false when tc or nft is missing on the host
func Supported() bool { return sh.Has("tc") && sh.Has("nft") }

var ruleset = fmt.Sprintf(`table inet %s {
	map users { type uid : mark; flags interval; }
	chain output {
		type filter hook output priority mangle; policy accept;
		ct mark & 0x%x == 0x%x meta mark set ct mark return
		meta mark set meta skuid map @users ct mark set meta mark
	}
}
`, table, markMask, markBase)

// Apply limits the account to mbit Mbit/s, 0 means no limit but its traffic is still counted
func Apply(uid, mbit int) error {
	if !Account(uid) {
		return AccountError{fmt.Errorf("uid %d is not an account, refusing to limit a system user", uid)}
	}
	err := apply(uid, mbit)
	if err == nil {
		os.Remove(brokenFile)
	}
	return err
}

// AccountError is a failure that only affects one account, the others can still be limited
type AccountError struct{ Err error }

func (e AccountError) Error() string { return e.Err.Error() }
func (e AccountError) Unwrap() error { return e.Err }

// HostError is true when the host can't shape traffic at all, so trying other accounts is pointless
func HostError(err error) bool {
	var ae AccountError
	return err != nil && !errors.As(err, &ae)
}

// brokenFile holds why the host can't shape traffic, in /run so a reboot gives it another try
var brokenFile = "/run/openpanel/bandwidth/failed"

// Broken is the reason the last automatic repair failed, empty when nothing is known to be wrong
func Broken() string {
	data, _ := os.ReadFile(brokenFile)
	return strings.TrimSpace(string(data))
}

// SetBroken stops collect_stats from trying again every hour, the next Apply that works clears it
func SetBroken(reason string) {
	os.MkdirAll(filepath.Dir(brokenFile), 0o700)
	os.WriteFile(brokenFile, []byte(reason), 0o600)
}

func apply(uid, mbit int) error {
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
	if err := syncElems(uid, uidSpans(uid)); err != nil {
		return AccountError{err}
	}

	dev := Dev(uid)
	action, target := []string{"action", "pass"}, "pass"
	if mbit > 0 {
		if err := shaper(dev, mbit); err != nil {
			return err
		}
		action, target = []string{"action", "mirred", "egress", "redirect", "dev", dev}, dev
	}
	for _, d := range Devices() {
		// replacing a filter zeroes its byte count, so one that already does the right thing stays
		if filterTarget(sh.C("tc", "filter", "show", "dev", d, "egress", "pref", pref).NoErr().Str(), Mark(uid)) == target {
			continue
		}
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

// Plans is every account's port speed in Mbit/s by context, 0 is unlimited
func Plans() map[string]int {
	plans := map[string]int{}
	for _, r := range db.Rows("SELECT u.server, u.username, p.bandwidth FROM users u JOIN plans p ON p.id = u.plan_id") {
		if len(r) < 3 {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(r[2]))
		if err != nil {
			continue
		}
		// the context is what collect_stats is called with, the username only matters for rows without one
		if _, ok := plans[r[1]]; !ok {
			plans[r[1]] = n
		}
		if r[0] != "" && r[0] != "NULL" {
			plans[r[0]] = n
		}
	}
	return plans
}

// RestoreAll sets every account's port speed again, for boot when the filters are gone, accounts that fail on their own are skipped and a host failure stops it
func RestoreAll(plans map[string]int) (int, []string, error) {
	done := map[int]bool{}
	var failed []string
	for name, mbit := range plans {
		st, err := os.Stat("/home/" + name)
		if err != nil {
			continue
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || !Account(int(sys.Uid)) || done[int(sys.Uid)] {
			continue
		}
		done[int(sys.Uid)] = true
		if err := Apply(int(sys.Uid), mbit); err != nil {
			if HostError(err) {
				SetBroken(err.Error())
				return len(done) - 1 - len(failed), failed, err
			}
			failed = append(failed, name+": "+err.Error())
		}
	}
	return len(done) - len(failed), failed, nil
}

// shaper sets up the ifb with one HTB class at the rate, an existing one keeps its class and counters
func shaper(dev string, mbit int) error {
	if out, err := sh.C("ip", "link", "add", dev, "type", "ifb").Combined(); err != nil && !sh.C("ip", "link", "show", dev).Quiet().OK() {
		return fmt.Errorf("ifb device %s: %s (is the ifb kernel module available?)", dev, strings.TrimSpace(out))
	}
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
	if !Account(uid) || !Supported() {
		return
	}
	unlock := lockFile()
	defer unlock()
	// userdel already took the subuid line away, so go by what the map holds for this mark
	syncElems(uid, nil)
	for _, d := range Devices() {
		sh.C("tc", "filter", "del", "dev", d, "egress", "protocol", "all", "pref", pref, "handle", markHex(uid), "fw").Quiet().Run()
	}
	sh.C("ip", "link", "del", Dev(uid)).Quiet().Run()
}

// span is a uid range in the nft map, a single uid has lo == hi
type span struct{ lo, hi uint32 }

func (sp span) String() string {
	if sp.lo == sp.hi {
		return strconv.FormatUint(uint64(sp.lo), 10)
	}
	return fmt.Sprintf("%d-%d", sp.lo, sp.hi)
}

type elem struct {
	span
	mark uint32
}

// uidSpans is the account's uid plus its subuid ranges, a host network container running as a non-root user sends with one of those
func uidSpans(uid int) []span {
	name := ""
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
		name = u.Username
	}
	return append([]span{{uint32(uid), uint32(uid)}}, subuidSpans(string(readFile("/etc/subuid")), name, uid)...)
}

func readFile(p string) []byte { b, _ := os.ReadFile(p); return b }

// subuidSpans picks the owner's lines out of /etc/subuid, the owner is written as a name or a uid
func subuidSpans(subuid, name string, uid int) []span {
	var out []span
	for _, l := range strings.Split(subuid, "\n") {
		f := strings.Split(strings.TrimSpace(l), ":")
		if len(f) != 3 || (f[0] != name && f[0] != strconv.Itoa(uid)) || f[0] == "" {
			continue
		}
		start, err1 := strconv.ParseUint(f[1], 10, 32)
		count, err2 := strconv.ParseUint(f[2], 10, 32)
		if err1 != nil || err2 != nil || count == 0 || start+count-1 > 0xffffffff {
			continue
		}
		out = append(out, span{uint32(start), uint32(start + count - 1)})
	}
	return out
}

// syncElems makes the map hold exactly want for the account's mark, an empty want removes the account
func syncElems(uid int, want []span) error {
	have := map[span]bool{}
	for _, e := range parseElems(sh.C("nft", "-j", "list", "map", "inet", table, "users").NoErr().Str()) {
		if e.mark == Mark(uid) {
			have[e.span] = true
		}
	}
	var add []span
	for _, sp := range want {
		if have[sp] {
			delete(have, sp)
		} else {
			add = append(add, sp)
		}
	}
	// stale spans go first, the map takes no overlapping intervals so an old one would block a changed range
	for sp := range have {
		sh.C("nft", "delete", "element", "inet", table, "users", fmt.Sprintf("{ %s }", sp)).Quiet().Run()
	}
	for _, sp := range add {
		if out, err := sh.C("nft", "add", "element", "inet", table, "users", fmt.Sprintf("{ %s : %s }", sp, markHex(uid))).Combined(); err != nil {
			return fmt.Errorf("nft element %s: %s", sp, strings.TrimSpace(out))
		}
	}
	return nil
}

// parseElems reads the map's elements from `nft -j list map`, a key is a number or {"range":[lo,hi]}
func parseElems(out string) []elem {
	var doc struct {
		Nftables []struct {
			Map *struct {
				Elem [][2]json.RawMessage `json:"elem"`
			} `json:"map"`
		} `json:"nftables"`
	}
	if json.Unmarshal([]byte(out), &doc) != nil {
		return nil
	}
	var res []elem
	for _, o := range doc.Nftables {
		if o.Map == nil {
			continue
		}
		for _, kv := range o.Map.Elem {
			var e elem
			var rng struct {
				Range [2]uint32 `json:"range"`
			}
			if json.Unmarshal(kv[0], &e.lo) == nil {
				e.hi = e.lo
			} else if json.Unmarshal(kv[0], &rng) == nil {
				e.lo, e.hi = rng.Range[0], rng.Range[1]
			} else {
				continue
			}
			if json.Unmarshal(kv[1], &e.mark) == nil {
				res = append(res, e)
			}
		}
	}
	return res
}

// Snapshot is one reading of the map and every device's filters, so a run over all accounts asks nft and tc once
type Snapshot struct {
	At      time.Time
	elems   []elem
	filters map[string]string
}

// Read takes the snapshot
func Read() *Snapshot {
	s := &Snapshot{At: time.Now(), filters: map[string]string{}}
	s.elems = parseElems(sh.C("nft", "-j", "list", "map", "inet", table, "users").NoErr().Str())
	for _, d := range Devices() {
		s.filters[d] = sh.C("tc", "-s", "filter", "show", "dev", d, "egress", "pref", pref).NoErr().Str()
	}
	return s
}

// Missing is true when a reboot, a firewall flush, a new default route or a new subuid range left the account without its marks or filters
func (s *Snapshot) Missing(uid int) bool { return s.missing(uid, uidSpans(uid)) }

func (s *Snapshot) missing(uid int, want []span) bool {
	have := map[span]bool{}
	for _, e := range s.elems {
		if e.mark == Mark(uid) {
			have[e.span] = true
		}
	}
	for _, sp := range want {
		if !have[sp] {
			return true
		}
	}
	for _, out := range s.filters {
		if _, ok := filterSent(out, Mark(uid)); !ok {
			return true
		}
	}
	return false
}

// Sent is the bytes the account's filters passed on, both directions, since they were set up
func (s *Snapshot) Sent(uid int) uint64 {
	var total uint64
	for _, out := range s.filters {
		n, _ := filterSent(out, Mark(uid))
		total += n
	}
	return total
}

var redirectRe = regexp.MustCompile(`Redirect to device (\S+?)\)`)

// filterTarget is what the mark's filter does in `tc filter show` output: the ifb it redirects to, "pass", or "" when there is none
func filterTarget(out string, mark uint32) string {
	want := fmt.Sprintf("handle 0x%x", mark)
	found := false
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "filter ") {
			found = strings.HasSuffix(strings.TrimSpace(l), want)
			continue
		}
		if !found || !strings.Contains(l, "action order 1:") {
			continue
		}
		if m := redirectRe.FindStringSubmatch(l); m != nil {
			return m[1]
		}
		if strings.Contains(l, "gact action pass") {
			return "pass"
		}
		return ""
	}
	return ""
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
