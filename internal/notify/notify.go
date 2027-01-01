// ##############################################################################
// Script Name: internal/notify/notify.go
// Description: Reading and writing OpenAdmin notifications, one JSON object per line.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 24.09.2026
// Last Modified: 20.11.2026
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
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/ojson"
)

// Log is the notifications file, lines that aren't json (before 2.0.12) are left untouched
const (
	Log = "/var/log/openpanel/admin/notifications.log"
	// unread entries older than this stop deduping, so a long-ignored alert gets reported again
	repeatAfter = 86400 * time.Second
)

// ResellerDir has a notifications file for each reseller, same format as Log
var ResellerDir = "/var/log/openpanel/admin/resellers"

// ResellerLog is the reseller's own notifications
func ResellerLog(name string) string { return ResellerDir + "/" + name + ".log" }

// ResellerLimits remembers which of their limits a reseller was told about, they can delete the notification
func ResellerLimits(name string) string { return ResellerDir + "/" + name + ".limits" }

const stamp = "2006-01-02 15:04:05"

func initLog() {
	os.MkdirAll(filepath.Dir(Log), 0o755)
	if _, err := os.Stat(Log); err != nil {
		os.WriteFile(Log, nil, 0o644)
	}
}

func withLock(fn func()) { lockLog(Log, fn) }

func lockLog(log string, fn func()) {
	f, err := os.OpenFile(log+".lock", os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		defer func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }()
	}
	fn()
}

type line struct {
	raw string
	obj *ojson.Object
}

func read() []line { return readLog(Log) }

func readLog(log string) []line {
	var out []line
	for _, l := range conf.Lines(log) {
		o, err := ojson.ParseObject(l)
		if err != nil {
			o = nil
		}
		out = append(out, line{raw: l, obj: o})
	}
	return out
}

// write keeps the inode and permissions like cat tmp > log
func write(lines []line) { writeLog(Log, lines) }

func writeLog(log string, lines []line) {
	var b strings.Builder
	for _, l := range lines {
		if l.obj != nil {
			b.WriteString(ojson.Compact(l.obj))
		} else {
			b.WriteString(l.raw)
		}
		b.WriteByte('\n')
	}
	conf.WriteInPlace(log, b.String())
}

func since() string { return time.Now().Add(-repeatAfter).Format(stamp) }

func recentUnread(o *ojson.Object, title, since string) bool {
	return o.Str("status") == "unread" && o.Str("title") == title && o.Str("time") >= since
}

func recentInfo(o *ojson.Object, title, since string) bool {
	return o.Str("severity") == "info" && o.Str("title") == title && o.Str("time") >= since
}

// muted is a problem the admin acknowledged that is still going on, OpenAdmin sets muted_until on it
func muted(o *ojson.Object, title, now string) bool {
	return o.Str("status") == "read" && o.Str("muted_until") > now && o.Str("resolved_at") == "" && o.Str("title") == title
}

func percent(det any) float64 {
	d, ok := det.(*ojson.Object)
	if !ok {
		return 0
	}
	v, _ := d.Get("percent")
	n, _ := v.(json.Number)
	f, _ := n.Float64()
	return f
}

// worse is true when the problem grew since it was acknowledged, that has to be reported again
func worse(o *ojson.Object, severity string, det any) bool {
	if severity == "critical" && o.Str("severity") != "critical" {
		return true
	}
	old, _ := o.Get("details")
	return percent(old) > 0 && percent(det) >= percent(old)+5
}

// anyLine parses only the lines that contain needle, a status or severity value has to be in the line for match to be true, so a full read is only needed when this finds something
func anyLine(raw, needle string, match func(*ojson.Object) bool) bool {
	for _, l := range strings.Split(raw, "\n") {
		if !strings.Contains(l, needle) {
			continue
		}
		if o, err := ojson.ParseObject(l); err == nil && match(o) {
			return true
		}
	}
	return false
}

func count(lines []line, match func(*ojson.Object) bool) int {
	n := 0
	for _, l := range lines {
		if l.obj != nil && match(l.obj) {
			n++
		}
	}
	return n
}

