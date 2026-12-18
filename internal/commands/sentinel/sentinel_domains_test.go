package sentinel

import (
	"reflect"
	"sort"
	"sync/atomic"
	"testing"
	"time"
)

func TestRBLDomainReason(t *testing.T) {
	dbl, surbl, uribl := rblDomainLists[0], rblDomainLists[1], rblDomainLists[2]
	for _, c := range []struct {
		list   rblDomainList
		answer string
		want   string
	}{
		{dbl, "127.0.1.2", "spam"},
		{dbl, "127.0.1.4", "phishing"},
		{dbl, "127.0.1.105", "hacked site used for malware"},
		{dbl, "127.0.1.50", "listed"},
		{dbl, "127.0.1.255", ""},
		{dbl, "127.255.255.254", ""},
		{dbl, "127.0.0.2", ""},
		{dbl, "", ""},
		{surbl, "127.0.0.254", "phishing, malware, spam, hacked site"},
		{surbl, "127.0.0.8", "phishing"},
		{surbl, "127.0.0.1", ""},
		{surbl, "127.0.0.2", ""},
		{uribl, "127.0.0.14", "spam"},
		{uribl, "127.0.0.2", "spam"},
		{uribl, "127.0.0.4", ""},
		{uribl, "127.0.0.8", ""},
		{uribl, "127.0.0.1", ""},
		{uribl, "127.0.0.255", ""},
		{surbl, "127.0.0.255", ""},
	} {
		if got := rblDomainReason(c.list, c.answer); got != c.want {
			t.Errorf("%s answer %q = %q, want %q", c.list.label, c.answer, got, c.want)
		}
	}
}

func TestRBLDomainNames(t *testing.T) {
	got := rblDomainNames([]string{"Example.com", "shop.example.com", "blog.example.co.uk", "192.0.2.10", "localhost", "bad name.com", "example.com."})
	want := map[string][]string{
		"example.com":        {"example.com", "shop.example.com"},
		"shop.example.com":   {"shop.example.com"},
		"blog.example.co.uk": {"blog.example.co.uk"},
		"example.co.uk":      {"blog.example.co.uk"},
	}
	for _, v := range got {
		sort.Strings(v)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rblDomainNames = %v, want %v", got, want)
	}
}

func TestRBLDomainHit(t *testing.T) {
	owner := map[string]string{"shop.example.com": "stefan", "example.com": "stefan", "blog.example.org": "ana"}
	hit, line := rblDomainHit(rblDomainLists[0], "example.com", "127.0.1.4", "phishing", []string{"example.com", "shop.example.com"}, owner)
	if want := "- example.com on Spamhaus DBL: phishing, user stefan, covers 2 hosted domain(s)"; line != want {
		t.Errorf("line = %q, want %q", line, want)
	}
	if hit.Str("name") != "example.com" || hit.Str("reason") != "phishing" || hit.Str("zone") != "dbl.spamhaus.org" {
		t.Errorf("hit = %v", hit)
	}
	_, line = rblDomainHit(rblDomainLists[2], "example.org", "127.0.0.2", "spam", []string{"blog.example.org"}, owner)
	if want := "- example.org on URIBL: spam, user ana, covers 1 hosted domain(s)"; line != want {
		t.Errorf("line = %q, want %q", line, want)
	}
	_, line = rblDomainHit(rblDomainLists[1], "example.com", "127.0.0.8", "phishing", []string{"example.com"}, owner)
	if want := "- example.com on SURBL: phishing, user stefan"; line != want {
		t.Errorf("line = %q, want %q", line, want)
	}
}

// the domain lists' test records and refusal codes go through the same picker as the IP lists
func TestRBLPickQueryDomainList(t *testing.T) {
	l := rblDomainLists[2]
	good := func(a string) bool { return rblDomainReason(l, a) != "" }
	test := l.test + "." + l.zone
	direct := func(server, name string) (string, bool) {
		if name == test {
			return "127.0.0.14", true
		}
		return "", true
	}
	refusing := func(string) (string, bool) { return "127.0.0.1", true }
	if _, ok := rblPickQuery(test, good, []string{"192.0.2.1"}, direct, refusing); !ok {
		t.Error("list with a working name server was reported as unreachable")
	}
	if _, ok := rblPickQuery(test, good, nil, direct, refusing); ok {
		t.Error("the refusal code was taken as a working list")
	}
}

