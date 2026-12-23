package fsagent

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func start(t *testing.T) (*net.UnixConn, string) {
	t.Helper()
	dir := t.TempDir()
	home := filepath.Join(dir, "home", "alice")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	a, err := New(home)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "a.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	go a.Serve(l, 0)
	t.Cleanup(func() { l.Close() })
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: filepath.Join(dir, "a.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, home
}

func call(t *testing.T, c *net.UnixConn, r Request, fds ...int) (Response, []int) {
	t.Helper()
	if err := WriteFrame(c, r, fds...); err != nil {
		t.Fatal(err)
	}
	var resp Response
	got, err := ReadFrame(c, &resp)
	if err != nil {
		t.Fatal(err)
	}
	return resp, got
}

func TestOpenPassesFD(t *testing.T) {
	c, home := start(t)
	p := home + "/a.txt"
	resp, fds := call(t, c, Request{Op: "open", Path: p, Flag: os.O_CREATE | os.O_WRONLY | os.O_TRUNC, Mode: 0o640})
	if resp.Errno != 0 || len(fds) != 1 || !resp.HasFD {
		t.Fatalf("open: %+v fds %v", resp, fds)
	}
	f := os.NewFile(uintptr(fds[0]), p)
	if _, err := f.WriteString("hello"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if b, _ := os.ReadFile(p); string(b) != "hello" {
		t.Fatalf("content %q", b)
	}
	resp, _ = call(t, c, Request{Op: "stat", Path: p})
	if resp.Stat == nil || resp.Stat.Size != 5 || os.FileMode(resp.Stat.Mode).Perm() != 0o640 || resp.Stat.UID != os.Getuid() {
		t.Fatalf("stat %+v", resp.Stat)
	}
}

func TestMetadataOps(t *testing.T) {
	c, home := start(t)
	for _, r := range []Request{
		{Op: "mkdirall", Path: home + "/x/y", Mode: 0o755},
		{Op: "symlink", Path: home + "/x/l", Path2: "y"},
		{Op: "rename", Path: home + "/x/y", Path2: home + "/x/z"},
		{Op: "chmod", Path: home + "/x/z", Mode: 0o700},
		{Op: "chtimes", Path: home + "/x/z", Time: time.Unix(1000, 0).UnixNano()},
	} {
		if resp, _ := call(t, c, r); resp.Errno != 0 {
			t.Fatalf("%s: %+v", r.Op, resp)
		}
	}
	resp, _ := call(t, c, Request{Op: "readdir", Path: home + "/x"})
	names := []string{}
	for _, e := range resp.Ents {
		names = append(names, e.Name)
	}
	if strings.Join(names, ",") != "l,z" {
		t.Fatalf("readdir %v", names)
	}
	if resp, _ := call(t, c, Request{Op: "readlink", Path: home + "/x/l"}); resp.Str != "y" {
		t.Fatalf("readlink %+v", resp)
	}
	if fi, _ := os.Stat(home + "/x/z"); fi.ModTime().Unix() != 1000 || fi.Mode().Perm() != 0o700 {
		t.Fatalf("chtimes/chmod %v %v", fi.ModTime(), fi.Mode())
	}
	if resp, _ := call(t, c, Request{Op: "stat", Path: home + "/nope"}); resp.Errno != int(syscall.ENOENT) {
		t.Fatalf("missing file errno %d", resp.Errno)
	}
	if resp, _ := call(t, c, Request{Op: "removeall", Path: home + "/x"}); resp.Errno != 0 {
		t.Fatal(resp.Msg)
	}
}

// the namespace is the real fence, the path check keeps a confused panel from asking for another home
func TestOutsideHomeRefused(t *testing.T) {
	c, home := start(t)
	other := filepath.Join(filepath.Dir(home), "bob")
	os.MkdirAll(other, 0o755)
	for _, r := range []Request{
		{Op: "open", Path: "/etc/passwd"},
		{Op: "open", Path: other + "/f", Flag: os.O_CREATE | os.O_WRONLY},
		{Op: "open", Path: home + "/../bob/f", Flag: os.O_CREATE | os.O_WRONLY},
		{Op: "rename", Path: home + "/a", Path2: other + "/a"},
		{Op: "remove", Path: "relative"},
		{Op: "exec", Path: "/tmp", Argv: []string{"true"}},
	} {
		if resp, fds := call(t, c, r); resp.Errno == 0 || len(fds) != 0 {
			t.Errorf("%s %s allowed", r.Op, r.Path)
		}
	}
	if _, err := os.Stat(other + "/f"); err == nil {
		t.Fatal("wrote into another home")
	}
}

func TestExec(t *testing.T) {
	c, home := start(t)
	inR, inW, _ := os.Pipe()
	outR, outW, _ := os.Pipe()
	inW.WriteString("abc")
	inW.Close()
	resp, _ := call(t, c, Request{Op: "exec", Path: home, Argv: []string{"sh", "-c", "pwd; cat; exit 3"}}, int(inR.Fd()), int(outW.Fd()), int(outW.Fd()))
	outW.Close()
	inR.Close()
	b := make([]byte, 256)
	n, _ := outR.Read(b)
	if resp.Code != 3 || string(b[:n]) != home+"\nabc" {
		t.Fatalf("exec %+v %q", resp, b[:n])
	}
}

func TestIDMap(t *testing.T) {
	m := idMap{{0, 1002, 1}, {1, 100000, 65536}}
	if m.toHost(0) != 1002 || m.toHost(1001) != 101000 || m.toHost(70000) != overflow {
		t.Fatal("toHost")
	}
	if m.toNS(1002) != 0 || m.toNS(101000) != 1001 || m.toNS(0) != -1 || m.toNS(1003) != -1 {
		t.Fatal("toNS")
	}
}

// the account's own symlink can't take the agent to a host file its uid could read
func TestSymlinkOutRefused(t *testing.T) {
	c, home := start(t)
	secret := filepath.Join(filepath.Dir(filepath.Dir(home)), "host-secret")
	os.WriteFile(secret, []byte("x"), 0o644)
	os.Symlink(secret, home+"/link")
	os.Symlink("/etc", home+"/etcdir")
	for _, r := range []Request{{Op: "open", Path: home + "/link"}, {Op: "stat", Path: home + "/link"}, {Op: "readdir", Path: home + "/etcdir"}, {Op: "open", Path: home + "/etcdir/passwd"}} {
		if resp, fds := call(t, c, r); resp.Errno == 0 || len(fds) != 0 {
			t.Errorf("%s %s followed out of the home", r.Op, r.Path)
		}
	}
	if resp, _ := call(t, c, Request{Op: "lstat", Path: home + "/link"}); resp.Errno != 0 {
		t.Errorf("lstat of the link itself: %+v", resp)
	}
}
