package fsagent

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func tgz(t *testing.T, files map[string]string) *os.File {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return tmpFile(t, buf.Bytes())
}

func tmpFile(t *testing.T, b []byte) *os.File {
	p := filepath.Join(t.TempDir(), "a")
	os.WriteFile(p, b, 0o644)
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// every extract ends its connection, so each one gets a fresh agent
func extractOnce(t *testing.T, r Request, f *os.File) (Response, string) {
	c, home := start(t)
	r.Path = home + r.Path
	resp, _ := call(t, c, r, int(f.Fd()))
	return resp, home
}

func TestExtract(t *testing.T) {
	resp, home := extractOnce(t, Request{Op: "extract", Path: "/site", Argv: []string{"tgz"}, Flag: 1}, tgz(t, map[string]string{"wordpress/index.php": "<?php", "wordpress/wp-includes/a.php": "a"}))
	if resp.Errno != 0 || resp.N != 6 {
		t.Fatalf("extract: %+v", resp)
	}
	if b, err := os.ReadFile(home + "/site/wp-includes/a.php"); err != nil || string(b) != "a" {
		t.Fatalf("file %q %v", b, err)
	}

	resp, home = extractOnce(t, Request{Op: "extract", Path: "/site", Argv: []string{"tgz"}}, tgz(t, map[string]string{"../evil": "x"}))
	if resp.Errno == 0 {
		t.Fatal("a ../ member was extracted")
	}
	if _, err := os.Stat(filepath.Dir(home) + "/evil"); err == nil {
		t.Fatal("wrote outside the destination")
	}

	resp, _ = extractOnce(t, Request{Op: "extract", Path: "/site", Argv: []string{"tgz"}, Max: 3}, tgz(t, map[string]string{"big": "0123456789"}))
	if resp.Errno != int(syscall.EFBIG) {
		t.Fatalf("size cap: %+v", resp)
	}

	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	w, _ := zw.Create("x/y.txt")
	w.Write([]byte("zip"))
	zw.Close()
	resp, home = extractOnce(t, Request{Op: "extract", Path: "/z", Argv: []string{"zip"}}, tmpFile(t, zb.Bytes()))
	if b, err := os.ReadFile(home + "/z/x/y.txt"); resp.Errno != 0 || err != nil || string(b) != "zip" {
		t.Fatalf("zip: %+v %q %v", resp, b, err)
	}
}