func bump(o *ojson.Object) {
	c := 1.0
	if v, ok := o.Get("count"); ok && v != nil {
		if n, ok := v.(json.Number); ok {
			c, _ = n.Float64()
		}
	}
	o.Set("count", json.Number(fmt.Sprint(c+1)))
}

// IsUnread reports a recent unread entry with this title
func IsUnread(title string) bool {
	initLog()
	s := since()
	return anyLine(conf.Read(Log), `"unread"`, func(o *ojson.Object) bool { return recentUnread(o, title, s) })
}

// IsUnreadWith is IsUnread for an entry that also has this text in its line, like one of its details
func IsUnreadWith(title, text string) bool {
	return anyLine(conf.Read(Log), text, func(o *ojson.Object) bool { return o.Str("status") == "unread" && o.Str("title") == title })
}

// Add writes an entry, dedup "yes" bumps a recent unread or acknowledged one with the same title, "info" bumps recent info ones and swaps the message
func Add(dedup, status, severity, category, source, title, message, details string) bool {
	now := time.Now().Format(stamp)
	rnd := make([]byte, 3)
	rand.Read(rnd)
	id := fmt.Sprintf("%d%s", time.Now().Unix(), hex.EncodeToString(rnd))
	var det any
	if details != "" {
		if v, err := ojson.Parse(details); err == nil {
			det = v
		}
	}
	initLog()
	added := false
	s := since()
	withLock(func() {
		// a new entry is only appended, the whole log is parsed and rewritten only when there is one to bump
		raw := conf.Read(Log)
		bumpUnread := dedup == "yes" && anyLine(raw, `"unread"`, func(o *ojson.Object) bool { return recentUnread(o, title, s) })
		bumpInfo := dedup == "info" && anyLine(raw, `"info"`, func(o *ojson.Object) bool { return recentInfo(o, title, s) })
		quiet := func(o *ojson.Object) bool { return muted(o, title, now) && !worse(o, severity, det) }
		bumpMuted := dedup == "yes" && !bumpUnread && anyLine(raw, `"muted_until"`, quiet)
		var lines []line
		if bumpUnread || bumpInfo || bumpMuted {
			lines = read()
		}
		switch {
		case bumpUnread:
			for _, l := range lines {
				if l.obj != nil && recentUnread(l.obj, title, s) {
					bump(l.obj)
					l.obj.Set("last_seen", now)
				}
			}
			write(lines)
		case bumpMuted:
			for _, l := range lines {
				if l.obj != nil && quiet(l.obj) {
					bump(l.obj)
					l.obj.Set("last_seen", now)
				}
			}
			write(lines)
		case bumpInfo:
			for _, l := range lines {
				if l.obj != nil && recentInfo(l.obj, title, s) {
					bump(l.obj)
					l.obj.Set("last_seen", now)
					l.obj.Set("message", message)
				}
			}
			write(lines)
		default:
			o := ojson.New().Set("id", id).Set("time", now).Set("last_seen", now).Set("count", json.Number("1")).
				Set("status", status).Set("severity", severity).Set("category", category).Set("source", source).
				Set("title", title).Set("message", message)
			if det != nil {
				o.Set("details", det)
			}
			f, err := os.OpenFile(Log, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
			if err == nil {
				f.WriteString(ojson.Compact(o) + "\n")
				f.Close()
			}
			added = true
		}
	})
	return added
}

// only the newest ones are listed, count still has them all
const groupMax = 50

// group folds unread entries of the same alert that only differ by IP into one, returns the lines left and the new entry
func group(lines []line, prefix, ip, id, now string, entry func(ips []string, total int) (title, message string)) ([]line, *ojson.Object) {
	list := []any{ojson.New().Set("ip", ip).Set("time", now)}
	seen := map[string]bool{ip: true}
	total := 1
	add := func(addr, at string) {
		if addr != "" && !seen[addr] {
			seen[addr] = true
			list = append(list, ojson.New().Set("ip", addr).Set("time", at))
		}
	}
	var keep []line
	// newest are last in the file
	for i := len(lines) - 1; i >= 0; i-- {
		o := lines[i].obj
		if o == nil || o.Str("status") != "unread" || (o.Str("title") != prefix+"s" && !strings.HasPrefix(o.Str("title"), prefix+": ")) {
			keep = append(keep, lines[i])
			continue
		}
		had := len(seen)
		listed := 1
		if _, addr, ok := strings.Cut(o.Str("title"), prefix+": "); ok {
			add(addr, o.Str("time"))
		} else if d, ok := o.Get("details"); ok {
			if d, ok := d.(*ojson.Object); ok {
				ips, _ := d.Get("ips")
				old, _ := ips.([]any)
				listed = len(old)
				for _, v := range old {
					if v, ok := v.(*ojson.Object); ok {
						add(v.Str("ip"), v.Str("time"))
					}
				}
			}
		}
		total += len(seen) - had
		if n, err := strconv.Atoi(o.Str("count")); err == nil && n > listed && listed > 1 {
			total += n - listed
		}
	}
	slices.Reverse(keep)
	list = list[:min(len(list), groupMax)]
	ips := make([]string, len(list))
	for i, v := range list {
		ips[i] = v.(*ojson.Object).Str("ip")
	}
	title, message := entry(ips, total)
	o := ojson.New().Set("id", id).Set("time", now).Set("last_seen", now).Set("count", json.Number(strconv.Itoa(total))).Set("status", "unread").Set("title", title).Set("message", message)
	if len(list) > 1 {
		o.Set("details", ojson.New().Set("ips", list))
	}
	return keep, o
}

// AddGrouped writes one entry for an alert that differs only by IP, earlier unread ones move into it, prefix is the title up to the IP
func AddGrouped(severity, category, source, prefix, ip string, entry func(ips []string, total int) (title, message string)) {
	rnd := make([]byte, 3)
	rand.Read(rnd)
	id := fmt.Sprintf("%d%s", time.Now().Unix(), hex.EncodeToString(rnd))
	initLog()
	withLock(func() {
		keep, o := group(read(), prefix, ip, id, time.Now().Format(stamp), entry)
		o.Set("severity", severity).Set("category", category).Set("source", source)
		write(append(keep, line{obj: o}))
	})
}

// SSHTitle is the alert for root logins from unknown IPs
const SSHTitle = "Suspicious SSH login detected"

var ipv4Re = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)

