package useracct

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemoteUpLeavesRunningServices(t *testing.T) {
	d := t.TempDir()
	log := filepath.Join(d, "log")
	os.WriteFile(d+"/podman", []byte("#!/bin/bash\n[ \"$1\" = inspect ] && { [ \"$2\" = caddy ] && echo running || echo stopping; exit; }\necho \"podman $*\" >> "+log+"\nexit 1\n"), 0o755)
	os.WriteFile(d+"/podman-compose", []byte("#!/bin/bash\necho \"compose $*\" >> "+log+"\n"), 0o755)
	c := exec.Command("bash", "-c", remoteUp(d, "caddy:caddy", "openpanel_dns:bind9")+"echo done")
	c.Env = append(os.Environ(), "PATH="+d+":"+os.Getenv("PATH"))
	out, err := c.CombinedOutput()
	b, _ := os.ReadFile(log)
	if want := "podman start openpanel_dns\npodman rm -f --depend openpanel_dns\ncompose up -d --no-deps bind9\n"; err != nil || strings.TrimSpace(string(out)) != "done" || string(b) != want {
		t.Fatalf("%v %q %q", err, out, b)
	}
}
