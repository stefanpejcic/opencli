package cli

import "testing"

func TestBadName(t *testing.T) {
	for _, a := range [][]string{
		{"domains-hsts", "example.com", "enable"}, {"domains-hsts", "пример.срб"}, {"domains-hsts", "xn--e1afmkfd.xn--90a3ac"}, {"domains-hsts"}, {"domains-ssl", "--notify"},
		{"domains-update_ns", "--all", "-y"}, {"websites-pagespeed", "-all"}, {"websites-update", "example.com/blog"}, {"domains-test", "example.com/shop", "5"},
		{"user-suspend", "john", "-y"}, {"user-delete", "SUSPENDED_20261226101010_john"}, {"websites-scan", "-all"}, {"domains-dns", "config", "x/y"}, {"domains-dns", "show", "example.com"},
		{"waf", "status"}, {"waf", "domain", "example.com", "off"}, {"domains-cloudflare", "enable", "a.com", "b.com", "-y"}, {"user-password", "john", "../x\n"}, {"config", "get", "../x"},
	} {
		if msg := BadName(a[0], a[1:]); msg != "" {
			t.Errorf("%q: %s", a, msg)
		}
	}
	for _, a := range [][]string{
		{"domains-hsts", "../../x", "enable"}, {"domains-varnish", "/etc/x", "on"}, {"domains-whoowns", "a.com\nb.com"}, {"domains-whoowns", "a.com'"}, {"domains-whoowns", "$(id)"}, {"domains-ssl", "a b.com"},
		{"waf", "domain", "../../x", "disable"}, {"waf", "user", "..", "disable"}, {"websites-scan", ".."}, {"websites-scan", "."}, {"user-daily_summary", "a/b"}, {"user-suspend", "a b"},
		{"domains-dns", "delete", "../x"}, {"domains-cloudflare", "enable", "a.com", "../x"}, {"email-sni", "remove", "*"}, {"php-domain", "a..com"},
	} {
		if BadName(a[0], a[1:]) == "" {
			t.Errorf("%q should be refused", a)
		}
	}
}