func TestRBLDropCovered(t *testing.T) {
	dbl, uribl := rblDomainLists[0], rblDomainLists[2]
	got := rblDropCovered([]rblDomainFound{
		{dbl, "shop.example.com", "127.0.1.4", "phishing"},
		{dbl, "example.com", "127.0.1.4", "phishing"},
		{uribl, "shop.example.com", "127.0.0.2", "spam"},
		{dbl, "notexample.com", "127.0.1.2", "spam"},
	})
	var names []string
	for _, f := range got {
		names = append(names, f.name+" "+f.list.label)
	}
	want := []string{"example.com Spamhaus DBL", "notexample.com Spamhaus DBL", "shop.example.com URIBL"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("rblDropCovered = %v, want %v", names, want)
	}
}

func TestRBLDomainRefused(t *testing.T) {
	for answer, want := range map[string]bool{"127.0.0.1": true, "127.0.0.255": true, "127.0.1.255": true, "127.255.255.254": true, "": false, "127.0.0.2": false, "127.0.0.4": false, "127.0.1.4": false, "127.0.0.14": false} {
		if got := rblDomainRefused(answer); got != want {
			t.Errorf("rblDomainRefused(%q) = %v, want %v", answer, got, want)
		}
	}
}

func TestRBLDomainLookupsCoverage(t *testing.T) {
	dbl, surbl, uribl := rblDomainLists[0], rblDomainLists[1], rblDomainLists[2]
	names := []string{"a.example", "b.example", "c.example", "d.example"}
	clean := func(string) (string, bool) { return "", true }

	// every list answers: all names done, the listed one is found
	hit := &rblDomainPicked{list: dbl, query: func(n string) (string, bool) {
		if n == "c.example."+dbl.zone {
			return "127.0.1.4", true
		}
		return "", true
	}}
	other := &rblDomainPicked{list: surbl, query: clean}
	found, left := rblDomainLookups([]*rblDomainPicked{hit, other}, names, time.Minute)
	if left != 0 || int(hit.done.Load()) != len(names) || int(other.done.Load()) != len(names) || len(found) != 1 || found[0].name != "c.example" {
		t.Fatalf("complete run wrong: found=%v left=%d", found, left)
	}

	// no time: nothing is asked and nothing counts as done
	var asked atomic.Int32
	counting := func(string) (string, bool) { asked.Add(1); return "", true }
	a, b := &rblDomainPicked{list: dbl, query: counting}, &rblDomainPicked{list: surbl, query: counting}
	_, left = rblDomainLookups([]*rblDomainPicked{a, b}, names, 0)
	if asked.Load() != 0 || a.done.Load() != 0 || b.done.Load() != 0 || left != 2*len(names) {
		t.Fatalf("a run without time must leave every lookup: asked=%d left=%d", asked.Load(), left)
	}

	// a list that stops answering or starts refusing never counts its names as done, the healthy one still finishes
	dead := &rblDomainPicked{list: surbl, query: func(string) (string, bool) { return "", false }}
	refusing := &rblDomainPicked{list: uribl, query: func(string) (string, bool) { return "127.0.0.1", true }}
	fine := &rblDomainPicked{list: dbl, query: clean}
	found, left = rblDomainLookups([]*rblDomainPicked{dead, refusing, fine}, names, time.Minute)
	if dead.done.Load() != 0 || refusing.done.Load() != 0 || int(fine.done.Load()) != len(names) || left != 2*len(names) || len(found) != 0 {
		t.Fatalf("failing lists wrong: dead=%d refusing=%d fine=%d left=%d", dead.done.Load(), refusing.done.Load(), fine.done.Load(), left)
	}
	if int(dead.fails.Load()) != len(names) || int(refusing.fails.Load()) != len(names) {
		t.Fatalf("failed lookups not counted: dead=%d refusing=%d", dead.fails.Load(), refusing.fails.Load())
	}

	// one lost reply is retried and doesn't spoil the list
	var first atomic.Bool
	flaky := &rblDomainPicked{list: dbl, query: func(string) (string, bool) {
		if first.CompareAndSwap(false, true) {
			return "", false
		}
		return "", true
	}}
	_, left = rblDomainLookups([]*rblDomainPicked{flaky}, names, time.Minute)
	if left != 0 || flaky.fails.Load() != 0 {
		t.Fatalf("a single lost reply should be retried: left=%d fails=%d", left, flaky.fails.Load())
	}
}
