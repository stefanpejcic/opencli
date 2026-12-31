package sentinel

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakePodman logs every call, ps -a prints dir/list or fails when dir/fail is there, inspect says what dir/live has for the name
func fakePodman(t *testing.T, list string) (dir, sock string, calls func() []string) {
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "list"), []byte(list), 0o644)
	os.WriteFile(filepath.Join(dir, "podman"), []byte(`#!/bin/sh
d=`+dir+`
echo "$*" >> $d/log
case "$1 $2" in
"ps -a") cat $d/list; [ ! -e $d/fail ] ;;
"ps --filter") cat $d/backup 2>/dev/null; [ ! -e $d/fail ] ;;
"exec "*) echo "php-fpm: master process" ;;
"inspect "*) case "$4" in
  "{{.State.Status}}") cat $d/live-$2 2>/dev/null ;;
  *OOMKilled*) echo "$(grep "^$2|" $d/list | cut -d'|' -f3)|false|no" ;;
  esac ;;
"start "*) echo running > $d/live-$(grep "^$2|" $d/list | cut -d'|' -f3) ;;
esac
`), 0o755)
	os.WriteFile(filepath.Join(dir, "podman-compose"), []byte("#!/bin/sh\necho \"compose $*\" >> "+dir+"/log\n"), 0o755)
	// a docker-backup on this machine must not change the result
	os.WriteFile(filepath.Join(dir, "pgrep"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	sock = filepath.Join(dir, "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return dir, sock, func() []string {
		b, _ := os.ReadFile(filepath.Join(dir, "log"))
		os.Remove(filepath.Join(dir, "log"))
		if len(b) == 0 {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
}

// sweepAccount does what startContainersForUser does after the plan
func sweepAccount(sock string, needed, unneeded []string) string {
	var out bytes.Buffer
	r, rr := &run{out: &out}, &restartResults{}
	list := listContainers(sock)
	r.startContainersForSocket(sock, "john", rr, strings.Join(unneeded, " "), list)
	r.startConditionalContainersForUser("john", sock, rr, needed, unneeded, list)
	return out.String()
}

func has(calls []string, call string) bool {
	for _, c := range calls {
		if c == call {
			return true
		}
	}
	return false
}

func TestSweepAsksPodmanOnce(t *testing.T) {
	_, sock, calls := fakePodman(t, "a1|running|nginx\na2|running|php-fpm-8.5\na3|running|mysql\na4|running|cron\na5|running|docker-proxy\na6|exited|backup\na7|exited|mariadb\n")
	sweepAccount(sock, []string{"docker-proxy", "cron", "mysql"}, []string{"backup", "mariadb", "php-fpm-8.1", "php-fpm-8.2"})
	if c := calls(); len(c) != 1 {
		t.Errorf("%d podman calls, want 1:\n%s", len(c), strings.Join(c, "\n"))
	}
}

func TestSweepListFailed(t *testing.T) {
	// a podman that dies halfway still printed part of the list
	dir, sock, calls := fakePodman(t, "a1|running|mariadb\na2|running|docker-proxy\na3|exited|nginx\n")
	os.WriteFile(filepath.Join(dir, "fail"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "live-mysql"), []byte("running\n"), 0o644)
	out := sweepAccount(sock, []string{"mysql"}, []string{"mariadb", "docker-proxy"})
	for _, c := range calls() {
		if strings.HasPrefix(c, "stop") || strings.HasPrefix(c, "start") || strings.HasPrefix(c, "compose") {
			t.Errorf("nothing may be stopped or started without a list, got %q", c)
		}
	}
	if !strings.Contains(out, "could not list the containers") {
		t.Errorf("the failed list isn't reported: %q", out)
	}
	if listContainers(sock) != nil {
		t.Error("a failed podman ps must give nil")
	}
}

func TestSweepEmptyListIsNotAFailure(t *testing.T) {
	_, sock, calls := fakePodman(t, "")
	if l := listContainers(sock); l == nil || len(l) != 0 {
		t.Fatalf("an account without containers gave %#v", l)
	}
	calls()
	// never created yet, compose itself runs in the account's home and that isn't there in a test
	if out := sweepAccount(sock, []string{"mysql"}, nil); !strings.Contains(out, "starting required container mysql") {
		t.Errorf("the needed service wasn't created: %q", out)
	}
}

func TestSweepStaleList(t *testing.T) {
	dir, sock, calls := fakePodman(t, "a1|exited|mysql\na2|running|docker-proxy\na3|exited|nginx\n")
	os.WriteFile(filepath.Join(dir, "backup"), []byte("backup-run-1\n"), 0o644)
	out := sweepAccount(sock, []string{"mysql"}, []string{"docker-proxy"})
	c := calls()
	if !has(c, "start a1") || !has(c, "start a3") {
		t.Errorf("the stopped containers weren't started: %q", c)
	}
	// the list says exited, but the sweep just started it
	if strings.Contains(out, "starting required container") {
		t.Errorf("mysql was started twice: %q", out)
	}
	// a backup that started after the list needs the proxy
	if has(c, "stop -t 30 docker-proxy") {
		t.Errorf("docker-proxy was stopped under a running backup: %q", c)
	}
	os.Remove(filepath.Join(dir, "backup"))
	sweepAccount(sock, nil, []string{"docker-proxy"})
	if c := calls(); !has(c, "stop -t 30 docker-proxy") {
		t.Errorf("docker-proxy without a backup wasn't stopped: %q", c)
	}
}
