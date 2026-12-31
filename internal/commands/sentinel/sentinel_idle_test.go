package sentinel

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// idleAccount is an account old enough and without domains, each test changes one thing
func idleAccount(t *testing.T) (home, vhosts, caddy, suspended string) {
	t.Helper()
	root := t.TempDir()
	home = root + "/u1"
	vhosts = home + "/docker-data/volumes/u1_webserver_data/_data"
	caddy, suspended = root+"/domains", root+"/suspended"
	for _, d := range []string{vhosts, caddy, suspended} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put(t, home+"/.env", "WEB_SERVER=\"nginx\"\nHTTP_PORT=\"127.0.0.1:32776:80\"\nHTTPS_PORT=\"127.0.0.1:32777:443\"\n")
	put(t, home+"/crons.ini", "#[job-exec \"off\"]\n")
	put(t, caddy+"/other.example.com.conf", "reverse_proxy http://127.0.0.1:32780 {\n")
	put(t, caddy+"/panel.example.com.conf", "")
	oh, od, oa, on, ou := idleHomeDir, idleCaddyDirs, idleAge, idleDomains, idleCaddyUses
	t.Cleanup(func() { idleHomeDir, idleCaddyDirs, idleAge, idleDomains, idleCaddyUses = oh, od, oa, on, ou })
	idleHomeDir = root + "/"
	idleCaddyDirs = []string{caddy, suspended}
	idleAge = func(string) string { return "90000" }
	idleDomains = func(string) int { return 0 }
	idleCaddyUses = func() (map[string]bool, bool) { return caddyUses(idleCaddyDirs) }
	return
}

