package text

import "testing"

func TestAtDomain(t *testing.T) {
	for l, want := range map[string]bool{
		"* x@site.co ( 1K / ~ )":            true,
		"* x@site.com ( 1K / ~ )":           false,
		"* x@site.co.uk ( 1K / ~ )":         false,
		"* x@site.com -> y@site.co":         true,
		"id=1; sender=~.+@site.co ;":        true,
		"sent by x@site.co.":                true,
		"* x@sub.site.co":                   false,
		"/^(.*)@site.co$/ x":                true,
		"* x@site-co ( 1K / ~ )":            false,
		"x@site.co|{SHA512-CRYPT}$6$a|1001": true,
	} {
		if got := AtDomain(l, "site.co"); got != want {
			t.Errorf("%q: %v", l, got)
		}
	}
}
