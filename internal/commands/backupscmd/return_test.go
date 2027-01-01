package backupscmd

import (
	"os"
	"testing"
)

func TestWaitsForMaster(t *testing.T) {
	d := t.TempDir()
	clusterState, returnChecked, procUptime = d+"/cluster.json", d+"/checked", d+"/uptime"
	put := func(p, s string) { os.WriteFile(p, []byte(s), 0o600) }
	put(procUptime, "90.12 300.00\n")
	for _, c := range []struct {
		state string
		want  bool
	}{{"", false}, {`{"role":"master"}`, false}, {`{"role":"slave"}`, true}} {
		put(clusterState, c.state)
		if got := waitsForMaster(); got != c.want {
			t.Errorf("%s: %v", c.state, got)
		}
	}
	put(procUptime, "1801.00 300.00\n")
	if waitsForMaster() {
		t.Error("still waits after 30 minutes")
	}
	put(procUptime, "90.12 300.00\n")
	put(returnChecked, "")
	if waitsForMaster() {
		t.Error("still waits after the master answered")
	}
}
