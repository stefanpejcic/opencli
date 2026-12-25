package useracct

import (
	"strings"
	"testing"
)

func TestNotForeign(t *testing.T) {
	got := notForeign([]string{"a@mine.com", "b@Taken.com", "taken.com", "gone.com"}, map[string]bool{"taken.com": true})
	if strings.Join(got, " ") != "a@mine.com gone.com" {
		t.Fatal(got)
	}
}

func TestDeleteOnlyStripsSuspendedPrefix(t *testing.T) {
	for in, want := range map[string]string{"SUSPENDED_20260101000000_ana": "ana", "my_ana": "my_ana", "ana": "ana", "SUSPENDED_1_ana": "SUSPENDED_1_ana"} {
		if got := delSuspendedRe.ReplaceAllString(in, ""); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}
