package useracct

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestPaceBacksOffAndKeepsOnlyUsefulStreams(t *testing.T) {
	p := trPace{streams: 1, max: 4, low: true}
	p = p.next(false, true, 100)
	if p.low || p.streams != 1 {
		t.Fatalf("priority goes up first: %+v", p)
	}
	p = p.next(false, true, 100) // tries 2
	p = p.next(false, true, 180) // worth it
	p = p.next(false, true, 180) // tries 3
	if p.streams != 3 {
		t.Fatalf("got %+v", p)
	}
	p = p.next(false, true, 185) // no gain
	if p.streams != 2 || p.hold == 0 {
		t.Fatalf("got %+v", p)
	}
	p = p.next(true, false, 185)
	if p.streams != 1 || !p.low {
		t.Fatalf("got %+v", p)
	}
	for range 5 {
		p = p.next(false, true, 100)
	}
	if !p.low {
		t.Fatal("came back too early")
	}
}

func TestMoodComparesWithBefore(t *testing.T) {
	at := time.Now()
	f := "/sys/fs/cgroup/user.slice/user-1001.slice/io.pressure"
	c := "/sys/fs/cgroup/user.slice/user-1001.slice/cpu.pressure"
	a := parseLoad(c+" 0\n"+f+" 1000000\nidle 100\nall 200", at)
	b := parseLoad(c+" 0\n"+f+" 3000000\nidle 150\nall 300", at.Add(4*time.Second))
	r := rateBetween(a, b)
	if !r.psi || r.io != 0.5 || r.idle != 0.5 {
		t.Fatalf("got %+v", r)
	}
	if busy, _ := mood(loadRate{ok: true, psi: true}, r); !busy {
		t.Fatal("accounts started waiting for the disk")
	}
	if busy, _ := mood(r, r); busy {
		t.Fatal("they waited before too")
	}
	if busy, _ := mood(loadRate{}, loadRate{ok: true, idle: 0.01}); !busy {
		t.Fatal("full cpu without pressure numbers")
	}
	if parseLoad(mustRun(t, "bash", "-c", loadScript), at).all == 0 {
		t.Fatal("the script doesn't work here")
	}
}

func mustRun(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).Output()
	if err != nil && len(out) == 0 {
		t.Fatal(name, args, err)
	}
	return string(out)
}

func TestNewMail(t *testing.T) {
	files := []string{"a.com/bob/new/1.M1", "a.com/bob/cur/2.M2:2,S", "a.com/bob/cur/3.M3:2,", "a.com/bob/.Sent/cur/4.M4:2,S"}
	got := newMail(files, map[string]bool{"2.M2": true}, map[string]bool{"3.M3": true})
	if strings.Join(got, " ") != "a.com/bob/new/1.M1 a.com/bob/.Sent/cur/4.M4:2,S" {
		t.Fatalf("got %v", got)
	}
}

// sshJob needs a passwordless root ssh to this machine, OP_TEST_SSH is its port and OP_TEST_KEY the key
func sshJob(t *testing.T) *transferJob {
	t.Helper()
	port := os.Getenv("OP_TEST_SSH")
	if port == "" {
		t.Skip("OP_TEST_SSH not set")
	}
	dir := t.TempDir()
	mailStateDir = dir + "/state"
	j := &transferJob{username: "bob", context: "bob", host: "127.0.0.1", user: "root", port: port, identity: os.Getenv("OP_TEST_KEY"), logFile: dir + "/log", start: time.Now()}
	j.formatCommands()
	t.Cleanup(j.closeConnection)
	return j
}

func treeOf(t *testing.T, dir string) string {
	t.Helper()
	l := strings.Split(mustRun(t, "bash", "-c", "cd "+dir+" && find . -type d -printf '%P %m %U:%G %Ts\n' && find . ! -type d -printf '%P %y %s %m %U:%G %T@ %l\n' && find . -type f -exec md5sum {} +"), "\n")
	sort.Strings(l)
	return strings.Join(l, "\n")
}

