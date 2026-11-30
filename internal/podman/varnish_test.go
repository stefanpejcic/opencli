package podman

import (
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
