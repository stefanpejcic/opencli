package useracct

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"opencli/internal/dbcopy"
	"opencli/internal/sh"
)

const testVhost = `http://a.com, http://www.a.com {
  route {
    # reverse_proxy http://127.0.0.1:1 {
    reverse_proxy http://127.0.0.1:8001 {
      lb_try_duration 15s
      header_up Host {host}
    }
  }
}

https://a.com, https://www.a.com {
  route {
    reverse_proxy @mcp http://127.0.0.1:2083
    reverse_proxy https://127.0.0.1:8002 {
      transport http {
        tls_insecure_skip_verify
      }
      header_up Host {host}
    }
  }
  tls {
    on_demand
  }
}
`

func TestForwardVhost(t *testing.T) {
	var seen []string
	got := forwardVhost(testVhost, func(site, scheme, port string) string {
		seen = append(seen, site+scheme+port)
		return "9.9.9.9:" + site
	})
	if strings.Join(seen, " ") != "httphttp8001 httpshttps8002" {
		t.Fatalf("got %v", seen)
	}
	if strings.Contains(got, "8002") || !strings.Contains(got, "tls_server_name {host}") || !strings.Contains(got, "@mcp http://127.0.0.1:2083") || !strings.HasSuffix(got, "on_demand\n  }\n}\n") {
		t.Fatalf("got %s", got)
	}
	// varnish gets plain http from caddy, the other server has to be asked over https or the site redirects forever
	varnish := forwardVhost("https://a.com {\n  reverse_proxy http://127.0.0.1:8001\n}\n", func(site, scheme, _ string) string { return scheme + "-was" })
	if !strings.Contains(varnish, "reverse_proxy https://http-was {") {
		t.Fatalf("got %s", varnish)
	}
}

func TestHolderKeepsRequestsUntilReleased(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fmt.Fprint(w, r.Method, " ", string(b))
	}))
	defer srv.Close()
	h := newHolder()
	defer h.close()
	a, err := h.addr("http", "http", "80")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := h.addr("http", "http", "80"); a != b {
		t.Fatal("one listener per upstream")
	}
	res := make(chan string, 5)
	for range 5 {
		go func() {
			r, err := http.Post("http://"+a, "text/plain", strings.NewReader("order"))
			if err != nil {
				res <- err.Error()
				return
			}
			b, _ := io.ReadAll(r.Body)
			res <- string(b)
		}()
	}
	select {
	case r := <-res:
		t.Fatal("didn't wait", r)
	case <-time.After(300 * time.Millisecond):
	}
	h.release(func(string) string { return strings.TrimPrefix(srv.URL, "http://") })
	for range 5 {
		if r := <-res; r != "POST order" {
			t.Fatalf("got %q", r)
		}
	}
}

func TestCutoverFile(t *testing.T) {
	mailStateDir = t.TempDir()
	c := trCutover{[]string{"a.com", "b.com"}, []string{"php"}, nil}
	if err := c.save("bob"); err != nil {
		t.Fatal(err)
	}
	if got, ok := loadCutover("bob"); !ok || strings.Join(got.domains, ",") != "a.com,b.com" || len(got.paused) != 1 || len(got.stopped) != 0 {
		t.Fatalf("got %+v", got)
	}
	if _, ok := loadCutover("alice"); ok {
		t.Fatal("no file")
	}
}

func TestPipeDumpNeedsAWholeDump(t *testing.T) {
	out := t.TempDir() + "/x"
	to := func() *sh.Cmd { return sh.C("sh", "-c", "cat > "+out) }
	if _, err := dbcopy.Pipe(sh.C("sh", "-c", "echo data; echo '-- Dump completed on x'"), to()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); !strings.HasPrefix(string(b), "data\n") {
		t.Fatalf("got %q", b)
	}
	for name, from := range map[string]string{"cut off": "echo data", "failed": "echo '-- Dump completed'; exit 2"} {
		if _, err := dbcopy.Pipe(sh.C("sh", "-c", from), to()); err == nil {
			t.Fatal(name)
		}
	}
	if _, err := dbcopy.Pipe(sh.C("sh", "-c", "yes | head -c 9000000; echo '-- Dump completed'"), sh.C("sh", "-c", "echo no such db >&2; exit 1")); err == nil || !strings.Contains(err.Error(), "no such db") {
		t.Fatalf("got %v", err)
	}
}

