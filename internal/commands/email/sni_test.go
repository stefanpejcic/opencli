package email

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"opencli/internal/hostcert"
)

const sniTestCaddyfile = `{
    on_demand_tls {
        ask      "http://localhost/check"
    }
}

# START HOSTNAME DOMAIN #
example.net {
    reverse_proxy localhost:2087
}

http://example.net {
    reverse_proxy localhost:2087
}
# END HOSTNAME DOMAIN #

# START WEBMAIL DOMAIN #
webmail.example.net {
    reverse_proxy localhost:8081
}
# END WEBMAIL DOMAIN #

# START PHPMYADMIN DOMAIN #
example.net:2053 {
    reverse_proxy localhost:8888
}
# END PHPMYADMIN DOMAIN #

import /etc/openpanel/caddy/domains/*
`

func TestSniSiteNames(t *testing.T) {
	got := sniSiteNames(sniTestCaddyfile)
	for _, want := range []string{"example.net", "webmail.example.net"} {
		if !got[want] {
			t.Errorf("%s missing from %v", want, got)
		}
	}
	// a substring of a site name isn't a site
	if got["mail.example.net"] {
		t.Errorf("mail.example.net counted as a site: %v", got)
	}
}

func TestSniUpstream(t *testing.T) {
	if u := sniUpstream(sniTestCaddyfile); u != "localhost:8081" {
		t.Errorf("upstream = %q", u)
	}
	if u := sniUpstream("example.net {\n}\n"); u != "localhost:8080" {
		t.Errorf("default upstream = %q", u)
	}
}

func TestSniBlock(t *testing.T) {
	b := sniBlock("example.com", []string{"mail.example.com", "webmail.example.com"}, "localhost:8080")
	if !strings.Contains(b, "mail.example.com, webmail.example.com {\n    reverse_proxy localhost:8080\n}\n") {
		t.Errorf("block:\n%s", b)
	}
}

func TestSniDovecotConf(t *testing.T) {
	e := []sniEntry{{"mail.example.com", hostcert.Cert{CertFile: "/c/mail.crt", KeyFile: "/c/mail.key"}}}
	v24 := sniDovecotConf(e, 204)
	if !strings.Contains(v24, "local_name mail.example.com {\n  ssl_server_cert_file = /c/mail.crt\n  ssl_server_key_file = /c/mail.key\n}") {
		t.Errorf("2.4:\n%s", v24)
	}
	v23 := sniDovecotConf(e, 203)
	if !strings.Contains(v23, "  ssl_cert = </c/mail.crt\n  ssl_key = </c/mail.key\n") {
		t.Errorf("2.3:\n%s", v23)
	}
}

func TestSniPostfixMap(t *testing.T) {
	e := []sniEntry{{"mail.example.com", hostcert.Cert{CertFile: "/c/mail.crt", KeyFile: "/c/mail.key"}}}
	if m := sniPostfixMap(e); m != "mail.example.com /c/mail.key /c/mail.crt\n" {
		t.Errorf("map = %q", m)
	}
}

func TestSniSetMainCF(t *testing.T) {
	f := filepath.Join(t.TempDir(), "postfix-main.cf")
	os.WriteFile(f, []byte("smtpd_recipient_restrictions = permit\n"), 0o644)
	sniSetMainCF(f, true)
	sniSetMainCF(f, true)
	got, _ := os.ReadFile(f)
	if strings.Count(string(got), sniMapSetting) != 1 || !strings.Contains(string(got), "smtpd_recipient_restrictions = permit") {
		t.Errorf("on:\n%s", got)
	}
	sniSetMainCF(f, false)
	got, _ = os.ReadFile(f)
	if string(got) != "smtpd_recipient_restrictions = permit\n" {
		t.Errorf("off:\n%q", got)
	}
}

func TestSniLookupAll(t *testing.T) {
	var hosts []string
	for i := range 50 {
		hosts = append(hosts, fmt.Sprintf("mail%d.example.com", i))
	}
	got := sniLookupAll(hosts, func(h string) sniDNS { return sniDNS(len(h) % 3) })
	for _, h := range hosts {
		if s, ok := got[h]; !ok || s != sniDNS(len(h)%3) {
			t.Errorf("%s: %v %v", h, s, ok)
		}
	}
}
