package ftplock

import (
	"os"
	"strings"
	"testing"

	"opencli/internal/domainlock"
)

func TestSetKeepsPasswordsAndOtherFields(t *testing.T) {
	Dir, refresh = t.TempDir()+"/", func() {}
	bin, calls := t.TempDir(), t.TempDir()+"/calls"
	// runs what the container would get, with a usermod and ps that only write down what they were asked
	os.WriteFile(bin+"/podman", []byte("#!/bin/sh\n[ \"$1\" = container ] && { echo true; exit; }\nshift 3\nexec \"$@\"\n"), 0o755)
	os.WriteFile(bin+"/usermod", []byte("#!/bin/sh\necho \"usermod $*\" >> "+calls+"\n"), 0o755)
	os.WriteFile(bin+"/ps", []byte("#!/bin/sh\necho '999999 vsftpd: 1.2.3.4/a@x.com: idle'\necho '999998 vsftpd: 1.2.3.4/aa@x.com: idle'\n"), 0o755)
	os.WriteFile(bin+"/xargs", []byte("#!/bin/sh\necho \"$* $(cat)\" >> "+calls+"\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	os.MkdirAll(Dir+"bob", 0o755)
	const list = "a@x.com|$6$salt$ha/sh.|/var/www/html/|1001|1001|500\n\nb@x.com|$6$b$b|/var/www/html/b|1001|1001\n"
	file := Dir + "bob/users.list"
	os.WriteFile(file, []byte(list), 0o644)
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }

	if n, err := Set("bob", true); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	if got := read(file); got != strings.ReplaceAll(list, "|$6$", "|!$6$") {
		t.Fatalf("got %q", got)
	}
	want := "usermod -p !$6$salt$ha/sh. a@x.com\n-r kill 999999\nusermod -p !$6$b$b b@x.com\n-r kill \n"
	if got := read(calls); got != want {
		t.Fatalf("got %q", got)
	}
	if n, _ := Set("bob", true); n != 0 {
		t.Fatal("locked twice")
	}
	os.Remove(calls)
	if n, err := Set("bob", false); n != 2 || err != nil || read(file) != list {
		t.Fatal(n, err, read(file))
	}
	if strings.Contains(read(calls), "kill") {
		t.Fatal("unlocking doesn't end connections")
	}
	if n, err := Set("nobody", true); n != 0 || err != nil {
		t.Fatal(n, err)
	}
}

func TestSuspendedDomainStaysLocked(t *testing.T) {
	Dir, refresh, domainlock.Dir = t.TempDir()+"/", func() {}, t.TempDir()+"/"
	t.Setenv("PATH", t.TempDir())
	os.MkdirAll(Dir+"bob", 0o755)
	const list = "a@x.com|$6$a|/|1|1\nb@y.com|$6$b|/|1|1"
	os.WriteFile(Dir+"bob/users.list", []byte(list), 0o644)
	read := func() string { b, _ := os.ReadFile(Dir + "bob/users.list"); return string(b) }
	domainlock.Save("x.com", domainlock.State{Services: []string{domainlock.FTP}})
	if n, _ := SetDomain("bob", "x.com", true); n != 1 {
		t.Fatal(n)
	}
	locked := read()
	Set("bob", true)
	if Set("bob", false); read() != locked || strings.Count(locked, "|!") != 1 {
		t.Fatal(read())
	}
	domainlock.Save("x.com", domainlock.State{})
	if SetDomain("bob", "x.com", false); read() != list {
		t.Fatal(read())
	}
}
