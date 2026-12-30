package podman

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCopyLinkedBackupEnv(t *testing.T) {
	root := t.TempDir()
	orig := defaultBackupEnv
	defaultBackupEnv = filepath.Join(root, "default.env")
	t.Cleanup(func() { defaultBackupEnv = orig })
	other := filepath.Join(root, "other.env")
	os.WriteFile(defaultBackupEnv, []byte("A=1\n"), 0o600)
	os.WriteFile(other, []byte("B=2\n"), 0o600)

	for name, c := range map[string]struct {
		target string
		copied bool
	}{"default": {defaultBackupEnv, true}, "elsewhere": {other, false}} {
		home := filepath.Join(root, name)
		os.Mkdir(home, 0o755)
		path := filepath.Join(home, "backup.env")
		os.Symlink(c.target, path)
		copyLinkedBackupEnv(home, os.Getgid())
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().IsRegular(); got != c.copied {
			t.Errorf("%s: copied=%v, want %v", name, got, c.copied)
		}
		if c.copied {
			if b, _ := os.ReadFile(path); string(b) != "A=1\n" || fi.Mode().Perm() != 0o640 {
				t.Errorf("%s: %q %v", name, b, fi.Mode().Perm())
			}
		}
		if left, _ := filepath.Glob(filepath.Join(home, ".backup.env-*")); len(left) != 0 {
			t.Errorf("temp files left: %v", left)
		}
	}
}