func put(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHasNoDomains(t *testing.T) {
	cases := map[string]struct {
		change func(home, vhosts, caddy, suspended string)
		want   bool
	}{
		"no domains":          {func(_, _, _, _ string) {}, true},
		"no crons.ini":        {func(h, _, _, _ string) { os.Remove(h + "/crons.ini") }, true},
		"no suspended folder": {func(_, _, _, s string) { os.Remove(s) }, true},
		"ols leftovers":       {func(_, v, _, _ string) { put(t, v+"/a.example.com.conf0", ""); put(t, v+"/a.example.com.conf.txt", "") }, true},
		"nginx default.conf":  {func(_, v, _, _ string) { put(t, v+"/default.conf", "") }, true},
		"new account":         {func(_, _, _, _ string) { idleAge = func(string) string { return "7200" } }, false},
		"unknown age":         {func(_, _, _, _ string) { idleAge = func(string) string { return "" } }, false},
		"in the database":     {func(_, _, _, _ string) { idleDomains = func(string) int { return 1 } }, false},
		"database down":       {func(_, _, _, _ string) { idleDomains = func(string) int { return -1 } }, false},
		"vhost file":          {func(_, v, _, _ string) { put(t, v+"/a.example.com.conf", "") }, false},
		"suspended vhost":     {func(_, v, _, _ string) { put(t, v+"/a.example.com.conf.suspended", "") }, false},
		"no vhost folder":     {func(_, v, _, _ string) { os.RemoveAll(v) }, false},
		"in caddy, http":      {func(_, _, c, _ string) { put(t, c+"/a.conf", "reverse_proxy http://127.0.0.1:32776 {") }, false},
		"in caddy, https":     {func(_, _, c, _ string) { put(t, c+"/a.conf", "reverse_proxy https://127.0.0.1:32777 {") }, false},
		"in caddy, socket": {func(_, _, c, _ string) {
			put(t, c+"/a.conf", "php_fastcgi unix//home/u1/sockets/php/php-fpm-8.5/www.sock")
		}, false},
		"suspended in caddy": {func(_, _, _, s string) { put(t, s+"/a.conf", "reverse_proxy http://127.0.0.1:32776 {") }, false},
		"no caddy folder":    {func(_, _, c, _ string) { os.RemoveAll(c) }, false},
		"unreadable caddy":   {func(_, _, c, _ string) { os.Mkdir(c+"/x.conf", 0o755) }, false},
		"active cron":        {func(h, _, _, _ string) { put(t, h+"/crons.ini", "[job-exec \"on\"]\n") }, false},
		"no .env":            {func(h, _, _, _ string) { os.Remove(h + "/.env") }, false},
		"no port":            {func(h, _, _, _ string) { put(t, h+"/.env", "WEB_SERVER=nginx\nHTTP_PORT=0:80\nHTTPS_PORT=0:443\n") }, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h, v, cd, s := idleAccount(t)
			c.change(h, v, cd, s)
			if got := hasNoDomains("u1"); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestIdleWebContainers(t *testing.T) {
	old, now := time.Now().Unix()-webIdleGrace-60, time.Now().Unix()-60
	list := fmt.Sprintf(`nginx running %d
apache running %d
varnish running %d
php-fpm-8.5 running %d
php-fpm-8.4 running %d
php-fpm-8.3 exited %d
php-fpm-8.5-old running %d
mariadb running %d
myapp running %d
php-fpm-8.2 running x
`, old, old, old, old, now, now, old, old, old)
	stop, running := idleWebContainers("nginx", list)
	if want := []string{"nginx", "varnish", "php-fpm-8.5", "php-fpm-8.3"}; !slices.Equal(stop, want) {
		t.Errorf("stop %v, want %v", stop, want)
	}
	if want := []string{"varnish", "nginx", "php-fpm-8.5"}; !slices.Equal(running, want) {
		t.Errorf("running %v, want %v", running, want)
	}
	if stop, running := idleWebContainers("nginx", ""); stop != nil || running != nil {
		t.Errorf("no list, got %v %v", stop, running)
	}
}

func TestLSBusy(t *testing.T) {
	quiet := "COMMAND\n/bin/bash /entrypoint.sh \nopenlitespeed (lshttpd - main) \nopenlitespeed (lscgid) \nopenlitespeed (lshttpd - #01) \nlsphp\nsleep 60 \n"
	if why := lsBusy(quiet); why != "" {
		t.Error(why)
	}
	for _, s := range []string{"", "COMMAND\n", quiet + "php /usr/local/bin/wp cron event run\n", quiet + "/usr/local/lsws/lsphp85/bin/php -r x\n", quiet + "lsphp:/var/www/html/a.php\n"} {
		if lsBusy(s) == "" {
			t.Errorf("not busy: %q", s)
		}
	}
}

// fakeIdlePodman answers ps, inspect and exec and writes down every stop
func fakeIdlePodman(t *testing.T, ps string) (stops func() string) {
	t.Helper()
	dir := t.TempDir()
	put(t, dir+"/ps", ps)
	put(t, dir+"/podman", `#!/bin/sh
case " $* " in
*" exec "*) echo "php-fpm: master process (/usr/local/etc/php-fpm.conf)" ;;
*" ps "*) cat `+dir+`/ps ;;
*" inspect "*) echo "2020-01-01 10:00:00.1 +0000 UTC" ;;
*" stop "*) for n; do :; done; echo "$n" >> `+dir+`/stops ;;
esac
`)
	os.Chmod(filepath.Join(dir, "podman"), 0o755)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return func() string {
		b, _ := os.ReadFile(dir + "/stops")
		return strings.Join(strings.Fields(string(b)), " ")
	}
}

func TestStopIdleWeb(t *testing.T) {
	old := time.Now().Unix() - webIdleGrace - 60
	list := fmt.Sprintf("nginx running %d\nphp-fpm-8.5 running %d\nmariadb running %d\n", old, old, old)
	r := &run{out: &strings.Builder{}}

	idleAccount(t)
	stops := fakeIdlePodman(t, list)
	if got := r.stopIdleWeb("u1", "/x"); !slices.Equal(got, []string{"nginx", "php-fpm-8.5"}) {
		t.Errorf("left stopped %v", got)
	}
	if got := stops(); got != "nginx php-fpm-8.5" {
		t.Errorf("stopped %q", got)
	}

	// domains-add runs while the webserver is being stopped, the sweep has to start it again
	stops = fakeIdlePodman(t, list)
	n := 0
	idleDomains = func(string) int {
		if n++; n > 2 {
			return 1
		}
		return 0
	}
	if got := r.stopIdleWeb("u1", "/x"); got != nil {
		t.Errorf("left stopped %v", got)
	}
	if got := stops(); got != "nginx" {
		t.Errorf("stopped %q", got)
	}
}
