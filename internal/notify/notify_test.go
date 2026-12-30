package notify

import (
	"fmt"
	"strings"
	"testing"

	"opencli/internal/ojson"
)

const sampleLog = `not json from before 2.0.12
{"id":"1","time":"2026-12-16 10:00:00","status":"read","severity":"critical","title":"Caddy not active — websites down!"}
{"id":"2","time":"2026-12-16 11:00:00","status":"unread","severity":"warning","title":"High CPU usage"}
{"id":"3","time":"2026-12-16 11:30:00","status":"unread","severity":"info","title":"caddy service restarted"}
{"id":"4","time":"2026-12-16 12:00:00","status":"read","severity":"info","title":"Backup finished"}
`

// what read() plus count() gave before, the prefilter has to agree with it
func fullMatch(raw string, match func(*ojson.Object) bool) bool {
	for _, l := range strings.Split(raw, "\n") {
		if o, err := ojson.ParseObject(l); err == nil && match(o) {
			return true
		}
	}
	return false
}

func TestAnyLineAgreesWithFullParse(t *testing.T) {
	titles := []string{"High CPU usage", "Caddy not active — websites down!", "caddy service restarted", "Backup finished", "Nothing like this"}
	for _, title := range titles {
		unread := func(o *ojson.Object) bool { return o.Str("status") == "unread" && o.Str("title") == title }
		info := func(o *ojson.Object) bool { return o.Str("severity") == "info" && o.Str("title") == title }
		resolve := func(o *ojson.Object) bool {
			return o.Str("status") == "unread" && o.Str("severity") != "info" && strings.HasPrefix(o.Str("title"), title)
		}
		for name, c := range map[string]struct {
			needle string
			match  func(*ojson.Object) bool
		}{"unread": {`"unread"`, unread}, "info": {`"info"`, info}, "resolve": {`"unread"`, resolve}} {
			if got, want := anyLine(sampleLog, c.needle, c.match), fullMatch(sampleLog, c.match); got != want {
				t.Errorf("%s %q: anyLine=%v, full parse=%v", name, title, got, want)
			}
		}
	}
}

func TestMutedUntilWorseOrResolved(t *testing.T) {
	o, _ := ojson.ParseObject(`{"status":"read","severity":"warning","title":"Disk","muted_until":"2026-12-26 10:00:00","details":{"percent":88}}`)
	if !muted(o, "Disk", "2026-12-25 10:00:00") || muted(o, "RAM", "2026-12-25 10:00:00") || muted(o, "Disk", "2026-12-26 10:00:01") {
		t.Error("muted should cover only this title until the given time")
	}
	for _, c := range []struct {
		severity, details string
		want              bool
	}{{"warning", `{"percent":90}`, false}, {"warning", `{"percent":93}`, true}, {"critical", `{"percent":88}`, true}} {
		det, _ := ojson.Parse(c.details)
		if got := worse(o, c.severity, det); got != c.want {
			t.Errorf("worse(%s, %s) = %v", c.severity, c.details, got)
		}
	}
	o.Set("resolved_at", "2026-12-25 09:00:00")
	if muted(o, "Disk", "2026-12-25 10:00:00") {
		t.Error("a resolved problem isn't muted")
	}
}

