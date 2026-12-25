package user

import (
	"strings"
	"testing"
)

func TestBlockAddr(t *testing.T) {
	for in, want := range map[string]string{
		"11.22.33.44": "11.22.33.44", "124.64.23.9/24": "124.64.23.0/24", "2001:DB8::1": "2001:db8::1", "2001:db8::/32": "2001:db8::/32", "::ffff:1.2.3.4": "1.2.3.4",
		// Caddy refuses the whole config for these
		"01.2.3.4": "", "1.2.3.4/33": "", "300.1.1.1": "", "fe80::1%eth0": "", "1.2.3": "", "x": "",
		"0.0.0.0/0": "", "::/0": "",
	} {
		if got, ok := blockAddr(in); got != want || ok != (want != "") {
			t.Errorf("%s: %q %v", in, got, ok)
		}
	}
}

func TestBlockedIn(t *testing.T) {
	ips := []string{"1.2.3.4", "10.0.0.0/8", "2001:db8::1", "fd00::/8"}
	if got := blockedIn(blockRules(ips)); strings.Join(got, " ") != strings.Join(ips, " ") {
		t.Fatal(got)
	}
	if got := blockedIn("@blocked {\n    remote_ip 1.2.3.4\n    remote_ip 5.6.7.0/24\n}\n"); strings.Join(got, " ") != "1.2.3.4 5.6.7.0/24" {
		t.Fatal(got)
	}
}
