package useracct

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"opencli/internal/sh"
)

func TestTTLGoesDownAndBack(t *testing.T) {
	zoneDir, mailStateDir = t.TempDir()+"/", t.TempDir()
	defer func() { zoneDir = "/etc/bind/zones/" }()
	const zone = "$TTL 1h\n@ IN SOA ns1.x. a.x. (\n 2026010101 ; Serial number\n 3h ; Refresh\n 1h ) ; Minimum TTL\n@ IN NS ns1.x.\na.com. 14400 IN A 1.2.3.4\nwww\tIN\tA\t1.2.3.4\nold 60 IN A 1.2.3.4\na.com. 3600 IN MX 0 a.com.\nt IN TXT \"v A x\"\n"
	os.WriteFile(zoneDir+"a.com.zone", []byte(zone), 0o644)
	j := &transferJob{username: "bob", logFile: t.TempDir() + "/log", currentIP: "1.2.3.4", host: "9.9.9.9"}
	read := func() string { b, _ := os.ReadFile(zoneDir + "a.com.zone"); return string(b) }
	j.lowerTTL([]string{"a.com", "none.com"})
	low := read()
	for _, want := range []string{"a.com. 300\tIN A 1.2.3.4", "www\t300\tIN\tA", "old 60 IN A", "300\tIN MX", "t IN TXT \"v A x\"", "$TTL 1h"} {
		if !strings.Contains(low, want) {
			t.Fatalf("no %q in %s", want, low)
		}
	}
	if b, _ := os.ReadFile(originalZone("bob", "a.com")); string(b) != zone {
		t.Fatal("the destination gets the original")
	}
	j.restoreTTL()
	serial := func(s string) string { return strings.Fields(strings.Split(s, "\n")[2])[0] }
	if back := read(); serial(back) <= serial(low) || strings.Replace(back, serial(back), serial(zone), 1) != zone {
		t.Fatalf("got %s", back)
	}
	// an edit during the copy stays
	j.lowerTTL([]string{"a.com"})
	os.WriteFile(zoneDir+"a.com.zone", []byte(read()+"new IN A 5.5.5.5\n"), 0o644)
	j.restoreTTL()
	if !strings.Contains(read(), "5.5.5.5") {
		t.Fatal("lost an edit")
	}
	j.lowerTTL([]string{"a.com"})
	j.switchDNS([]string{"a.com"})
	if s := read(); strings.Contains(s, "1.2.3.4") || !strings.Contains(s, "300\tIN A 9.9.9.9") {
		t.Fatalf("got %s", s)
	}
	after := read()
	j.restoreTTL()
	if read() != after {
		t.Fatal("changed after the switch")
	}
}

func freePort() string {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close()
	return fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
}

func TestMemcachedItemsMoveOver(t *testing.T) {
	for _, c := range []string{"memcached", "busybox"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skip("no", c)
		}
	}
	start := func() func() *sh.Cmd {
		port := freePort()
		c := exec.Command("memcached", "-u", "root", "-l", "127.0.0.1", "-p", port)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		time.Sleep(300 * time.Millisecond)
		return func() *sh.Cmd { return sh.C("busybox", "nc", "127.0.0.1", port).Timeout(cacheWait) }
	}
	src, dst := start(), start()
	exp := time.Now().Unix() + 3600
	in := fmt.Sprintf("set sess 5 %d 8 noreply\r\na\r\nEND\r\n\r\nset forever 0 0 1 noreply\r\nx\r\n", exp)
	for i := range 5000 {
		in += fmt.Sprintf("set k%d 0 0 3 noreply\r\n%03d\r\n", i, i%1000)
	}
	if err := writeMemcached(src(), strings.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	var b, back bytes.Buffer
	if err := readMemcached(src(), &b); err != nil {
		t.Fatal(err)
	}
	if err := writeMemcached(dst(), &b); err != nil {
		t.Fatal(err)
	}
	if err := readMemcached(dst(), &back); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(back.String(), " noreply\r\n"); n != 5002 || !strings.Contains(back.String(), fmt.Sprintf("set sess 5 %d 8 noreply\r\na\r\nEND\r\n\r\n", exp)) {
		t.Fatalf("got %d items", n)
	}
}

func TestRedisMemoryMovesOver(t *testing.T) {
	if _, err := exec.LookPath("redis-server"); err != nil {
		t.Skip("no redis")
	}
	start := func(dir string) (func(string) *sh.Cmd, func()) {
		port := freePort()
		bin := t.TempDir()
		os.WriteFile(bin+"/redis-cli", []byte("#!/bin/sh\nexec /usr/bin/redis-cli -p "+port+" \"$@\"\n"), 0o755)
		run := func(s string) *sh.Cmd { return sh.C("sh", "-c", s).Env("PATH=" + bin + ":/usr/bin:/bin") }
		var last *exec.Cmd
		up := func() {
			// the same flags as in the account's compose file
			c := exec.Command("redis-server", "--port", port, "--save", "", "--dir", dir, "--maxmemory-policy", "allkeys-lru")
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			last = c
			time.Sleep(500 * time.Millisecond)
			t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		}
		up()
		return run, func() { last.Process.Signal(syscall.SIGTERM); last.Wait(); up() }
	}
	src, _ := start(t.TempDir())
	dst, restart := start(t.TempDir())
	if src(redisOut).Quiet().OK() {
		t.Fatal("an empty one has nothing to copy")
	}
	src("redis-cli SET sess:1 cart; redis-cli EXPIRE sess:1 3600; redis-cli HSET h a b").Quiet().Run()
	b, err := src(redisOut).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if err := dst(redisIn).Stdin(b).Run(); err != nil {
		t.Fatal(err)
	}
	restart()
	if out := dst("redis-cli GET sess:1; redis-cli HGET h a; [ $(redis-cli TTL sess:1) -gt 3000 ] && echo ttl").Str(); out != "cart\nb\nttl" {
		t.Fatalf("got %q", out)
	}
}

func TestPopularPages(t *testing.T) {
	l := func(uri string, status int, method string) string {
		return fmt.Sprintf(`{"request":{"method":%q,"uri":%q},"status":%d}`+"\n", method, uri, status)
	}
	log := l("/b", 200, "GET") + l("/a", 200, "GET") + l("/a", 200, "GET") + l("/x", 404, "GET") + l("/cart", 200, "POST") + "junk\n"
	if got := strings.Join(popularPages(strings.NewReader(log), 5), " "); got != "/a /b" {
		t.Fatalf("got %s", got)
	}
}
