package sh

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestReplacedHelper isn't a test, it's the running command in TestRunningCommandKeepsItsVersion
func TestReplacedHelper(t *testing.T) {
	switch os.Getenv("REPLACED_TEST") {
	case "":
		t.Skip("only runs as a child process")
	case "child":
		os.Stdout.WriteString("old")
		os.Exit(0)
	}
	if Replaced() {
		t.Fatal("nothing replaced it yet")
	}
	// same as opencli update, a new file renamed over the running one
	os.WriteFile(Self()+".new", []byte("#!/bin/sh\nprintf new\n"), 0o755)
	os.Rename(Self()+".new", Self())
	run := func() string {
		return Opencli("-test.run=^TestReplacedHelper$").Env("REPLACED_TEST=child").Str()
	}
	before := run()
	UseNewBinary = true
	os.Stdout.WriteString(before + " " + run())
	os.Exit(0)
}

func TestRunningCommandKeepsItsVersion(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "opencli")
	if out, err := exec.Command("cp", os.Args[0], bin).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	cmd := exec.Command(bin, "-test.run=^TestReplacedHelper$")
	cmd.Env = append(os.Environ(), "REPLACED_TEST=run")
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "old new" {
		t.Fatalf("%q %v", out, err)
	}
}
