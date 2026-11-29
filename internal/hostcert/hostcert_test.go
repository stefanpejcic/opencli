package hostcert

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFind(t *testing.T) {
	orig := Dir
	Dir = t.TempDir()
	t.Cleanup(func() { Dir = orig })
	h := "panel.example.com"
	le := filepath.Join(Dir, "acme-v02.api.letsencrypt.org-directory", h)
	custom := filepath.Join(Dir, "custom", h)

	if Has(h) || Has("") {
		t.Fatal("no cert expected yet")
	}

	write(t, filepath.Join(le, h+".crt"))
	if Has(h) {
		t.Fatal("cert without key must not count")
	}
	write(t, filepath.Join(le, h+".key"))
	if c, ok := Find(h); !ok || c.Kind != "letsencrypt" || c.CertFile != filepath.Join(le, h+".crt") {
		t.Fatalf("want letsencrypt, got %+v %v", c, ok)
	}

	// the custom dir holding only one file must not hide the Let's Encrypt cert
	write(t, filepath.Join(custom, "fullchain.pem"))
	if c, _ := Find(h); c.Kind != "letsencrypt" {
		t.Fatalf("half a custom pair must fall through to letsencrypt, got %+v", c)
	}

	// what opencli domains-ssl custom and OpenAdmin write
	write(t, filepath.Join(custom, "key.pem"))
	if c, _ := Find(h); c.Kind != "custom" || c.CertFile != filepath.Join(custom, "fullchain.pem") || c.KeyFile != filepath.Join(custom, "key.pem") {
		t.Fatalf("want custom fullchain.pem, got %+v", c)
	}
}

func TestFindLegacyCustomNames(t *testing.T) {
	orig := Dir
	Dir = t.TempDir()
	t.Cleanup(func() { Dir = orig })
	h := "panel.example.com"
	custom := filepath.Join(Dir, "custom", h)
	write(t, filepath.Join(custom, h+".crt"))
	write(t, filepath.Join(custom, h+".key"))
	if c, ok := Find(h); !ok || c.Kind != "custom" || c.CertFile != filepath.Join(custom, h+".crt") {
		t.Fatalf("want legacy custom pair, got %+v %v", c, ok)
	}
}
