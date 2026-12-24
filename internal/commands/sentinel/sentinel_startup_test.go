package sentinel

import (
	"reflect"
	"testing"
)

func TestFailedUsers(t *testing.T) {
	rr := &restartResults{events: []string{
		"tigar\tapache\tfalse\tfailed",
		"tigar\tcron\tfalse\tfailed",
		"publik\tapache\tfalse\trestarted",
		"slobasa\tapache\tfalse\tfailed",
	}}
	if got, want := rr.failedUsers(), []string{"tigar", "slobasa"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := (&restartResults{}).failedUsers(); got != nil {
		t.Fatalf("got %v, want none", got)
	}
}

func TestFirewallStarting(t *testing.T) {
	for show, want := range map[string]bool{
		"ActiveState=activating\nJob=120": true,
		"ActiveState=inactive\nJob=120":   true, // queued on boot
		"ActiveState=active":              false,
		"ActiveState=active\nJob=0":       false,
		"ActiveState=inactive":            false, // not installed
		"ActiveState=failed":              false,
		"":                                false,
	} {
		if got := firewallStarting(show); got != want {
			t.Errorf("firewallStarting(%q) = %v, want %v", show, got, want)
		}
	}
}
