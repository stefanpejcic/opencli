package webmail

import (
	"strings"
	"testing"
)

func TestCaddyBlock(t *testing.T) {
	if b := CaddyBlock("webmail.example.com"); !strings.Contains(b, "webmail.example.com {\n    tls {\n        on_demand\n    }\n    reverse_proxy localhost:8080\n}\n") {
		t.Errorf("no on_demand:\n%s", b)
	}
	if b := CaddyBlock("192.0.2.1"); strings.Contains(b, "tls") {
		t.Errorf("an IP can't get an on_demand certificate:\n%s", b)
	}
}

func TestAddCaddyTLS(t *testing.T) {
	old := func(site string) string {
		return "example.com {\n}\n\n" + caddyStart + "\n" + site + " {\n    reverse_proxy localhost:8080\n}\n" + caddyEnd + "\n\nother.example.com {\n}\n"
	}
	out, d := AddCaddyTLS(old("webmail.example.com"))
	if d != "webmail.example.com" || out != "example.com {\n}\n\n"+CaddyBlock("webmail.example.com")+"\nother.example.com {\n}\n" {
		t.Errorf("domain %q:\n%s", d, out)
	}
	for name, cf := range map[string]string{
		"second run": out,
		"unset":      old("webmail.example.net"),
		"ip":         old("192.0.2.1"),
		"with port":  old("webmail.example.com:8443"),
		"http only":  old("http://webmail.example.com"),
		"two names":  old("webmail.example.com, mail.example.com"),
		"own cert":   caddyStart + "\nwebmail.example.com {\n    reverse_proxy localhost:8080\n    tls /c.crt /c.key\n}\n" + caddyEnd + "\n",
		"no block":   "example.com {\n}\n",
		"no end":     caddyStart + "\nwebmail.example.com {\n}\n",
	} {
		if got, d := AddCaddyTLS(cf); got != cf || d != "" {
			t.Errorf("%s changed:\n%s", name, got)
		}
	}
}
