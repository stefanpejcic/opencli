package email

import "testing"

// a mailbox name made of dots is a valid address, but its folder is the one of all domains, or the whole server
func TestMailDirStaysInTheDomain(t *testing.T) {
	for in, want := range map[string]string{
		"info@example.com": "/var/mail/example.com/info", "a.b@sub.example.com": "/var/mail/sub.example.com/a.b",
		"..@example.com": "", ".@example.com": "", "..": "", "": "", "x": "", "../..@example.com": "", "a/../../b@example.com": "",
		"a@../etc.com": "", "a@..example.com": "", "a@.example.com": "", "a@b@example.com": "",
	} {
		if got := suMailDir(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