func TestPrewarmOverSSH(t *testing.T) {
	j := sshJob(t)
	src, dst := t.TempDir(), t.TempDir()
	for _, d := range []string{"docker-data/volumes/v/_data/a site/up loads", "docker-data/volumes/v/_data/b/$(x)", "docker-data/overlay", "-dash", "sockets"} {
		os.MkdirAll(filepath.Join(src, d), 0o750)
		for _, f := range []string{"one", "t wo", "-n"} {
			os.WriteFile(filepath.Join(src, d, f), []byte(strings.Repeat(d+f, 200000)), 0o640)
		}
	}
	os.Symlink("/etc/passwd", src+"/link")
	mustRun(t, "bash", "-c", "for i in $(seq 40000); do echo $i > '"+src+"/docker-data/volumes/v/_data/b/'$i; done")
	mustRun(t, "bash", "-c", "chown -R 1234:1235 '"+src+"'; echo ok")
	j.speed = j.newSpeed()
	defer j.speed.close()
	j.speed.start()
	d := src + "/docker-data"
	tree := j.scan(src, "(", "-path", d+"/*", "!", "-path", d+"/volumes", "!", "-path", d+"/volumes/*", ")", "-prune", "-o")
	j.prewarm(tree, src, dst, map[string]bool{"sockets": true}, []string{"--include=/docker-data/volumes/", "--exclude=/docker-data/*", "--exclude=/sockets"})
	os.RemoveAll(src + "/docker-data/overlay")
	os.RemoveAll(src + "/sockets")
	vol := "/docker-data/volumes"
	// folder times are still off here, the normal pass sets them
	files := "find . -type f -printf '%P %s %m %U:%G %T@\n' | sort | md5sum"
	if a, b := mustRun(t, "bash", "-c", "cd "+src+vol+" && "+files), mustRun(t, "bash", "-c", "cd "+dst+vol+" && "+files); a != b {
		t.Fatal("the parts don't add up")
	}
	if _, err := os.Stat(dst + "/docker-data/overlay"); err == nil {
		t.Fatal("copied an excluded folder")
	}
	if err := j.bulk(src+"/", j.remote(dst+"/")).Run(); err != nil {
		t.Fatal(err)
	}
	a, b := strings.Split(treeOf(t, src), "\n"), strings.Split(treeOf(t, dst), "\n")
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			t.Fatalf("not the same after the normal pass: %q and %q", a[i], b[i])
		}
	}
	if len(a) != len(b) {
		t.Fatal("something is missing or extra")
	}
}

func TestNewMailOverSSH(t *testing.T) {
	j := sshJob(t)
	j.speed = j.quietSpeed()
	src, dst := t.TempDir(), t.TempDir()
	put := func(root, f string) {
		os.MkdirAll(filepath.Dir(root+"/"+f), 0o755)
		os.WriteFile(root+"/"+f, []byte(f), 0o600)
	}
	for _, r := range []string{src, dst} {
		put(r, "a.com/bob/new/1.M1")
		put(r, "a.com/bob/cur/2.M2:2,S")
	}
	put(dst, "a.com/bob/dovecot-uidlist")
	put(src, "a.com/bob/dovecot-uidlist")
	mustRun(t, "bash", "-c", "echo there > "+dst+"/a.com/bob/dovecot-uidlist; chown -R 5001:5002 "+dst+"/a.com; echo ok")
	files, _ := j.listMail(src, []string{"a.com"})
	j.saveMailState(files)
	// on the destination one gets read and one deleted, here three arrive, one in a new folder
	os.Rename(dst+"/a.com/bob/new/1.M1", dst+"/a.com/bob/cur/1.M1:2,S")
	os.Remove(dst + "/a.com/bob/cur/2.M2:2,S")
	put(src, "a.com/bob/new/3.M3")
	put(src, "a.com/bob/cur/4.M4:2,S")
	put(src, "a.com/bob/.Ne w$(x)'/new/5.M5")
	for range 2 {
		if rc := j.syncNewMail([]string{"a.com", "none.com"}, src, dst); rc != 0 {
			t.Fatal("failed", rc)
		}
	}
	got, _ := j.listMail(dst, []string{"a.com"})
	sort.Strings(got)
	want := "a.com/bob/.Ne w$(x)'/new/5.M5|a.com/bob/cur/1.M1:2,S|a.com/bob/cur/4.M4:2,S|a.com/bob/new/3.M3"
	if strings.Join(got, "|") != want {
		t.Fatalf("got %s", strings.Join(got, "|"))
	}
	if b, _ := os.ReadFile(dst + "/a.com/bob/dovecot-uidlist"); string(b) != "there\n" {
		t.Fatal("dovecot's index was replaced")
	}
	if out := mustRun(t, "bash", "-c", "find "+dst+"/a.com ! -user 5001 -o ! -group 5002; echo end"); out != "end\n" {
		t.Fatalf("wrong owner: %s", out)
	}
}
