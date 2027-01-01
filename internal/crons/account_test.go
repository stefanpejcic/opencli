package crons

import (
	"os"
	"strings"
	"testing"
)

const compose = `services:
  nginx:
    image: nginx
    depends_on:
      - mysql

  # runs the jobs
  cron:
    image: mcuadros/ofelia:latest
    environment:
      DOCKER_HOST: tcp://docker-proxy:2375
      TZ: "${CRON_ZONE:-Europe/Belgrade}"
      # a comment
    depends_on:
      docker-proxy:
        condition: service_started

  # the next one
  docker-proxy:
    image: tecnativa/docker-socket-proxy

networks:
  cron:
    driver: bridge
`

func TestRemoveService(t *testing.T) {
	// the network named cron makes it look used, so that account stays as it is
	if _, err := RemoveService(compose); err == nil {
		t.Error("a cron key that's left was ignored")
	}
	in := strings.Replace(compose, "  cron:\n    driver", "  www:\n    driver", 1)
	out, err := RemoveService(in)
	if err != nil {
		t.Fatal(err)
	}
	if HasService(out) || strings.Contains(out, "ofelia") || !strings.Contains(out, "  # the next one\n  docker-proxy:\n") || !strings.Contains(out, "\nnetworks:\n  www:") {
		t.Errorf("wrong file:\n%s", out)
	}
	if again, err := RemoveService(out); err != nil || again != out {
		t.Error("the second run changed something", err)
	}
	if _, err := RemoveService(strings.Replace(in, "- mysql", "- cron", 1)); err == nil {
		t.Error("nginx depends on cron and it was removed")
	}
	if HasService("networks:\n  cron:\n") {
		t.Error("a network isn't a service")
	}
	four := "services:\n    cron:\n        image: x\n    web:\n        image: y\n"
	if out, err := RemoveService(four); err != nil || out != "services:\n    web:\n        image: y\n" {
		t.Errorf("4 spaces: %v %q", err, out)
	}
}

func TestZone(t *testing.T) {
	for _, c := range []struct{ compose, env, want string }{
		{compose, "", "Europe/Belgrade"},
		{compose, "CRON_ZONE='Asia/Tokyo'\n", "Asia/Tokyo"},
		{"services:\n  cron:\n    environment:\n      - TZ=Europe/Paris\n", "", "Europe/Paris"},
		{"services:\n  cron:\n    image: x\n", "CRON_TZ=Europe/Paris", "UTC"},
		{"services:\n  web:\n    environment:\n      TZ: Asia/Tokyo\n", "CRON_TZ=\"Europe/Paris\"\n", "Europe/Paris"},
		{"services:\n  web:\n    image: x\n", "CRON_TZ=../../etc/passwd", "UTC"},
		{"services:\n  web:\n    image: x\n", "", "UTC"},
	} {
		if got := Zone(c.compose, c.env); got != c.want {
			t.Errorf("%q: %s, want %s", c.env, got, c.want)
		}
	}
}

func TestSchedulesInFile(t *testing.T) {
	in := "[job-exec \"a\"]\nschedule = 0 */5 * * * *\ncommand = echo schedule = 0 1 2 3 4 5\n\n#[job-exec \"b\"]\n#schedule = @every 30s\r\n"
	want := "[job-exec \"a\"]\nschedule = */5 * * * *\ncommand = echo schedule = 0 1 2 3 4 5\n\n#[job-exec \"b\"]\n#schedule = @every 1m\n"
	got := NormalizeFile(in)
	if got != want {
		t.Errorf("%q", got)
	}
	if NormalizeFile(got) != got {
		t.Error("the second run changed something")
	}
	if s := WithSeconds(got); !strings.Contains(s, "schedule = 0 */5 * * * *\n") || !strings.Contains(s, "#schedule = @every 1m") {
		t.Errorf("%q", s)
	}
}

func TestSetEnv(t *testing.T) {
	for in, want := range map[string]string{"A=1": "A=1\nTZ=\"x\"\n", "TZ=y\nA=1\n": "TZ=\"x\"\nA=1\n", "": "TZ=\"x\"\n"} {
		if got := SetEnv(in, "TZ", "x"); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestSameNameIsOneJob(t *testing.T) {
	j := Parse("[job-exec \"a\"]\ncommand = one\n[job-exec \"b\"]\ncommand = b\n[job-exec \"a\"]\ncommand = two\n")
	if len(j) != 2 || j[0].Command != "two" || j[1].Command != "b" {
		t.Errorf("%+v", j)
	}
}

func TestReadHomeRefusesLinks(t *testing.T) {
	d := t.TempDir()
	os.WriteFile(d+"/real", []byte("x"), 0o600)
	os.Symlink(d+"/real", d+"/link")
	if _, err := ReadHome(d + "/link"); err == nil {
		t.Error("a symlink was followed")
	}
	if s, err := ReadHome(d + "/real"); err != nil || s != "x" {
		t.Error(s, err)
	}
}

func TestUnsupported(t *testing.T) {
	ok := "[job-exec \"a\"]\nschedule = @daily\ncontainer = web\ncommand = x\nuser = root\nno-overlap\n#[job-local \"b\"]\n#environment = A=1\n"
	if l := Unsupported(ok); l != "" {
		t.Error(l)
	}
	for _, bad := range []string{"[global]\nsmtp-host = x\n", "[job-local \"b\"]\ncommand = x\n", "environment = A=1\n"} {
		if Unsupported(ok+bad) == "" {
			t.Errorf("%q passed", bad)
		}
	}
}
