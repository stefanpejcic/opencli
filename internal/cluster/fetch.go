package cluster

import (
	"os"
	"time"

	"opencli/internal/sh"
)

// MasterFetch gets url through the master, which keeps one copy for all its slaves; ok is false when this isn't a slave or the master can't help,
// found is false when the master says there is no such file
func MasterFetch(url string, timeout time.Duration) (body []byte, found, ok bool) {
	bin := SlaveBin()
	if bin == "" {
		return nil, false, false
	}
	f, err := os.CreateTemp("", "openpanel-lookup-")
	if err != nil {
		return nil, false, false
	}
	f.Close()
	defer os.Remove(f.Name())
	switch sh.Code(sh.C(bin, "cluster-image", "file", url, f.Name()).Timeout(timeout).Quiet().Run()) {
	case 0:
		b, err := os.ReadFile(f.Name())
		return b, err == nil, err == nil
	case 4:
		return nil, false, true
	}
	os.Remove(f.Name() + ".part")
	return nil, false, false
}