// entryIPs are the IPs of an entry with the time each was reported, older entries only have them in the message
func entryIPs(o *ojson.Object) []*ojson.Object {
	var out []*ojson.Object
	if d, _ := o.Get("details"); d != nil {
		if d, ok := d.(*ojson.Object); ok {
			ips, _ := d.Get("ips")
			list, _ := ips.([]any)
			for _, v := range list {
				if v, ok := v.(*ojson.Object); ok {
					out = append(out, v)
				}
			}
		}
	}
	if len(out) == 0 {
		for _, ip := range ipv4Re.FindAllString(o.Str("message"), -1) {
			out = append(out, ojson.New().Set("ip", ip).Set("time", o.Str("time")))
		}
	}
	return out
}

// mergeSSH keeps one unread entry for all unknown SSH IPs, fresh are the ones not reported in the last day
func mergeSSH(lines []line, ips []string, id, now, since string, text func(ips []string) string) (out []line, fresh []string) {
	reported, quiet := map[string]string{}, map[string]*ojson.Object{}
	var olds []*ojson.Object
	var known []*ojson.Object
	for i := len(lines) - 1; i >= 0; i-- {
		o := lines[i].obj
		if o == nil || o.Str("title") != SSHTitle {
			continue
		}
		if o.Str("status") == "unread" {
			olds = append(olds, o)
			for _, v := range entryIPs(o) {
				if reported[v.Str("ip")] == "" {
					known = append(known, v)
				}
				reported[v.Str("ip")] = max(reported[v.Str("ip")], v.Str("time"))
			}
		} else if muted(o, SSHTitle, now) {
			for _, v := range entryIPs(o) {
				quiet[v.Str("ip")] = o
			}
		}
	}
	again := map[*ojson.Object]bool{}
	for _, ip := range ips {
		switch {
		case slices.Contains(fresh, ip):
		case reported[ip] == "" && quiet[ip] != nil:
			again[quiet[ip]] = true
		case reported[ip] < since || reported[ip] == "":
			fresh = append(fresh, ip)
		default:
			again[olds[0]] = true
		}
	}
	if len(fresh) == 0 {
		for o := range again {
			bump(o)
			o.Set("last_seen", now)
		}
		return lines, nil
	}
	var list []any
	var names []string
	for _, ip := range fresh {
		list = append(list, ojson.New().Set("ip", ip).Set("time", now))
		names = append(names, ip)
	}
	for _, v := range known {
		if !slices.Contains(names, v.Str("ip")) {
			list = append(list, v)
			names = append(names, v.Str("ip"))
		}
	}
	list, names = list[:min(len(list), groupMax)], names[:min(len(names), groupMax)]
	total := 1
	for _, l := range lines {
		if l.obj == nil || !slices.Contains(olds, l.obj) {
			out = append(out, l)
			continue
		}
		n, _ := strconv.Atoi(l.obj.Str("count"))
		total += max(n, 1)
	}
	o := ojson.New().Set("id", id).Set("time", now).Set("last_seen", now).Set("count", json.Number(strconv.Itoa(total))).
		Set("status", "unread").Set("severity", "critical").Set("category", "security").Set("source", "sentinel").
		Set("title", SSHTitle).Set("message", text(names)).Set("details", ojson.New().Set("ips", list))
	return append(out, line{obj: o}), fresh
}