func TestGroupFoldsUnreadOfTheSameAdmin(t *testing.T) {
	const prefix = "Admin ana accessed from new IP"
	entry := func(ips []string, total int) (string, string) {
		if total > 1 {
			return prefix + "s", fmt.Sprint(total)
		}
		return prefix + ": " + ips[0], "1"
	}
	var lines []line
	for _, l := range []string{
		`{"time":"1","status":"read","title":"Admin ana accessed from new IP: 192.0.2.1"}`,
		`{"time":"2","status":"unread","title":"Admin ana accessed from new IP: 192.0.2.2"}`,
		`{"time":"3","status":"unread","title":"Admin anabel accessed from new IP: 192.0.2.3"}`,
		`old text line`,
		`{"time":"4","status":"unread","title":"Admin ana accessed from new IP: 192.0.2.4"}`,
	} {
		o, _ := ojson.ParseObject(l)
		lines = append(lines, line{raw: l, obj: o})
	}
	keep, o := group(lines, prefix, "192.0.2.5", "x", "5", entry)
	if len(keep) != 3 || keep[1].obj.Str("time") != "3" || keep[2].raw != "old text line" {
		t.Fatalf("read ones, other admins and old lines stay in order: %v", keep)
	}
	d, _ := o.Get("details")
	want := `{"ips":[{"ip":"192.0.2.5","time":"5"},{"ip":"192.0.2.4","time":"4"},{"ip":"192.0.2.2","time":"2"}]}`
	if ojson.Compact(d) != want || o.Str("count") != "3" || o.Str("title") != prefix+"s" || o.Str("time") != "5" {
		t.Fatalf("got %s", ojson.Compact(o))
	}
	// more than the list holds, the count keeps going
	o.Set("status", "unread")
	lines = append(keep, line{obj: o})
	for i := range 60 {
		keep, o = group(lines, prefix, fmt.Sprintf("198.51.100.%d", i), "x", "6", entry)
		o.Set("status", "unread")
		lines = append(keep, line{obj: o})
	}
	d, _ = o.Get("details")
	ips, _ := d.(*ojson.Object).Get("ips")
	if o.Str("count") != "63" || len(ips.([]any)) != groupMax || len(lines) != 4 {
		t.Fatalf("count %s, listed %d, lines %d", o.Str("count"), len(ips.([]any)), len(lines))
	}
	// alone it looks the same as before
	if _, o = group(nil, prefix, "192.0.2.9", "x", "7", entry); o.Has("details") || o.Str("title") != prefix+": 192.0.2.9" {
		t.Fatalf("got %s", ojson.Compact(o))
	}
}

func TestMergeTraffic(t *testing.T) {
	parse := func(ls ...string) []line {
		var out []line
		for _, l := range ls {
			o, _ := ojson.ParseObject(l)
			out = append(out, line{raw: l, obj: o})
		}
		return out
	}
	const a, a2, b, c = "192.0.2.1 (port 443: 200 conns)", "192.0.2.1 (port 443: 300 conns)", "192.0.2.2 (port 80: 150 conns | domains: a.com)", "2001:db8::3 (port 443: 120 conns)"
	// an entry from before, with the space at the end of its title
	log := parse(`{"id":"1","time":"2026-12-30 10:00:00","status":"unread","count":2,"title":"High traffic from 192.0.2.1 ","message":"`+a+`"}`, `{"id":"2","time":"2026-12-30 10:05:00","status":"unread","title":"caddy down"}`)
	out, fresh := mergeTraffic(log, []string{a2}, nil, "x", "2026-12-30 11:00:00", "2026-12-29 11:00:00")
	if len(fresh) != 0 || len(out) != 2 || out[0].obj.Str("message") != a2 || out[0].obj.Str("time") != "2026-12-30 10:00:00" || out[0].obj.Str("count") != "3" || out[0].obj.Str("id") != "1" {
		t.Fatalf("a known IP only updates its line: %v %s", fresh, ojson.Compact(out[0].obj))
	}
	out, fresh = mergeTraffic(out, []string{b, c}, nil, "y", "2026-12-30 12:00:00", "2026-12-29 12:00:00")
	last := out[len(out)-1].obj
	if len(fresh) != 2 || len(out) != 2 || last.Str("title") != "High traffic from multiple IPs" || last.Str("time") != "2026-12-30 12:00:00" ||
		last.Str("message") != "3 IPs over the limit:\n"+b+"\n"+c+"\n"+a2 {
		t.Fatalf("new IPs join the entry and move it up: %v %s", fresh, ojson.Compact(last))
	}
	did := map[string]*ojson.Object{"192.0.2.2": ojson.New().Set("requests", 7)}
	seen, _ := mergeTraffic(out, []string{b}, did, "y", "2026-12-30 12:05:00", "2026-12-29 12:05:00")
	did = map[string]*ojson.Object{"192.0.2.2": ojson.New().Set("requests", 0)}
	seen, _ = mergeTraffic(seen, []string{b}, did, "y", "2026-12-30 12:10:00", "2026-12-29 12:10:00")
	if l := ojson.Compact(seen[len(seen)-1].obj); !strings.Contains(l, `"did":{"192.0.2.2":{"requests":7}}`) {
		t.Fatalf("what an IP did stays: %s", l)
	}
	// the first one was reported more than a day ago, the others weren't
	_, fresh = mergeTraffic(out, []string{a, b}, nil, "z", "2026-12-31 11:00:00", "2026-12-30 11:00:00")
	if len(fresh) != 1 || fresh[0] != a {
		t.Fatalf("a day later: %v", fresh)
	}
	// acknowledged ones stay quiet, a new IP doesn't
	log = parse(`{"id":"1","time":"2026-12-30 10:00:00","status":"read","muted_until":"2026-12-31 10:00:00","count":1,"title":"High traffic from 192.0.2.1","message":"` + a + `"}`)
	out, fresh = mergeTraffic(log, []string{a2}, nil, "x", "2026-12-30 11:00:00", "2026-12-29 11:00:00")
	if len(out) != 1 || len(fresh) != 0 || out[0].obj.Str("count") != "2" || out[0].obj.Str("status") != "read" {
		t.Fatalf("acknowledged: %v %v", out, fresh)
	}
	out, fresh = mergeTraffic(out, []string{a2, b}, nil, "x", "2026-12-30 11:05:00", "2026-12-29 11:05:00")
	if len(out) != 2 || len(fresh) != 1 || out[1].obj.Str("title") != "High traffic from 192.0.2.2" {
		t.Fatalf("new one next to an acknowledged one: %v %v", out, fresh)
	}
}

