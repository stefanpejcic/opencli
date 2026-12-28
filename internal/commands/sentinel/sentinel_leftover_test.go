package sentinel

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// a fake podman with a leftover of every system container, the leftover has to go before compose creates the new one
func TestComposeUpRemovesLeftover(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	names := map[string]string{"caddy": "caddy", "bind9": "openpanel_dns", "openpanel_mysql": "openpanel_mysql", "openpanel_redis": "openpanel_redis", "phpmyadmin": "phpmyadmin", "clamav": "clamav", "openpanel": "openpanel"}
	ps := ""
	for _, c := range names {
		ps += "id-" + c + " " + c + " Storage\\n"
	}
	os.WriteFile(filepath.Join(dir, "podman"), []byte("#!/bin/sh\necho \"podman $*\" >> "+log+"\n[ \"$1\" = ps ] && printf '"+ps+"'\nexit 0\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "podman-compose"), []byte("#!/bin/sh\necho \"compose $*\" >> "+log+"\n"), 0o755)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for svc, c := range names {
		os.Remove(log)
		(&run{out: io.Discard}).composeUp(svc, 10)
		b, _ := os.ReadFile(log)
		got := string(b)
		rm, up := strings.Index(got, "podman rm --storage --force id-"+c+"\n"), strings.Index(got, "compose up -d "+svc+"\n")
		// compose itself runs in /root, a test without root doesn't get that far
		if rm < 0 || (up >= 0 && up < rm) {
			t.Errorf("%s: the leftover of %s was not removed first:\n%s", svc, c, got)
		}
	}
}
