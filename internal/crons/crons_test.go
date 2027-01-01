package crons

import (
	"reflect"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	got := Parse("[job-exec \"a b\"]\r\nschedule = 0 0/5 * * * *\r\ncontainer = php-fpm-8.3\ncommand = \"flock -n /tmp/x wp eval 'a();'\" ; note\nno-overlap\n\n" +
		"#[job-exec \"off\"]\n#schedule = * * * * *\n\n[job-run \"x\"]\ncommand = rm\n\n[job-exec \"c\"]\nschedule=@daily\ncontainer=nginx\ncommand=curl http://a/?x=1&y=2\nno-overlap = false\n")
	want := []Job{
		{Name: "a b", Schedule: "0 0/5 * * * *", Container: "php-fpm-8.3", Command: "flock -n /tmp/x wp eval 'a();'", User: "root", NoOverlap: true},
		{Name: "c", Schedule: "@daily", Container: "nginx", Command: "curl http://a/?x=1&y=2", User: "root"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestArgs(t *testing.T) {
	for in, want := range map[string][]string{
		`curl -s http://a/?x=1&y=2`: {"curl", "-s", "http://a/?x=1&y=2"},
		`sh -c 'a && b > c' d`:      {"sh", "-c", "a && b > c", "d"},
		`a "b \"c\" d" e\ f`:        {"a", `b "c" d`, "e f"},
		`echo {a b} x`:              {"echo", "{a b}", "x"},
		`echo hi > /tmp/x y`:        {"echo", "hi", "> /tmp/x y"},
		`a --x="b c"`:               {"a", `--x="b`, `c"`},
		`a ''`:                      {"a", ""},
	} {
		if got := Args(in); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q", in, got)
		}
	}
}

func TestDue(t *testing.T) {
	at := func(s string) time.Time { v, _ := time.Parse("2006-01-02 15:04", s); return v }
	for _, c := range []struct {
		s, at string
		want  bool
	}{
		{"*/15 * * * *", "2027-01-01 10:30", true},
		{"4/15 * * * *", "2027-01-01 10:19", true},
		{"4/15 * * * *", "2027-01-01 10:15", false},
		{"0 4/15 * * * *", "2027-01-01 10:19", true},
		{"30 4/15 * * * *", "2027-01-01 10:19", true},
		{"0 0 * * 7", "2027-01-03 00:00", true},
		{"0 0 * * sun", "2027-01-03 00:00", true},
		{"0 0 * * 1-5", "2027-01-03 00:00", false},
		{"0 0 1 jan *", "2027-01-01 00:00", true},
		{"0 0 13 * 5", "2027-01-01 00:00", true}, // friday, either one is enough
		{"0 0 13 * *", "2027-01-01 00:00", false},
		{"0 0 */2 * 1", "2027-01-01 00:00", true}, // every second day or monday
		{"0 0 */1 * 1", "2027-01-01 00:00", false},
		{"0 0 0 1 12 *", "2027-01-01 00:00", false},
		{"@daily", "2027-01-01 00:00", true},
		{"@hourly", "2027-01-01 05:01", false},
		{"@every 10s", "2027-01-01 05:01", true},
	} {
		got, err := Due(c.s, at(c.at), "")
		if err != nil || got != c.want {
			t.Errorf("%s at %s: %v %v", c.s, c.at, got, err)
		}
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "*/0 * * * *", "a * * * *", "5-1 * * * *", "@never", "@every x", "* * * * * * *"} {
		if _, err := Due(bad, at("2027-01-01 00:00"), ""); err == nil {
			t.Errorf("%q passed", bad)
		}
	}
	n := 0
	for i := range 120 {
		if ok, _ := Due("@every 30m", at("2027-01-01 00:00").Add(time.Duration(i)*time.Minute), "bob"); ok {
			n++
		}
	}
	if n != 4 {
		t.Errorf("@every 30m ran %d times in 2 hours", n)
	}
}

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{"0 */5 * * * *": "*/5 * * * *", "*/5 * * * *": "*/5 * * * *", "@every 30s": "@every 1m", "@every 90s": "@every 2m", "@every 30m": "@every 30m", "@every 1h": "@every 1h", "@daily": "@daily"} {
		if got := Normalize(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

// the Cron Jobs page shows the next run from the same numbers, its test has them too
func TestEveryLikeThePanel(t *testing.T) {
	var runs []string
	for i := range 60 {
		at := time.Date(2027, 1, 1, 0, i, 0, 0, time.UTC)
		if ok, _ := Due("@every 30m", at, "bob/backup"); ok {
			runs = append(runs, at.Format("15:04"))
		}
	}
	if !reflect.DeepEqual(runs, []string{"00:27", "00:57"}) {
		t.Error(runs)
	}
}
