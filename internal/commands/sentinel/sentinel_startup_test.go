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