func TestMergeSSH(t *testing.T) {
	text := func(ips []string) string { return "from: " + strings.Join(ips, " ") + ". Check with: who." }
	entry := func(status, extra string) []line {
		o, _ := ojson.ParseObject(`{"id":"1","time":"2026-12-30 10:00:00","status":"` + status + `","count":4` + extra + `,"title":"Suspicious SSH login detected","message":"Active from: 192.0.2.1. Check with: who."}`)
		return []line{{obj: o}}
	}
	out, fresh := mergeSSH(entry("unread", ""), []string{"192.0.2.1"}, "x", "2026-12-30 11:00:00", "2026-12-29 11:00:00", text)
	if len(fresh) != 0 || len(out) != 1 || out[0].obj.Str("count") != "5" || out[0].obj.Str("time") != "2026-12-30 10:00:00" {
		t.Fatalf("known IP: %v %s", fresh, ojson.Compact(out[0].obj))
	}
	out, fresh = mergeSSH(out, []string{"192.0.2.1", "192.0.2.2"}, "x", "2026-12-30 12:00:00", "2026-12-29 12:00:00", text)
	d, _ := out[0].obj.Get("details")
	if len(out) != 1 || len(fresh) != 1 || fresh[0] != "192.0.2.2" || out[0].obj.Str("message") != text([]string{"192.0.2.2", "192.0.2.1"}) ||
		ojson.Compact(d) != `{"ips":[{"ip":"192.0.2.2","time":"2026-12-30 12:00:00"},{"ip":"192.0.2.1","time":"2026-12-30 10:00:00"}]}` {
		t.Fatalf("second IP: %v %s", fresh, ojson.Compact(out[0].obj))
	}
	if _, fresh = mergeSSH(out, []string{"192.0.2.1", "192.0.2.2"}, "x", "2026-12-31 11:00:00", "2026-12-30 11:00:00", text); len(fresh) != 1 || fresh[0] != "192.0.2.1" {
		t.Fatalf("still there a day later: %v", fresh)
	}
	ack := `,"muted_until":"2026-12-31 10:00:00"`
	if out, fresh = mergeSSH(entry("read", ack), []string{"192.0.2.1"}, "x", "2026-12-30 11:00:00", "2026-12-29 11:00:00", text); len(fresh) != 0 || len(out) != 1 {
		t.Fatalf("acknowledged: %v", fresh)
	}
	if out, fresh = mergeSSH(entry("read", ack), []string{"192.0.2.1", "192.0.2.9"}, "x", "2026-12-30 11:00:00", "2026-12-29 11:00:00", text); len(fresh) != 1 || len(out) != 2 {
		t.Fatalf("new one next to an acknowledged one: %v", fresh)
	}
}
