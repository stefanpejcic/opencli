package server

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestMariadbNewer(t *testing.T) {
	v := func(s string) string { return "mariadbd  Ver " + s + "-MariaDB-ubu2404 for debian-linux-gnu" }
	for _, c := range []struct {
		a, b string
		want bool
	}{{v("11.4.14"), v("10.7.3"), true}, {v("10.7.3"), v("11.4.14"), false}, {v("11.4.14"), v("11.4.2"), false}, {v("10.11.1"), v("10.7.3"), true}, {"", v("10.7.3"), false}} {
		if got := mariadbNewer(c.a, c.b); got != c.want {
			t.Errorf("%s %s %v", c.a, c.b, got)
		}
	}
}

func TestDestinationKeepsItsMysqlImage(t *testing.T) {
	d := t.TempDir()
	in := func(s string) string { return strings.ReplaceAll(s, "/root/", d+"/") }
	run := func(s string) string {
		out, err := exec.Command("bash", "-c", in(s)).CombinedOutput()
		if err != nil {
			t.Fatal(err, string(out))
		}
		return string(out)
	}
	write := func(image, env string) {
		os.WriteFile(d+"/docker-compose.yml", []byte("services:\n  openpanel_mysql:\n    # note\n    image: "+image+"\n    restart: always\n  redis:\n    image: redis:8\n"), 0o644)
		os.WriteFile(d+"/.env", []byte(env), 0o600)
	}
	write("mariadb:${MARIADB_VERSION:-11.4}", "A=1\nMARIADB_VERSION=11.8\n")
	saved := run(migrateMysqlImage)
	write("mariadb:10-focal", "B=2\nMARIADB_VERSION=10.7\n")
	run(keepMysqlImage(saved))
	c, _ := os.ReadFile(d + "/docker-compose.yml")
	e, _ := os.ReadFile(d + "/.env")
	if s := string(c); !strings.Contains(s, "    image: mariadb:${MARIADB_VERSION:-11.4}\n    restart") || !strings.Contains(s, "image: redis:8") || strings.Contains(s, "focal") {
		t.Fatal(s)
	}
	if string(e) != "B=2\nMARIADB_VERSION=11.8\n" {
		t.Fatalf("%q", e)
	}
	if keepMysqlImage("") != "" {
		t.Fatal("nothing saved, nothing to put back")
	}
}
