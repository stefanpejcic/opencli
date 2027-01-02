package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeMigrate puts stand-ins for podman, ssh and rsync first in PATH, every call ends up in the log
func fakeMigrate(t *testing.T, sshScript string) func() string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\necho \""+name+" $*\" >> "+log+"\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("sshpass", sshScript)
	write("podman", "")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return func() string { b, _ := os.ReadFile(log); return string(b) }
}

func TestMigrateAppliesPlans(t *testing.T) {
	log := fakeMigrate(t, "exit 0\n")
	m := &migration{host: "h", user: "root"}
	m.applyPlans()
	if got := log(); !strings.Contains(got, "plan-apply $id --all") || len(m.errors) != 0 {
		t.Fatalf("%v\n%s", m.errors, got)
	}
}

func TestMigrateReportsLimitsThatFailed(t *testing.T) {
	fakeMigrate(t, "echo '- Memory:     [WARN] Not applied: x'\n")
	m := &migration{host: "h", user: "root"}
	m.applyPlans()
	if len(m.errors) != 1 {
		t.Fatal(m.errors)
	}
}

func TestMigrateReportsDatabaseThatDidNotStart(t *testing.T) {
	fakeMigrate(t, "exit 1\n")
	m := &migration{host: "h", user: "root", databases: map[string][]string{"ana": {"mariadb"}}}
	m.copyDatabases("ana")
	m.copyDatabases("petar")
	if len(m.errors) != 1 || !strings.Contains(m.errors[0], "ana") {
		t.Fatal(m.errors)
	}
}

func TestMigrateMissingSoftwareOnlyWhenItsHere(t *testing.T) {
	log := fakeMigrate(t, "exit 1\n")
	m := &migration{host: "h", user: "root"}
	m.findMissingSoftware()
	if len(m.notes) != 0 || log() != "" {
		t.Fatal(m.notes, log())
	}
}

func TestMigrateTimezoneIsSafe(t *testing.T) {
	for v, want := range map[string]bool{"Europe/Belgrade": true, "Etc/GMT+1": true, "": false, "x; reboot": false} {
		if migrateTimezone.MatchString(v) != want {
			t.Errorf("%q", v)
		}
	}
}
