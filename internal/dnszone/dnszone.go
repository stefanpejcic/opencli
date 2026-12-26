// Package dnszone edits the records opencli keeps for subdomains in the zone of their parent domain.
package dnszone

import (
	"net"
	"strconv"
	"strings"
	"time"

	"opencli/internal/rx"
)

var serialRe = rx.New(`(\d{10})(\s*;\s*Serial number)`)

// BumpSerial raises the "; Serial number" of a zone to today's date with counter 01, or by one when it is already that high, so it never goes back
func BumpSerial(zone string, now time.Time) string {
	done := false
	return serialRe.ReplaceAllStringFunc(zone, func(m string) string {
		if done {
			return m
		}
		done = true
		sub := serialRe.FindStringSubmatch(m)
		cur, _ := strconv.ParseInt(sub[1], 10, 64)
		next, _ := strconv.ParseInt(now.Format("20060102")+"01", 10, 64)
		if cur >= next {
			next = cur + 1
		}
		return strconv.FormatInt(next, 10) + sub[2]
	})
}

type record struct {
	line  int
	owner string // as written, empty when the line takes the one before it
	name  string // full name, lowercase, no dot at the end
	typ   string
	data  string
}

// stripComment cuts a ; comment, not one inside quotes
func stripComment(l string) string {
	quoted := false
	for i := 0; i < len(l); i++ {
		switch l[i] {
		case '\\':
			i++
		case '"':
			quoted = !quoted
		case ';':
			if !quoted {
				return l[:i]
			}
		}
	}
	return l
}

// parens is how many ( stay open after a line, quoted ones don't count
func parens(l string) int {
	n, quoted := 0, false
	for i := 0; i < len(l); i++ {
		switch l[i] {
		case '\\':
			i++
		case '"':
			quoted = !quoted
		case '(':
			if !quoted {
				n++
			}
		case ')':
			if !quoted {
				n--
			}
		}
	}
	return n
}

var ttlRe = rx.New(`^(?i)(\d+[smhdw]?)+$`)

func fullName(owner, origin string) string {
	owner = strings.ToLower(owner)
	switch {
	case owner == "@":
		return origin
	case strings.HasSuffix(owner, "."):
		return strings.TrimSuffix(owner, ".")
	case origin == "":
		return owner
	}
	return owner + "." + origin
}

func parse(lines []string, apex string) []record {
	origin := strings.ToLower(strings.TrimSuffix(apex, "."))
	last := ""
	depth := 0
	var out []record
	for i, raw := range lines {
		l := stripComment(raw)
		inside := depth > 0
		depth += parens(l)
		f := strings.Fields(l)
		if inside || len(f) == 0 {
			continue
		}
		if strings.HasPrefix(f[0], "$") {
			if strings.EqualFold(f[0], "$ORIGIN") && len(f) > 1 {
				origin = fullName(f[1], origin)
			}
			continue
		}
		r := record{line: i}
		if l[0] != ' ' && l[0] != '\t' {
			r.owner = f[0]
			last = fullName(f[0], origin)
			f = f[1:]
		}
		r.name = last
		for len(f) > 0 && (ttlRe.MatchString(f[0]) || strings.EqualFold(f[0], "IN")) {
			f = f[1:]
		}
		if len(f) == 0 {
			continue
		}
		r.typ, r.data = strings.ToUpper(f[0]), strings.Join(f[1:], " ")
		out = append(out, r)
	}
	return out
}

func isSPF(r record) bool {
	return r.typ == "TXT" && strings.HasPrefix(strings.ToLower(strings.TrimLeft(r.data, `"' `)), "v=spf1")
}

// AddHost gives name its address and SPF record in the zone of apex. What the name already has stays as it is: next to a CNAME BIND would refuse the whole zone.
func AddHost(zone, apex, name, ip string) string {
	addr := net.ParseIP(ip)
	if addr == nil {
		return zone
	}
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	hasAddr, hasSPF := false, false
	for _, r := range parse(strings.Split(zone, "\n"), apex) {
		if r.name != name {
			continue
		}
		switch {
		case r.typ == "CNAME" || r.typ == "NS":
			return zone
		case r.typ == "A" || r.typ == "AAAA":
			hasAddr = true
		case isSPF(r):
			hasSPF = true
		}
	}
	typ, mech := "A", "ip4"
	if addr.To4() == nil {
		typ, mech = "AAAA", "ip6"
	}
	add := ""
	if !hasAddr {
		add += name + ".    14400     IN      " + typ + "       " + ip + "\n"
	}
	if !hasSPF {
		add += name + `.    14400     IN      TXT     "v=spf1 ` + mech + ":" + ip + ` +a +mx ~all"` + "\n"
	}
	if add != "" && zone != "" && !strings.HasSuffix(zone, "\n") {
		add = "\n" + add
	}
	return zone + add
}

