package docker

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSentSinceLast(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "1004")
	t0 := time.Unix(1000, 0)

	// first sample since boot has nothing to compare with
	if n, secs := sentSinceLast(path, 500, t0); n != 500 || secs != 0 {
		t.Errorf("first: %d bytes over %vs", n, secs)
	}
	if n, secs := sentSinceLast(path, 4100, t0.Add(time.Hour)); n != 3600 || secs != 3600 {
		t.Errorf("second: %d bytes over %vs", n, secs)
	}
	// the filters were set up again, the count restarted below the last reading
	if n, secs := sentSinceLast(path, 70, t0.Add(2*time.Hour)); n != 70 || secs != 3600 {
		t.Errorf("after a reset: %d bytes over %vs", n, secs)
	}
	if n, secs := sentSinceLast(path, 70, t0.Add(3*time.Hour)); n != 0 || secs != 3600 {
		t.Errorf("idle hour: %d bytes over %vs", n, secs)
	}
}
