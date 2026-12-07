package bandwidth

import (
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
)

func TestApplyRefusesSystemUsers(t *testing.T) {
	// the uid comes from whoever owns /home/<user>, a root-owned folder would cap root itself
	for _, uid := range []int{0, 1, 999, -5} {
		if Account(uid) {
			t.Errorf("Account(%d) = true", uid)
		}
		if err := Apply(uid, 10); err == nil {
			t.Errorf("Apply(%d) should fail", uid)
		}
	}
	if !Account(1000) {
		t.Error("Account(1000) = false")
	}
}

func TestBrokenMarker(t *testing.T) {
	old := brokenFile
	brokenFile = filepath.Join(t.TempDir(), "sub", "failed")
	defer func() { brokenFile = old }()
	if Broken() != "" {
		t.Fatal("nothing is broken before a failure")
	}
	SetBroken("ifb device opbw1004: Operation not supported")
	if got := Broken(); got != "ifb device opbw1004: Operation not supported" {
		t.Fatalf("Broken() = %q", got)
	}
}

func TestMark(t *testing.T) {
	if got := Mark(1004); got != 0x0f0003ec {
		t.Errorf("Mark(1004) = %#x", got)
	}
	// a huge uid must not spill into the marker byte
	if got := Mark(0x7fffffff); got&markMask != markBase {
		t.Errorf("Mark(big) = %#x", got)
	}
	if d := Dev(4294967294); len(d) > 15 {
		t.Errorf("Dev too long: %s", d)
	}
}

// real `tc -s filter show dev lo egress pref 4900` output with two accounts
const tcOut = `filter protocol all pref 4900 fw chain 0
filter protocol all pref 4900 fw chain 0 handle 0xf0003ec
	action order 1: mirred (Egress Redirect to device opbw1004) stolen
	index 1 ref 1 bind 1 installed 120 sec used 0 sec
 	Action statistics:
	Sent 40164298 bytes 1258 pkt (dropped 0, overlimits 0 requeues 0)
	backlog 0b 0p requeues 0

filter protocol all pref 4900 fw chain 0 handle 0xf0003ed
	action order 1: gact action pass
	 random type none pass val 0
	 index 2 ref 1 bind 1 installed 60 sec used 2 sec
 	Action statistics:
	Sent 512 bytes 4 pkt (dropped 0, overlimits 0 requeues 0)
	backlog 0b 0p requeues 0
`

func TestFilterSent(t *testing.T) {
	cases := []struct {
		uid  int
		want uint64
		ok   bool
	}{{1004, 40164298, true}, {1005, 512, true}, {1006, 0, false}, {100, 0, false}}
	for _, c := range cases {
		n, ok := filterSent(tcOut, Mark(c.uid))
		if n != c.want || ok != c.ok {
			t.Errorf("uid %d: got %d,%v want %d,%v", c.uid, n, ok, c.want, c.ok)
		}
	}
	if _, ok := filterSent("", Mark(1004)); ok {
		t.Error("empty output found a filter")
	}
}

func TestFilterTarget(t *testing.T) {
	for uid, want := range map[int]string{1004: "opbw1004", 1005: "pass", 1006: ""} {
		if got := filterTarget(tcOut, Mark(uid)); got != want {
			t.Errorf("uid %d: got %q want %q", uid, got, want)
		}
	}
}

func TestRouteDevices(t *testing.T) {
	routes := "default via 178.63.101.39 dev eth0 onlink \ndefault via 178.63.101.39 dev eth0 proto static metric 100 \n\ndefault via fe80::1 dev enp1s0 metric 1024 pref medium\n"
	want := []string{"lo", "eth0", "enp1s0"}
	if got := routeDevices(routes); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
	if got := routeDevices(""); !reflect.DeepEqual(got, []string{"lo"}) {
		t.Errorf("no routes: %v", got)
	}
}

func TestSubuidSpans(t *testing.T) {
	subuid := "victim:100000:65536\ndemo:231072:65536\n1005:400000:1000\ndemo:500000:10\nbroken:1\ndemo:x:5\ndemo:7:0\n"
	want := []span{{231072, 296607}, {500000, 500009}}
	if got := subuidSpans(subuid, "demo", 1004); !reflect.DeepEqual(got, want) {
		t.Errorf("by name: %v", got)
	}
	// some tools write the owner as a uid
	if got := subuidSpans(subuid, "other", 1005); !reflect.DeepEqual(got, []span{{400000, 400999}}) {
		t.Errorf("by uid: %v", got)
	}
	// a uid with no passwd entry must not match lines with an empty owner
	if got := subuidSpans(":1:5\n", "", 1004); got != nil {
		t.Errorf("empty owner: %v", got)
	}
	if s := (span{231072, 296607}).String(); s != "231072-296607" {
		t.Errorf("range prints as %s", s)
	}
	if s := (span{1004, 1004}).String(); s != "1004" {
		t.Errorf("single uid prints as %s", s)
	}
}

// real `nft -j list map` output for an interval map with two accounts
const nftOut = `{"nftables": [{"metainfo": {"version": "1.0.9", "release_name": "Old Doc Yak #3", "json_schema_version": 1}}, {"map": {"family": "inet", "name": "users", "table": "openpanel_bandwidth", "type": "uid", "handle": 2, "map": "mark", "flags": ["interval"], "elem": [[1004, 251659244], [1005, 251659245], [{"range": [231072, 296607]}, 251659244]]}}]}`

func TestParseElems(t *testing.T) {
	want := []elem{{span{1004, 1004}, 0x0f0003ec}, {span{1005, 1005}, 0x0f0003ed}, {span{231072, 296607}, 0x0f0003ec}}
	if got := parseElems(nftOut); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v", got)
	}
	if got := parseElems("Error: No such file or directory"); got != nil {
		t.Errorf("garbage gave %v", got)
	}
	// a map with no elements has no elem key at all
	if got := parseElems(`{"nftables": [{"map": {"name": "users"}}]}`); got != nil {
		t.Errorf("empty map gave %v", got)
	}
}

func TestSnapshot(t *testing.T) {
	s := &Snapshot{elems: parseElems(nftOut), filters: map[string]string{"lo": tcOut, "eth0": tcOut}}
	demo := []span{{1004, 1004}, {231072, 296607}}
	if s.missing(1004, demo) {
		t.Error("demo is fully set up")
	}
	if got := s.Sent(1004); got != 2*40164298 {
		t.Errorf("Sent adds up the devices, got %d", got)
	}
	// 1005 has its uid but not its subuid range
	if !s.missing(1005, []span{{1005, 1005}, {400000, 400999}}) {
		t.Error("a missing subuid range must count as missing")
	}
	if s.missing(1005, []span{{1005, 1005}}) {
		t.Error("1005 without subuids is set up")
	}
	// a new default route device has no filters yet
	s.filters["eth1"] = ""
	if !s.missing(1004, demo) {
		t.Error("a device without the filter must count as missing")
	}
	if got := (&Snapshot{}).Sent(1004); got != 0 {
		t.Errorf("empty snapshot sent %d", got)
	}
}

// a failure of one account must not stop the others or mark the host as broken
func TestHostError(t *testing.T) {
	if HostError(nil) {
		t.Fatal("nil is not a host error")
	}
	if HostError(AccountError{fmt.Errorf("nft element: interval overlaps")}) {
		t.Fatal("account error counted as host error")
	}
	if HostError(Apply(0, 10)) {
		t.Fatal("refusing uid 0 counted as host error")
	}
	if !HostError(fmt.Errorf("ifb device opbw1001: no such device")) {
		t.Fatal("plain error should be a host error")
	}
}