// RemoveHost drops the records whose owner is written as name, with or without the dot at the end, false when there are none
func RemoveHost(zone, name string) (string, bool) {
	var keep []string
	found := false
	for _, l := range strings.Split(zone, "\n") {
		if f := strings.Fields(l); len(f) > 0 && strings.HasPrefix(l, f[0]) && strings.EqualFold(strings.TrimSuffix(f[0], "."), name) {
			found = true
			continue
		}
		keep = append(keep, l)
	}
	return strings.Join(keep, "\n"), found
}

// Repair moves the records opencli before 2.0.40 wrote for sub.example.com as sub.example.com.example.com to the right name, and returns the names it moved
func Repair(zone, apex string) (string, []string) {
	apex = strings.ToLower(strings.TrimSuffix(apex, "."))
	lines := strings.Split(zone, "\n")
	drop := map[int]bool{}
	ips := map[string]string{}
	var names []string
	recs := parse(lines, apex)
	for i, r := range recs {
		owner := strings.ToLower(r.owner)
		if !strings.HasSuffix(owner, "."+apex) || r.name != owner+"."+apex {
			continue
		}
		if r.typ != "A" && r.typ != "AAAA" && !isSPF(r) {
			continue
		}
		// a line below without an owner would take the one above
		if i+1 < len(recs) && recs[i+1].owner == "" {
			continue
		}
		drop[r.line] = true
		if _, ok := ips[owner]; !ok {
			names = append(names, owner)
			ips[owner] = ""
		}
		if ip := strings.Fields(r.data); ips[owner] == "" && !isSPF(r) && len(ip) > 0 {
			ips[owner] = ip[0]
		}
	}
	if len(names) == 0 {
		return zone, nil
	}
	var keep []string
	for i, l := range lines {
		if !drop[i] {
			keep = append(keep, l)
		}
	}
	out := strings.Join(keep, "\n")
	for _, n := range names {
		out = AddHost(out, apex, n, ips[n])
	}
	return out, names
}

var ttlRecordRe = rx.New(`^(\S*)(\s+)(\d+[smhdwSMHDW]?\s+)?((?i:IN)\s+)?(\d+[smhdwSMHDW]?\s+)?((?i:AAAA|A|MX)\s.*)$`)

// LowerTTL shortens how long others keep the addresses of a zone, records that are shorter already stay as they are
func LowerTTL(zone string, seconds int) string {
	lines := strings.Split(zone, "\n")
	open := 0
	for i, l := range lines {
		plain := stripComment(l)
		inside := open > 0
		open += parens(plain)
		m := ttlRecordRe.FindStringSubmatch(l)
		if inside || m == nil || strings.HasPrefix(l, ";") || strings.HasPrefix(l, "$") {
			continue
		}
		if old := strings.TrimSpace(m[3] + m[5]); old != "" && ttlSeconds(old) <= seconds {
			continue
		}
		lines[i] = m[1] + m[2] + strconv.Itoa(seconds) + "\t" + m[4] + m[6]
	}
	return strings.Join(lines, "\n")
}

func ttlSeconds(s string) int {
	unit := map[byte]int{'s': 1, 'm': 60, 'h': 3600, 'd': 86400, 'w': 604800}[s[len(s)-1]|0x20]
	if unit == 0 {
		n, _ := strconv.Atoi(s)
		return n
	}
	n, _ := strconv.Atoi(s[:len(s)-1])
	return n * unit
}

// SetNS replaces the nameservers of the apex, those of delegated subdomains stay
func SetNS(zone, apex string, nameservers []string) string {
	lines := strings.Split(strings.TrimSuffix(zone, "\n"), "\n")
	apex = strings.ToLower(strings.TrimSuffix(apex, "."))
	drop := map[int]bool{}
	first := -1
	for _, r := range parse(lines, apex) {
		if r.typ == "NS" && r.name == apex {
			drop[r.line] = true
			if first < 0 {
				first = r.line
			}
		}
	}
	var ns []string
	for _, n := range nameservers {
		ns = append(ns, apex+". IN NS "+strings.TrimSuffix(n, ".")+".")
	}
	var out []string
	for i, l := range lines {
		if i == first {
			out = append(out, ns...)
		}
		if !drop[i] {
			out = append(out, l)
		}
	}
	if first < 0 {
		out = append(out, ns...)
	}
	return strings.Join(out, "\n") + "\n"
}
