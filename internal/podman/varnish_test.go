package podman

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVarnishComposeUserRoot(t *testing.T) {
	two := "services:\n  nginx:\n    depends_on:\n      - varnish\n  varnish:\n    image: varnish:${VARNISH_VERSION:-stable}\n    container_name: varnish\n  cron:\n    image: x\n"
	out, ok := varnishComposeUserRoot(two)
	if !ok || !strings.Contains(out, "    image: varnish:${VARNISH_VERSION:-stable}\n    user: root\n    container_name: varnish") {
		t.Fatalf("2-space file not patched:\n%s", out)
	}
	if _, again := varnishComposeUserRoot(out); again {
		t.Fatal("patched twice")
	}

	four := "services:\n    varnish:\n        command:\n            - -n\n        container_name: varnish\n        image: varnish:${VARNISH_VERSION:-stable}\n        networks:\n            - www\n"
	out, ok = varnishComposeUserRoot(four)
	if !ok || !strings.Contains(out, "        image: varnish:${VARNISH_VERSION:-stable}\n        user: root\n        networks:") {
		t.Fatalf("4-space file not patched:\n%s", out)
	}

	custom := "services:\n  varnish:\n    image: varnish:7\n    user: \"1000\"\n"
	if _, ok := varnishComposeUserRoot(custom); ok {
		t.Fatal("an existing user: was overridden")
	}
	if _, ok := varnishComposeUserRoot("services:\n  nginx:\n    image: nginx\n"); ok {
		t.Fatal("added to a file without varnish")
	}
}

func TestVclMiss(t *testing.T) {
	in := "sub vcl_hit {\n    return (miss);  # Use \"miss\" instead of \"fetch\"\n}\n"
	out := vclMiss.ReplaceAllString(in, "return (pass);")
	if out != "sub vcl_hit {\n    return (pass);\n}\n" {
		t.Fatalf("got %q", out)
	}
}

func TestFixInPlaceSymlinkAndHardlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	os.WriteFile(target, []byte("return (miss);\n"), 0o644)
	link := filepath.Join(dir, "default.vcl")
	os.Symlink(target, link)
	fix := func(s string) (string, bool) { return strings.ReplaceAll(s, "miss", "pass"), true }
	if fixInPlace(link, fix) {
		t.Fatal("followed a symlink")
	}
	hard := filepath.Join(dir, "hard.vcl")
	os.Link(target, hard)
	if fixInPlace(hard, fix) {
		t.Fatal("wrote through a hard link")
	}
	if b, _ := os.ReadFile(target); string(b) != "return (miss);\n" {
		t.Fatalf("target changed: %q", b)
	}
	os.Remove(hard)
	reg := filepath.Join(dir, "regular.vcl")
	os.WriteFile(reg, []byte("    return (miss);  # old\nend\n"), 0o640)
	before, _ := os.Stat(reg)
	if !fixInPlace(reg, fix) {
		t.Fatal("regular file not fixed")
	}
	after, _ := os.Stat(reg)
	if b, _ := os.ReadFile(reg); string(b) != "    return (pass);  # old\nend\n" || !os.SameFile(before, after) || after.Mode() != before.Mode() {
		t.Fatalf("bad in-place write: %q", b)
	}
}
