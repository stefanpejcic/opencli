package fsagent

import (
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// a new server gets /etc/bind/zones with its first domain, after the agent started
func TestSystemAgentEndsWhenADirAppears(t *testing.T) {
	for name, before := range map[string]bool{"made later": false, "replaced": true} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			caddy, zones := filepath.Join(dir, "caddy"), filepath.Join(dir, "zones")
			os.Mkdir(caddy, 0o755)
			if before {
				os.Mkdir(zones, 0o755)
			}
			a, err := NewSystem([]string{caddy, zones})
			if err != nil {
				t.Fatal(err)
			}
			addr := &net.UnixAddr{Name: filepath.Join(dir, "s.sock"), Net: "unix"}
			l, err := net.ListenUnix("unix", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			done := make(chan error, 1)
			go func() { done <- a.Serve(l, time.Minute) }()
			c, err := net.DialUnix("unix", nil, addr)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			call(t, c, Request{Op: "stat", Path: zones + "/a.zone"})
			if before {
				// kept under another name, so the new one can't get the same inode
				os.Rename(zones, zones+".old")
			}
			os.Mkdir(zones, 0o755)
			// other dirs still work
			if resp, _ := call(t, c, Request{Op: "stat", Path: caddy}); resp.Errno != 0 {
				t.Fatalf("%+v", resp)
			}
			if err := WriteFrame(c, Request{Op: "stat", Path: zones + "/a.zone"}); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadFrame(c, &Response{}); err == nil {
				t.Fatal("the old agent answered")
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the agent keeps running")
			}
		})
	}
}

func TestSystemAgent(t *testing.T) {
	dir := t.TempDir()
	caddy, zones, other := filepath.Join(dir, "caddy"), filepath.Join(dir, "caddy", "zones"), filepath.Join(dir, "other")
	for _, d := range []string{zones, other} {
		os.MkdirAll(d, 0o755)
	}
	a, err := NewSystem([]string{caddy, zones, filepath.Join(dir, "missing")})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "s.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	go a.Serve(l, 0)
	t.Cleanup(func() { l.Close() })
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: filepath.Join(dir, "s.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	if resp, fds := call(t, c, Request{Op: "open", Path: zones + "/a.zone", Flag: os.O_CREATE | os.O_WRONLY, Mode: uint32(0o644 | fs.ModeSetuid)}); resp.Errno != 0 || len(fds) != 1 {
		t.Fatalf("create in a system dir: %+v", resp)
	} else {
		syscall.Close(fds[0])
	}
	if fi, err := os.Stat(zones + "/a.zone"); err != nil || fi.Mode()&fs.ModeSetuid != 0 {
		t.Fatalf("setuid bit got through: %v %v", fi.Mode(), err)
	}
	if resp, _ := call(t, c, Request{Op: "rename", Path: zones + "/a.zone", Path2: zones + "/c.zone"}); resp.Errno != 0 {
		t.Fatalf("rename inside one dir: %+v", resp)
	}
	os.WriteFile(zones+"/a.zone", nil, 0o644)
	// exec last, it ends the connection
	for _, r := range []Request{
		{Op: "open", Path: other + "/f", Flag: os.O_CREATE | os.O_WRONLY},
		{Op: "open", Path: zones + "/../../other/f", Flag: os.O_CREATE | os.O_WRONLY},
		{Op: "rename", Path: zones + "/a.zone", Path2: caddy + "/a.zone"},
		{Op: "chmod", Path: zones + "/a.zone", Mode: uint32(0o755 | fs.ModeSetuid)},
		{Op: "chown", Path: zones + "/a.zone", UID: 0, GID: 0},
		{Op: "symlink", Path: caddy + "/l", Path2: "/etc/shadow"},
		{Op: "link", Path: zones + "/a.zone", Path2: zones + "/b.zone"},
		{Op: "exec", Path: caddy, Argv: []string{"true"}},
	} {
		if resp, fds := call(t, c, r); resp.Errno == 0 || len(fds) != 0 {
			t.Errorf("%s %s allowed", r.Op, r.Path)
		}
	}
}

func TestDialHandsOverConn(t *testing.T) {
	c, home := start(t)
	l, err := net.Listen("unix", home+"/db.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if s, err := l.Accept(); err == nil {
			s.Write([]byte("hi"))
			s.Close()
		}
	}()
	resp, fds := call(t, c, Request{Op: "dial", Path: home + "/db.sock"})
	if resp.Errno != 0 || len(fds) != 1 {
		t.Fatalf("dial: %+v", resp)
	}
	f := os.NewFile(uintptr(fds[0]), "conn")
	defer f.Close()
	b := make([]byte, 2)
	if _, err := f.Read(b); err != nil || string(b) != "hi" {
		t.Fatalf("read %q %v", b, err)
	}
	if resp, _ := call(t, c, Request{Op: "dial", Path: "/run/podman/podman.sock"}); resp.Errno == 0 {
		t.Fatal("dial outside the home")
	}
}

func TestSystemHomeFile(t *testing.T) {
	a := &Agent{system: []sysRoot{}}
	if _, _, ok := a.homeFile("/home/alice/other.txt"); ok {
		t.Fatal("served a file that isn't listed")
	}
	if _, _, ok := a.homeFile("/home/../etc/backup.env"); ok {
		t.Fatal("served a path outside /home")
	}
}

func TestTreeOps(t *testing.T) {
	c, home := start(t)
	os.MkdirAll(home+"/site/a/b", 0o700)
	os.WriteFile(home+"/site/a/b/f", nil, 0o600)
	os.Symlink("/etc/passwd", home+"/site/link")
	if resp, _ := call(t, c, Request{Op: "chmodr", Path: home + "/site", Mode: 0o755}); resp.Errno != 0 {
		t.Fatalf("chmodr: %+v", resp)
	}
	if fi, _ := os.Stat(home + "/site/a/b/f"); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if fi, _ := os.Stat("/etc/passwd"); fi.Mode().Perm() == 0o755 {
		t.Fatal("followed the symlink")
	}
	if resp, _ := call(t, c, Request{Op: "chownr", Path: home + "/site", UID: os.Getuid(), GID: os.Getgid()}); resp.Errno != 0 {
		t.Fatalf("chownr: %+v", resp)
	}
	if resp, _ := call(t, c, Request{Op: "chownr", Path: home + "/missing", UID: os.Getuid(), GID: os.Getgid()}); resp.Errno == 0 {
		t.Fatal("chownr on a missing dir")
	}
}
