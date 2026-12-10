package email

import "testing"

func TestSrvValidFQDN(t *testing.T) {
	cases := map[string]string{
		"server.example.com":    "server.example.com",
		"Mail.Example.COM.":     "mail.example.com",
		" host-1.provider.net ": "host-1.provider.net",
		"vps123":                "",
		"localhost":             "",
		"localhost.localdomain": "",
		"server.local":          "",
		"box.lan":               "",
		"srv.internal":          "",
		"185.7.32.112":          "",
		"bad_name.example.com":  "",
		"-dash.example.com":     "",
		"":                      "",
	}
	for in, want := range cases {
		if got := srvValidFQDN(in); got != want {
			t.Errorf("srvValidFQDN(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSrvReplaceHostnameFallback(t *testing.T) {
	in := "services:\n  mailserver:\n    hostname: \"${OVERRIDE_HOSTNAME:-local.host}\"\n"
	want := "services:\n  mailserver:\n    hostname: \"${OVERRIDE_HOSTNAME:-server.example.com}\"\n"
	if got := srvReplaceHostnameFallback(in, "server.example.com"); got != want {
		t.Fatalf("got %q", got)
	}
	// a template that already changed is left alone
	if got := srvReplaceHostnameFallback(want, "other.example.com"); got != want {
		t.Fatalf("changed twice: %q", got)
	}
}