// AddSSH logs unknown SSH IPs in one entry, returns the ones the admin has to be told about
func AddSSH(ips []string, text func(ips []string) string) (fresh []string) {
	rnd := make([]byte, 3)
	rand.Read(rnd)
	id := fmt.Sprintf("%d%s", time.Now().Unix(), hex.EncodeToString(rnd))
	initLog()
	withLock(func() {
		var out []line
		out, fresh = mergeSSH(read(), ips, id, time.Now().Format(stamp), since(), text)
		write(out)
	})
	return fresh
}

const trafficPrefix = "High traffic from "

// TrafficText is the title and message for "ip (port ...)" lines
func TrafficText(high []string) (title, message string) {
	ips := map[string]bool{}
	for _, l := range high {
		ips[trafficIP(l)] = true
	}
	if len(ips) == 1 {
		return trafficPrefix + trafficIP(high[0]), strings.Join(high, "\n")
	}
	return trafficPrefix + "multiple IPs", fmt.Sprintf("%d IPs over the limit:\n%s", len(ips), strings.Join(high, "\n"))
}

func trafficIP(l string) string { ip, _, _ := strings.Cut(l, " (port "); return ip }

// trafficLines are the "ip (port ...)" lines of an entry
func trafficLines(o *ojson.Object) []string {
	var out []string
	for _, l := range strings.Split(o.Str("message"), "\n") {
		if strings.Contains(l, " (port ") {
			out = append(out, l)
		}
	}
	return out
}