// the real caddy on both sides, needs caddy and curl
func TestForwardThroughCaddy(t *testing.T) {
	if _, err := exec.LookPath("caddy"); err != nil {
		t.Skip("no caddy")
	}
	// without it the kernel resets connections waiting on the old caddy listener at a reload, servers get it from 90-openpanel.conf
	const migrate = "/proc/sys/net/ipv4/tcp_migrate_req"
	if v, _ := os.ReadFile(migrate); strings.TrimSpace(string(v)) != "1" {
		if os.WriteFile(migrate, []byte("1"), 0o644) != nil {
			t.Skip("needs net.ipv4.tcp_migrate_req=1")
		}
		t.Cleanup(func() { os.WriteFile(migrate, v, 0o644) })
	}
	port := func() string {
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		defer l.Close()
		_, p, _ := net.SplitHostPort(l.Addr().String())
		return p
	}
	site := func(who string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			fmt.Fprint(w, who, " ", r.Host, " ", string(b))
		}))
		t.Cleanup(s.Close)
		return s.URL[strings.LastIndexByte(s.URL, ':')+1:]
	}
	dir := t.TempDir()
	oldP, newP, srcP, dstP, srcA, dstA, http1, http2 := site("old"), site("new"), port(), port(), port(), port(), port(), port()
	vhost := func(up string) string { return "https://a.test {\n  reverse_proxy http://127.0.0.1:" + up + "\n}\n" }
	global := func(admin, h, s string) string {
		return "{\n admin localhost:" + admin + "\n http_port " + h + "\n https_port " + s + "\n auto_https disable_redirects\n local_certs\n skip_install_trust\n}\n"
	}
	run := func(name, body string) string {
		f := dir + "/" + name
		os.WriteFile(f, []byte(body), 0o644)
		c := exec.Command("caddy", "run", "--config", f, "--adapter", "caddyfile")
		c.Env = append(os.Environ(), "HOME="+dir+"/h"+name, "XDG_DATA_HOME="+dir+"/h"+name)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		return f
	}
	run("dst", global(dstA, http2, dstP)+vhost(newP))
	src := run("src", global(srcA, http1, srcP)+vhost(oldP))
	time.Sleep(3 * time.Second)
	reload := func(v string) {
		os.WriteFile(src, []byte(global(srcA, http1, srcP)+v), 0o644)
		if out, err := exec.Command("caddy", "reload", "--config", src, "--adapter", "caddyfile", "--address", "localhost:"+srcA).CombinedOutput(); err != nil {
			t.Fatalf("%s %s", err, out)
		}
	}
	// posts all the time, like a busy shop, not one may fail
	stop, bad, seen := make(chan struct{}), make(chan string, 1000), make(chan string, 100000)
	for range 4 {
		go func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				out, err := exec.Command("curl", "--noproxy", "*", "-sk", "-m", "40", "-w", "|%{http_code}", "-d", fmt.Sprint("order", i), "--resolve", "a.test:"+srcP+":127.0.0.1", "https://a.test:"+srcP+"/").Output()
				if err != nil || !strings.HasSuffix(string(out), fmt.Sprint(" order", i, "|200")) {
					bad <- fmt.Sprint(err, " ", string(out))
				}
				seen <- string(out[:min(3, len(out))])
			}
		}()
	}
	time.Sleep(time.Second)
	h := newHolder()
	defer h.close()
	reload(forwardVhost(vhost(oldP), func(a, b, c string) string { x, _ := h.addr(a, b, c); return x }))
	time.Sleep(12 * time.Second) // longer than caddy's own tls timeout
	h.release(func(string) string { return "127.0.0.1:" + dstP })
	reload(forwardVhost(vhost(oldP), func(string, string, string) string { return "127.0.0.1:" + dstP }))
	time.Sleep(time.Second)
	close(stop)
	time.Sleep(300 * time.Millisecond)
	if len(bad) > 0 {
		t.Fatalf("%d of %d failed, first: %s", len(bad), len(seen), <-bad)
	}
	n := map[string]int{}
	for len(seen) > 0 {
		n[<-seen]++
	}
	if n["old"] == 0 || n["new"] == 0 {
		t.Fatalf("got %v", n)
	}
	t.Logf("%v, none failed", n)
}

