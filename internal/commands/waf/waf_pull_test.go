package waf

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestPullRulesAfterInterruptedUpdate(t *testing.T) {
	up, dir := t.TempDir(), t.TempDir()+"/clone"
	git := func(d string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", d, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	write := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	// init -b needs git 2.28
	git(up, "init", "-q")
	git(up, "symbolic-ref", "HEAD", "refs/heads/main")
	write(up+"/a.conf", "one\n")
	write(up+"/b.conf", "one\n")
	git(up, "add", ".")
	git(up, "commit", "-qm", "1")
	if out, err := exec.Command("git", "clone", "-q", up, dir).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	write(up+"/a.conf", "one\ntwo\n")
	write(up+"/new.conf", "new rules\n")
	write(up+"/cut.conf", "long new rules\n")
	write(up+"/older.conf", "first\n")
	git(up, "add", ".")
	git(up, "commit", "-qm", "2")
	write(up+"/older.conf", "second\n")
	git(up, "commit", "-qam", "2b")

	// what a killed git pull leaves
	write(dir+"/a.conf", "one\ntwo\n")
	write(dir+"/new.conf", "new rules\n")
	write(dir+"/cut.conf", "long n")
	write(dir+"/older.conf", "first\n")
	write(dir+"/mine.conf", "of the admin\n")
	write(dir+"/.git/index.lock", "")
	old := time.Now().Add(-time.Hour)
	os.Chtimes(dir+"/.git/index.lock", old, old)
	if !pullRules(dir) {
		t.Fatal("not updated")
	}
	if read(dir+"/a.conf") != "one\ntwo\n" || read(dir+"/cut.conf") != "long new rules\n" || read(dir+"/mine.conf") != "of the admin\n" {
		t.Fatal("wrong files after the update")
	}

	// a file the admin changed is never thrown away
	write(up+"/b.conf", "two\n")
	git(up, "commit", "-qam", "3")
	write(dir+"/b.conf", "changed by the admin\n")
	if pullRules(dir) || !strings.HasPrefix(read(dir+"/b.conf"), "changed") {
		t.Fatal("an admin's change was overwritten")
	}
}
