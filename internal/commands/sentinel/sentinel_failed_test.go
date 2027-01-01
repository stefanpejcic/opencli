package sentinel

import (
	"encoding/json"
	"testing"
)

func TestFailedNames(t *testing.T) {
	r := &run{}
	r.named("caddy", func() { r.fail++ })
	r.named("csf", func() { r.fail++; r.fail-- })
	r.named("panel", func() { r.pass++ })
	if len(r.failed) != 1 || r.failed[0] != "caddy" {
		t.Errorf("failed checks %v", r.failed)
	}
	for _, names := range [][]string{nil, {"caddy"}, {"caddy", "swap_usage"}} {
		var got []string
		if err := json.Unmarshal([]byte(failedJSON(names)), &got); err != nil || len(got) != len(names) {
			t.Errorf("%v gave %s", names, failedJSON(names))
		}
	}
}

func TestKnownSeverity(t *testing.T) {
	for in, want := range map[string]string{"info": "info", "warning": "warning", "critical": "critical", "error": "critical", "": "info", "what": "info"} {
		if got := knownSeverity(in); got != want {
			t.Errorf("%q is %q, want %q", in, got, want)
		}
	}
}
