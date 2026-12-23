package tenantfs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLockSockets(t *testing.T) {
	d := filepath.Join(t.TempDir(), "sockets")
	os.Mkdir(d, 0o755)
	os.Chmod(d, 0o777)
	if !lockSockets(d) {
		t.Fatal("not locked")
	}
	if st, _ := os.Stat(d); st.Mode().Perm() != 0o755 {
		t.Errorf("mode %o", st.Mode().Perm())
	}
	// an account can put a link in place of its folder, root must not chmod what it points to
	target, link := t.TempDir(), filepath.Join(t.TempDir(), "sockets")
	os.Chmod(target, 0o777)
	os.Symlink(target, link)
	if lockSockets(link) {
		t.Error("followed a link")
	}
	if st, _ := os.Stat(target); st.Mode().Perm() != 0o777 {
		t.Errorf("link target changed to %o", st.Mode().Perm())
	}
}
