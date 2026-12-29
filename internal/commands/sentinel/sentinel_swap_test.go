package sentinel

import (
	"os"
	"path/filepath"
	"testing"
)

// swapon -a would skip swap that isn't in fstab, so only what was on may be turned back on
func TestCycleSwap(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	os.WriteFile(filepath.Join(dir, "swapoff"), []byte("#!/bin/sh\necho \"swapoff $*\" >> "+calls+"\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "swapon"), []byte(`#!/bin/sh
case "$1" in --show*) printf '/swapfile  -2\n/dev/zram0 100\n'; exit 0;; esac
echo "swapon $*" >> `+calls+`
if [ "$1" = "/swapfile" ] && [ -n "$SWAPON_FAIL" ]; then echo "swapon: /swapfile: read swap header failed" >&2; exit 255; fi
exit 0
`), 0o755)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if msg := cycleSwap(); msg != "" {
		t.Fatalf("unexpected error %q", msg)
	}
	got, _ := os.ReadFile(calls)
	if want := "swapoff /dev/zram0\nswapon -p 100 /dev/zram0\nswapoff /swapfile\nswapon /swapfile\n"; string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	t.Setenv("SWAPON_FAIL", "1")
	if msg := cycleSwap(); msg != "swapon: /swapfile: read swap header failed" {
		t.Fatalf("got %q", msg)
	}
}
