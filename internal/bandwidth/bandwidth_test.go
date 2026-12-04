package bandwidth

import (
	"reflect"
	"testing"
)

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
