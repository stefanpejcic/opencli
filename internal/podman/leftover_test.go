package podman

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLeftoverID(t *testing.T) {
	ps := "049ba1e971ff caddy Storage\nf5c581ec9ed7 openpanel Up 4 days\naaaaaaaaaaaa caddy_standby Storage\n"
	for name, want := range map[string]string{"caddy": "049ba1e971ff", "openpanel": "", "caddy_standby": "aaaaaaaaaaaa", "redis": ""} {
		if got := leftoverID(ps, name); got != want {
			t.Errorf("leftoverID(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestClearStubs(t *testing.T) {
	d := t.TempDir()
	os.MkdirAll(filepath.Join(d, "etc/caddy"), 0o755)
	os.MkdirAll(filepath.Join(d, "data"), 0o755)
	os.WriteFile(filepath.Join(d, "etc/caddy/Caddyfile"), nil, 0o644)
	os.WriteFile(filepath.Join(d, "data/real"), []byte("x"), 0o644)

	if clearStubs(d, "overlay "+d+" overlay rw 0 0\n") {
		t.Fatal("a mounted dir was cleared")
	}
	if _, err := os.Stat(filepath.Join(d, "etc/caddy/Caddyfile")); err != nil {
		t.Fatal("a mounted dir was changed")
	}
	if !clearStubs(d, "") {
		t.Fatal("an unmounted dir was skipped")
	}
	if _, err := os.Stat(filepath.Join(d, "etc")); !os.IsNotExist(err) {
		t.Error("the empty stubs are still there")
	}
	if _, err := os.Stat(filepath.Join(d, "data/real")); err != nil {
		t.Error("a real file was deleted")
	}
}
