package email

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// without the database the rules stay, an empty file would lift everyone's hourly limit
func TestRateLimitRulesStayWhenQueryFails(t *testing.T) {
	if os.Getenv("RL_CHILD") == "1" {
		rlRows("SELECT 1")
		os.Stdout.WriteString("went on")
		return
	}
	dir := t.TempDir()
	for _, n := range []string{"mysql", "mariadb"} {
		if err := os.WriteFile(dir+"/"+n, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c := exec.Command(os.Args[0], "-test.run=^TestRateLimitRulesStayWhenQueryFails$")
	c.Env = append(os.Environ(), "RL_CHILD=1", "PATH="+dir+":"+os.Getenv("PATH"))
	out, err := c.CombinedOutput()
	if err == nil || strings.Contains(string(out), "went on") {
		t.Fatalf("a failed query was taken for no accounts: %v\n%s", err, out)
	}
}
