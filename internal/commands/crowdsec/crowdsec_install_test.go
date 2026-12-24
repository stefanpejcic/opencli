package crowdsec

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHalfInstalled(t *testing.T) {
	for state, want := range map[string]bool{
		"":                                 false,
		"install ok installed":             false,
		"hold ok installed":                false,
		"deinstall ok config-files":        false,
		"unknown ok not-installed":         false,
		"install ok half-configured":       true,
		"install ok unpacked":              true,
		"install reinstreq half-installed": true,
	} {
		if got := halfInstalled(state); got != want {
			t.Errorf("halfInstalled(%q) = %v, want %v", state, got, want)
		}
	}
}

func TestDropEmptyCreds(t *testing.T) {
	dir := t.TempDir()
	empty, full, missing := filepath.Join(dir, "empty"), filepath.Join(dir, "full"), filepath.Join(dir, "missing")
	os.WriteFile(empty, nil, 0o600)
	os.WriteFile(full, []byte("login: x\n"), 0o600)
	dropEmptyCreds(empty, full, missing)
	if _, err := os.Stat(empty); err == nil {
		t.Error("the empty file should be gone")
	}
	if _, err := os.Stat(full); err != nil {
		t.Error("the file with credentials should stay")
	}
}