// mergeTraffic keeps one unread entry for all IPs over the limit, fresh are the lines of IPs not reported in the last day
// info is what each IP did, the page shows it
func mergeTraffic(lines []line, high []string, info map[string]*ojson.Object, id, now, since string) (out []line, fresh []string) {
	reported, quiet, did := map[string]string{}, map[string]*ojson.Object{}, map[string]*ojson.Object{}
	var olds []*ojson.Object
	for _, l := range lines {
		o := l.obj
		if o != nil && strings.HasPrefix(o.Str("title"), trafficPrefix) {
			if o.Str("status") == "unread" {
				var sent *ojson.Object
				if d, _ := o.Get("details"); d != nil {
					if d, ok := d.(*ojson.Object); ok {
						v, _ := d.Get("reported")
						sent, _ = v.(*ojson.Object)
						if v, _ := d.Get("did"); v != nil {
							if old, ok := v.(*ojson.Object); ok {
								for _, ip := range old.Keys() {
									x, _ := old.Get(ip)
									did[ip], _ = x.(*ojson.Object)
								}
							}
						}
					}
				}
				for _, tl := range trafficLines(o) {
					at := o.Str("time")
					if sent != nil && sent.Has(trafficIP(tl)) {
						at = sent.Str(trafficIP(tl))
					}
					reported[trafficIP(tl)] = max(reported[trafficIP(tl)], at)
				}
				olds = append(olds, o)
				continue
			}
			if muted(o, o.Str("title"), now) {
				for _, tl := range trafficLines(o) {
					quiet[trafficIP(tl)] = o
				}
			}
		}
		out = append(out, l)
	}
	var list []string
	seen, bumped := map[string]bool{}, map[*ojson.Object]bool{}
	add := func(l string) {
		if key, _, _ := strings.Cut(l, ": "); !seen[key] {
			seen[key] = true
			list = append(list, l)
		}
	}
	for _, l := range high {
		ip := trafficIP(l)
		if o := quiet[ip]; o != nil && reported[ip] == "" {
			if !bumped[o] {
				bumped[o] = true
				bump(o)
				o.Set("last_seen", now)
			}
			continue
		}
		add(l)
		if reported[ip] < since {
			fresh = append(fresh, l)
		}
	}
	// everything over the limit was acknowledged already
	if len(list) == 0 {
		return lines, nil
	}
	for _, l := range fresh {
		reported[trafficIP(l)] = now
	}
	total := 1
	for i := len(olds) - 1; i >= 0; i-- {
		for _, l := range trafficLines(olds[i]) {
			add(l)
		}
		n, _ := strconv.Atoi(olds[i].Str("count"))
		total += max(n, 1)
	}
	list = list[:min(len(list), groupMax)]
	title, message := TrafficText(list)
	at := now
	if len(fresh) == 0 {
		// nothing new, so it keeps its date
		at = olds[len(olds)-1].Str("time")
		id = olds[len(olds)-1].Str("id")
	}
	sent, seenDoing := ojson.New(), ojson.New()
	for _, l := range list {
		ip := trafficIP(l)
		sent.Set(ip, reported[ip])
		// a calm moment doesn't wipe what it did when it was reported
		if x := info[ip]; x != nil && (did[ip] == nil || x.Str("requests") != "0") {
			did[ip] = x
		}
		if did[ip] != nil && len(seenDoing.Keys()) < 10 {
			seenDoing.Set(ip, did[ip])
		}
	}
	o := ojson.New().Set("id", id).Set("time", at).Set("last_seen", now).Set("count", json.Number(strconv.Itoa(total))).
		Set("status", "unread").Set("severity", "warning").Set("category", "traffic").Set("source", "sentinel").
		Set("title", title).Set("message", message).Set("details", ojson.New().Set("reported", sent).Set("did", seenDoing))
	if len(fresh) > 0 {
		return append(out, line{obj: o}), fresh
	}
	// same place in the list as before
	out = out[:0]
	for _, l := range lines {
		switch {
		case l.obj != nil && l.obj == olds[len(olds)-1]:
			out = append(out, line{obj: o})
		case l.obj == nil || !slices.Contains(olds, l.obj):
			out = append(out, l)
		}
	}
	return out, nil
}

// AddTraffic logs the IPs over the connection limit in one entry, returns the lines the admin has to be told about
func AddTraffic(high []string, info map[string]*ojson.Object) (fresh []string) {
	rnd := make([]byte, 3)
	rand.Read(rnd)
	id := fmt.Sprintf("%d%s", time.Now().Unix(), hex.EncodeToString(rnd))
	initLog()
	withLock(func() {
		var out []line
		out, fresh = mergeTraffic(read(), high, info, id, time.Now().Format(stamp), since())
		write(out)
	})
	return fresh
}

// Merge rewrites the entry whose details.<key> matches, so a later event updates the earlier one, false when nothing matched
func Merge(key, severity, title, message, details string) bool {
	d, err := ojson.ParseObject(details)
	if err != nil {
		return false
	}
	value, ok := d.Get(key)
	if !ok || value == nil || ojson.Text(value) == "" || value == false {
		return false
	}
	want := ojson.Compact(value)
	initLog()
	now := time.Now().Format(stamp)
	merged := false
	match := func(o *ojson.Object) bool {
		dv, _ := o.Get("details")
		dobj, ok := dv.(*ojson.Object)
		if !ok {
			return false
		}
		v, ok := dobj.Get(key)
		return ok && ojson.Compact(v) == want
	}
	withLock(func() {
		lines := read()
		if count(lines, match) == 0 {
			return
		}
		for _, l := range lines {
			if l.obj == nil || !match(l.obj) {
				continue
			}
			l.obj.Set("title", title).Set("message", message).Set("severity", severity).Set("status", "unread").Set("last_seen", now)
			dv, _ := l.obj.Get("details")
			dobj := dv.(*ojson.Object)
			for _, k := range d.Keys() {
				v, _ := d.Get(k)
				dobj.Set(k, v)
			}
		}
		write(lines)
		merged = true
	})
	return merged
}

