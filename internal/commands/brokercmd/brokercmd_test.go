package brokercmd

import (
	"testing"

	"opencli/internal/broker"
)

// a refused command never gets to exec, the broker client turns 126 into the refusal
func TestExecRefuses(t *testing.T) {
	for _, a := range [][]string{{"--exec", "config", "update", "a", "b"}, {"--exec"}, {"--exec", "user-backup", "--account", "x", "--output", "/etc"}} {
		if code := run(a); code != broker.RefusedCode {
			t.Errorf("%q: code %d", a, code)
		}
	}
}

func TestCheckFlag(t *testing.T) {
	if run([]string{"--check", "domains-delete", "example.com"}) != 0 || run([]string{"--check", "config"}) != 1 {
		t.Error("--check gives the wrong answer")
	}
}
