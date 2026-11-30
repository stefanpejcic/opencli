package sentinel

import "testing"

func TestMailQueueLimit(t *testing.T) {
	cases := map[string]int{
		"":        mailQueueDefault,
		"0":       0,
		"1":       1,
		"50":      50,
		"500":     500,
		"2000":    2000,
		"1000000": 1000000,
		// anything that isn't a plain count falls back, a typo must not turn the check off
		"00":       mailQueueDefault,
		"-1":       mailQueueDefault,
		"abc":      mailQueueDefault,
		"50 ":      mailQueueDefault,
		"12345678": mailQueueDefault,
	}
	for in, want := range cases {
		if got := mailQueueLimit(in); got != want {
			t.Errorf("mailQueueLimit(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestMailHoldDefaultsToYes(t *testing.T) {
	for in, want := range map[string]string{"": "yes", "yes": "yes", "no": "no", "maybe": "yes"} {
		if got := validateYesNo(in); got != want {
			t.Errorf("validateYesNo(%q) = %q, want %q", in, got, want)
		}
	}
}
