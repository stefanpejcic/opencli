package server

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCaddyRollOff(t *testing.T) {
	old := caddyDomainLog
	defer func() { caddyDomainLog = old }()
	caddyDomainLog = filepath.Join(t.TempDir(), "domain_log")
	if caddyRollOff() {
		t.Error("nothing to change without the file")
	}
	os.WriteFile(caddyDomainLog, []byte("(domain_log) {\n  log {\n    output file /x/{args[0]}/access.log {\n      roll_size 100MiB\n      roll_keep 5\n      roll_keep_for 720h\n    }\n    format json\n  }\n}\n"), 0o644)
	if !caddyRollOff() || caddyRollOff() {
		t.Error("expected a change the first time only")
	}
	got, _ := os.ReadFile(caddyDomainLog)
	if want := "(domain_log) {\n  log {\n    output file /x/{args[0]}/access.log {\n      roll_disabled\n    }\n    format json\n  }\n}\n"; string(got) != want {
		t.Errorf("got %s", got)
	}
}
