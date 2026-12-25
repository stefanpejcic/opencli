package notify

import (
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
