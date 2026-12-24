package podman

import "testing"

func TestTurnedOff(t *testing.T) {
	for in, want := range map[string]bool{
		"false no":             true,
		"false no\n":           true,
		"true no":              false,
		"false always":         false,
		"false unless-stopped": false,
		"false ":               false,
		"":                     false,
	} {
		if got := turnedOff(in); got != want {
			t.Errorf("turnedOff(%q) = %v, want %v", in, got, want)
		}
	}
}