// Resolve marks unread and muted non-info entries with this title read and resolved, prefix matches dynamic titles, returns the oldest first seen time
func Resolve(title string, prefix bool) (string, bool) {
	now := time.Now().Format(stamp)
	match := func(o *ojson.Object) bool {
		if (o.Str("status") != "unread" && !muted(o, o.Str("title"), now)) || o.Str("severity") == "info" {
			return false
		}
		if prefix {
			return strings.HasPrefix(o.Str("title"), title)
		}
		return o.Str("title") == title
	}
	initLog()
	// most runs have nothing to resolve, don't parse the whole log for that
	raw := conf.Read(Log)
	if !anyLine(raw, `"unread"`, match) && !anyLine(raw, `"muted_until"`, match) {
		return "", false
	}
	first := ""
	withLock(func() {
		lines := read()
		if count(lines, match) == 0 {
			return
		}
		for _, l := range lines {
			if l.obj != nil && match(l.obj) {
				if t := l.obj.Str("time"); first == "" || t < first {
					first = t
				}
				l.obj.Set("status", "read").Set("resolved_at", now)
			}
		}
		write(lines)
	})
	return first, first != ""
}

// DeleteTitle drops every entry with this title
func DeleteTitle(title string) {
	initLog()
	withLock(func() {
		var keep []line
		for _, l := range read() {
			if l.obj != nil && l.obj.Str("title") == title {
				continue
			}
			keep = append(keep, l)
		}
		write(keep)
	})
}

// AddReseller writes to a reseller's own notifications, one with the same title since then that same accepts is only bumped
func AddReseller(name, category, severity, title, message, account string, since time.Time, same func(old string) bool) bool {
	log := ResellerLog(name)
	if _, err := os.Stat(log); err != nil {
		os.WriteFile(log, nil, 0o640)
	}
	now, from := time.Now().Format(stamp), since.Format(stamp)
	rnd := make([]byte, 3)
	rand.Read(rnd)
	added := true
	lockLog(log, func() {
		lines := readLog(log)
		for _, l := range lines {
			if o := l.obj; o != nil && o.Str("title") == title && o.Str("time") >= from && o.Str("resolved_at") == "" && same(o.Str("message")) {
				bump(o)
				o.Set("last_seen", now)
				added = false
			}
		}
		if added {
			o := ojson.New().Set("id", fmt.Sprintf("%d%s", time.Now().Unix(), hex.EncodeToString(rnd))).Set("time", now).Set("last_seen", now).
				Set("count", json.Number("1")).Set("status", "unread").Set("severity", severity).Set("category", category).Set("source", "reseller").
				Set("title", title).Set("message", message)
			if account != "" {
				o.Set("details", ojson.New().Set("account", account))
			}
			lines = append(lines, line{obj: o})
		}
		writeLog(log, lines[max(0, len(lines)-resellerMax):])
	})
	return added
}

// older notifications of a reseller are dropped
const resellerMax = 1000

// ResolveReseller marks a reseller's notifications with this title resolved, so the problem is news again when it comes back
func ResolveReseller(name, title string) {
	log := ResellerLog(name)
	if !strings.Contains(conf.Read(log), title) {
		return
	}
	lockLog(log, func() {
		lines, changed := readLog(log), false
		for _, l := range lines {
			if l.obj != nil && l.obj.Str("title") == title && l.obj.Str("resolved_at") == "" {
				l.obj.Set("status", "read").Set("resolved_at", time.Now().Format(stamp))
				changed = true
			}
		}
		if changed {
			writeLog(log, lines)
		}
	})
}