// two real servers, one is written to all the time while it's copied
func TestDumpOfABusyDatabase(t *testing.T) {
	if _, err := exec.LookPath("mariadb-install-db"); err != nil || os.Getuid() != 0 {
		t.Skip("no mariadb")
	}
	// only what the image has, postgres tools on this machine would win otherwise
	bin := t.TempDir()
	for _, c := range []string{"sh", "seq", "sleep", "mariadb", "mariadb-admin", "mariadb-dump"} {
		p, _ := exec.LookPath(c)
		os.Symlink(p, bin+"/"+c)
	}
	start := func(name, pass string) (run func(script string) *sh.Cmd) {
		dir, err := os.MkdirTemp("", "opdb")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		port := fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
		l.Close()
		os.Mkdir(dir+"/data", 0o755)
		os.Chmod(dir, 0o755)
		mustRun(t, "sh", "-c", "chown -R mysql "+dir+"; mariadb-install-db --no-defaults --user=mysql --auth-root-authentication-method=normal --datadir="+dir+"/data 2>&1")
		c := exec.Command("mariadbd", "--no-defaults", "--user=mysql", "--datadir="+dir+"/data", "--socket="+dir+"/s", "--port="+port, "--bind-address=127.0.0.1")
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		cnf := "[client]\nuser=root\nsocket=" + dir + "/s\nport=" + port + "\n"
		os.WriteFile(dir+"/.my.cnf", []byte(cnf), 0o600)
		run = func(script string) *sh.Cmd {
			return sh.C("sh", "-c", script).Env("HOME="+dir, "MYSQL_ROOT_PASSWORD="+pass, "PATH="+bin)
		}
		if !run(dbcopy.Ready).OK() {
			t.Fatal(name, "didn't start")
		}
		if err := run("mariadb -e \"ALTER USER root@localhost IDENTIFIED BY '" + pass + "'\"").Run(); err != nil {
			t.Fatal(err)
		}
		if name == "src" {
			os.WriteFile(dir+"/.my.cnf", []byte(cnf+"password="+pass+"\n"), 0o600)
		}
		return run
	}
	src, dst := start("src", "Old"), start("dst", "fresh")
	if err := src("mariadb").Stdin("CREATE DATABASE shop; USE shop; CREATE TABLE orders (id INT AUTO_INCREMENT PRIMARY KEY, v VARBINARY(64)); CREATE TABLE items (order_id INT); CREATE USER app@'%' IDENTIFIED BY 'x'; GRANT ALL ON shop.* TO app@'%'; INSERT INTO orders (v) SELECT UNHEX(SHA2(seq,256)) FROM seq_1_to_300000; INSERT INTO items SELECT id FROM orders;").Run(); err != nil {
		t.Fatal(err)
	}
	stop, slowest := make(chan struct{}), make(chan time.Duration, 1)
	go func() {
		var worst time.Duration
		for {
			select {
			case <-stop:
				slowest <- worst
				return
			default:
			}
			at := time.Now()
			src("mariadb shop").Stdin("BEGIN; INSERT INTO orders (v) VALUES ('new'); INSERT INTO items VALUES (LAST_INSERT_ID()); COMMIT;").Quiet().Run()
			worst = max(worst, time.Since(at))
		}
	}()
	size, err := dbcopy.Pipe(src(dbcopy.Dump), dst(dbcopy.Import))
	close(stop)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d bytes, the slowest write meanwhile took %s", size, <-slowest)
	// the old server's users came along, so its password works there now
	out := dst("MYSQL_PWD=Old mariadb -N -e \"SELECT COUNT(*) >= 300000, COUNT(*) = (SELECT COUNT(*) FROM shop.items) FROM shop.orders; SELECT COUNT(*) FROM mysql.user WHERE user='app'\"").Str()
	if strings.Fields(out)[0] != "1" || strings.Join(strings.Fields(out), " ") != "1 1 1" {
		t.Fatalf("got %q", out)
	}
}

func TestTrustSourceEditsTheCaddyfileOnce(t *testing.T) {
	f := t.TempDir() + "/Caddyfile"
	os.WriteFile(f, []byte("{\n    servers {\n        trusted_proxies static 1.1.1.0/24 2400::/32\n        client_ip_headers CF-Connecting-IP\n    }\n}\n"), 0o644)
	bin := t.TempDir()
	os.WriteFile(bin+"/podman", []byte("#!/bin/sh\nexit 0\n"), 0o755)
	run := func() {
		if err := sh.C("bash", "-s").Env("CADDYFILE="+f, "PATH="+bin+":/usr/bin:/bin").Stdin("IP=203.0.113.9\n" + trTrustSource).Run(); err != nil {
			t.Fatal(err)
		}
	}
	run()
	run()
	if b, _ := os.ReadFile(f); !strings.Contains(string(b), "trusted_proxies static 203.0.113.9 1.1.1.0/24 2400::/32\n") {
		t.Fatalf("got %s", b)
	}
	before, _ := os.ReadFile(f)
	os.WriteFile(bin+"/podman", []byte("#!/bin/sh\n[ \"$4\" != validate ]\n"), 0o755)
	if err := sh.C("bash", "-s").Env("CADDYFILE="+f, "PATH="+bin+":/usr/bin:/bin").Stdin("IP=203.0.113.10\n" + trTrustSource).Run(); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(f); string(after) != string(before) {
		t.Fatalf("a refused change has to be taken back: %s", after)
	}
}

func TestSessionsSurvive(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("chown needs root")
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar")
	}
	bin, d := t.TempDir(), t.TempDir()
	os.WriteFile(bin+"/php", []byte("#!/bin/sh\nprintf %s "+d+"\n"), 0o755)
	os.WriteFile(d+"/sess_abc", []byte("cart"), 0o600)
	os.WriteFile(d+"/other", []byte("x"), 0o600)
	mustRun(t, "sh", "-c", "chown 33:33 "+d+"/sess_abc; echo ok")
	b, err := sh.C("sh", "-c", sessionsOut).Env("PATH=" + bin + ":/usr/bin:/bin").Raw()
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(d + "/sess_abc")
	os.Remove(d + "/other")
	if err := sh.C("sh", "-c", sessionsIn).Stdin(b).Run(); err != nil {
		t.Fatal(err)
	}
	if out := mustRun(t, "sh", "-c", "cd "+d+"; stat -c '%n %u %a' *; cat sess_abc"); out != "sess_abc 33 600\ncart" {
		t.Fatalf("got %q", out)
	}
}
