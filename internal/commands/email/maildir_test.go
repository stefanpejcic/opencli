package email

import "testing"

// a mailbox name made of dots is a valid address, but its folder is the one of all domains, or the whole server
func TestMailDirStaysInTheDomain(t *testing.T) {
	for in, want := range map[string]string{
		"info@example.com": "/var/mail/example.com/info", "a.b@sub.example.com": "/var/mail/sub.example.com/a.b",
		"info@example.xn--90a3ac": "/var/mail/example.xn--90a3ac/info", "o'neil@example.com": "/var/mail/example.com/o'neil", "a@-": "/var/mail/-/a",
		"..@example.com": "", ".@example.com": "", "..": "", "": "", "x": "", "../..@example.com": "", "a/../../b@example.com": "",
		"a@../etc.com": "", "a@..example.com": "", "a@.example.com": "", "a@b@example.com": "",
	} {
		if got := suMailDir(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestBadAddressesStopBeforeTheMailServer(t *testing.T) {
	for _, c := range []struct {
		args []string
		bad  string
	}{
		{[]string{"email", "del", "-y", "info@example.com"}, ""}, {[]string{"email", "del", "-y", "info@example.com", ".."}, ".."},
		{[]string{"email", "del", "-y", "..@example.com"}, "..@example.com"}, {[]string{"email", "del", "..@example.com"}, "..@example.com"},
		{[]string{"email", "del", "-n", "..@example.com"}, ""}, {[]string{"email", "del", "-y", ""}, "(empty)"},
		{[]string{"email", "add", "..@example.com", "pass"}, "..@example.com"}, {[]string{"email", "add", "a@example.com", ".."}, ""},
		{[]string{"email", "list"}, ""}, {[]string{"quota", "set", "a@example.com", "1G"}, ""},
	} {
		if got := suBadAddress(c.args); got != c.bad {
			t.Errorf("%q: got %q, want %q", c.args, got, c.bad)
		}
	}
}
