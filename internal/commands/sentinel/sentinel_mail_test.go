package sentinel

import (
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRBLListedAnswer(t *testing.T) {
	for answer, want := range map[string]bool{
		"127.0.0.2":       true,
		"127.0.1.2":       true,
		"":                false,
		"127.255.255.254": false,
		"127.255.255.252": false,
		"8.8.8.8":         false,
	} {
		if got := rblListedAnswer(answer); got != want {
			t.Errorf("rblListedAnswer(%q) = %v, want %v", answer, got, want)
		}
	}
}

func TestRBLParents(t *testing.T) {
	for zone, want := range map[string][]string{
		"zen.spamhaus.org":       {"zen.spamhaus.org", "spamhaus.org"},
		"dnsbl-1.uceprotect.net": {"dnsbl-1.uceprotect.net", "uceprotect.net"},
		"bl.example.co.uk.":      {"bl.example.co.uk", "example.co.uk", "co.uk"},
		"spamcop.net":            {"spamcop.net"},
	} {
		if got := rblParents(zone); !reflect.DeepEqual(got, want) {
			t.Errorf("rblParents(%q) = %v, want %v", zone, got, want)
		}
	}
}

func TestRBLZoneLookup(t *testing.T) {
	const zone = "zen.example.org"
	test := rblTestQuery + "." + zone
	none := func(string) (string, bool) { return "", true }
	deaf := func(string, string) (string, bool) { return "", false }

	// a public resolver hides the list, its own name server answers
	direct := func(server, name string) (string, bool) {
		if server == "192.0.2.2" && name == test {
			return "127.0.0.2", true
		}
		if server == "192.0.2.2" && name == "9.9.9.9."+zone {
			return "127.0.0.4", true
		}
		return "", server == "192.0.2.2"
	}
	lookup, ok := rblZoneLookup(zone, []string{"192.0.2.1", "192.0.2.2"}, direct, none)
	if !ok {
		t.Fatal("zone with a working name server was reported as unreachable")
	}
	if got, ok := lookup("9.9.9.9." + zone); got != "127.0.0.4" || !ok {
		t.Errorf("lookup went to the wrong server, got %q %v", got, ok)
	}

	// name servers are unreachable, the system resolver still works and says when it got no reply
	system := func(name string) (string, bool) {
		if name == test {
			return "127.0.0.2", true
		}
		return "", name != "lost."+zone
	}
	lookup, ok = rblZoneLookup(zone, []string{"192.0.2.1"}, deaf, system)
	if !ok {
		t.Fatal("zone the system resolver can reach was reported as unreachable")
	}
	if _, ok := lookup("1.1.1.1." + zone); !ok {
		t.Error("a not listed answer from the system resolver was reported as no reply")
	}
	if _, ok := lookup("lost." + zone); ok {
		t.Error("a lookup with no reply from the system resolver was reported as answered")
	}

	// nothing returns the test record, so a clean answer can't be trusted
	if _, ok := rblZoneLookup(zone, []string{"192.0.2.1"}, deaf, none); ok {
		t.Error("zone without a test record answer was reported as reachable")
	}

	// the refusal code on the test record is not a working list
	refusing := func(string) (string, bool) { return "127.255.255.254", true }
	if _, ok := rblZoneLookup(zone, nil, direct, refusing); ok {
		t.Error("zone that refuses queries was reported as reachable")
	}
}

func TestRBLAnswer(t *testing.T) {
	if a, ok := rblAnswer([]net.IP{net.ParseIP("127.0.0.2")}, nil); a != "127.0.0.2" || !ok {
		t.Errorf("an address is an answer, got %q %v", a, ok)
	}
	if a, ok := rblAnswer(nil, &net.DNSError{Err: "no such host", IsNotFound: true}); a != "" || !ok {
		t.Errorf("no such name is a usable reply, got %q %v", a, ok)
	}
	if _, ok := rblAnswer(nil, &net.DNSError{Err: "i/o timeout", IsTimeout: true}); ok {
		t.Error("a timeout is not a reply")
	}
	if _, ok := rblAnswer(nil, &net.DNSError{Err: "server misbehaving", IsTemporary: true}); ok {
		t.Error("a server failure is not a reply")
	}
}

func TestRBLPickQuery(t *testing.T) {
	good := func(a string) bool { return a == "127.0.0.2" }
	direct := func(server, name string) (string, bool) {
		if server == "192.0.2.2" {
			return "127.0.0.2", true
		}
		return "", false
	}
	q, ok := rblPickQuery("test.zone", good, []string{"192.0.2.1", "192.0.2.2"}, direct, func(string) (string, bool) { return "", true })
	if !ok {
		t.Fatal("a working name server was not picked")
	}
	if a, ok := q("x.zone"); !ok || a != "127.0.0.2" {
		t.Errorf("query went to the wrong server: %q %v", a, ok)
	}
	system := func(name string) (string, bool) {
		if name == "test.zone" {
			return "127.0.0.2", true
		}
		return "", false
	}
	q, ok = rblPickQuery("test.zone", good, []string{"192.0.2.1"}, direct, system)
	if !ok {
		t.Fatal("the system resolver was not used as a fallback")
	}
	if _, ok := q("x.zone"); ok {
		t.Error("a lookup the system resolver got no reply for must not count as answered")
	}
	if _, ok := rblPickQuery("test.zone", good, nil, direct, func(string) (string, bool) { return "", true }); ok {
		t.Error("a list nothing can reach was picked")
	}
}

func TestRBLStillListedUnknown(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "2026-11-28.json"), []byte(`{"listed":[{"zone":"old.example"}]}`), 0644)
	os.WriteFile(filepath.Join(dir, "2026-11-29.json"), []byte(`{"listed":[{"zone":"zen.spamhaus.org","answer":"127.0.0.4"}]}`), 0644)
	os.WriteFile(filepath.Join(dir, "2026-11-30.json"), []byte(`{"listed":[]}`), 0644)
	if !rblStillListedUnknown(dir, "2026-11-30", []string{"zen.spamhaus.org"}) {
		t.Error("the list the IP was on yesterday can't be checked, the alert has to stay")
	}
	if rblStillListedUnknown(dir, "2026-11-30", []string{"ix.dnsbl.manitu.net"}) {
		t.Error("an unrelated dead list must not keep the alert")
	}
	if rblStillListedUnknown(dir, "2026-11-30", []string{"old.example"}) {
		t.Error("only the last check before today counts")
	}
	// the list stayed unreachable for a second day, the day it last answered still decides
	os.WriteFile(filepath.Join(dir, "2026-11-30.json"), []byte(`{"listed":[],"refused":["zen.spamhaus.org"]}`), 0644)
	if !rblStillListedUnknown(dir, "2026-12-01", []string{"zen.spamhaus.org"}) {
		t.Error("a second day without an answer must not clear the alert")
	}
	if rblStillListedUnknown(dir, "2026-12-01", []string{"ix.dnsbl.manitu.net"}) {
		t.Error("a list that was never listed must not keep the alert")
	}
	// it answered clean in between, so the older listing is over
	os.WriteFile(filepath.Join(dir, "2026-12-01.json"), []byte(`{"listed":[],"refused":[]}`), 0644)
	os.WriteFile(filepath.Join(dir, "2026-12-02.json"), []byte(`{"listed":[],"refused":["zen.spamhaus.org"]}`), 0644)
	if rblStillListedUnknown(dir, "2026-12-03", []string{"zen.spamhaus.org"}) {
		t.Error("a clean answer after the listing ends it")
	}
	if rblStillListedUnknown(dir, "2026-11-30", nil) || rblStillListedUnknown(t.TempDir(), "2026-11-30", []string{"zen.spamhaus.org"}) {
		t.Error("nothing unchecked or no earlier result means the alert can clear")
	}
}
