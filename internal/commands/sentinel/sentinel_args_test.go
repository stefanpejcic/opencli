package sentinel

import (
	"slices"
	"testing"
)

func TestJoinValues(t *testing.T) {
	got := joinValues([]string{"--action=user_password", "--title", "Password changed", "--message", "For 'x'.", "--severity=info", "--no-send", "--details"})
	want := []string{"--action=user_password", "--title=Password changed", "--message=For 'x'.", "--severity=info", "--no-send", "--details"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}
