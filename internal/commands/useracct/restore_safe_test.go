package useracct

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestContextConflict(t *testing.T) {
	for _, c := range []struct {
		name string
		s    contextState
		ok   bool
	}{
		{"new account", contextState{username: "john", context: "john"}, true},
		{"system user of another account", contextState{username: "evil", context: "victim", owner: "victim", uid: "1005", home: true}, false},
		{"also with --force", contextState{username: "evil", context: "victim", owner: "victim", uid: "1005", home: true, force: true}, false},
		{"system user of a renamed account", contextState{username: "old", context: "old", owner: "renamed", uid: "1005", home: true}, false},
		{"overwriting the same account", contextState{username: "john", context: "john", owner: "john", current: "john", uid: "1005", home: true, force: true}, true},
		{"overwriting a renamed account from its own backup", contextState{username: "new", context: "old", owner: "new", current: "old", uid: "1005", home: true, force: true}, true},
		{"overwriting an account that has another system user", contextState{username: "john", context: "john", current: "other", force: true}, false},
		{"root", contextState{username: "root", context: "root", uid: "0", force: true}, false},
		{"a user of the server", contextState{username: "stefan", context: "stefan", uid: "1000", home: true}, false},
		{"leftover home", contextState{username: "john", context: "john", home: true}, false},
		{"leftover home with --force", contextState{username: "john", context: "john", home: true, force: true}, true},
		{"a reseller can't use it", contextState{username: "john", context: "john", home: true, force: true, reseller: true}, false},
	} {
		if got := contextConflict(c.s); (got == "") != c.ok {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}

func TestRestoreMailValues(t *testing.T) {
	r := &restoreJob{domains: map[string]bool{"a.com": true}}
	for _, c := range []struct {
		file, line string
		ok         bool
	}{
		{"dovecot-quotas", "info@a.com:500M", true},
		{"dovecot-quotas", "info@a.com:0", true},
		{"dovecot-quotas", "info@a.com:1G userdb_mail=maildir:/var/mail/victim.com/info", false},
		{"dovecot-quotas", "info@victim.com:1M", false},
		{"postfix-send-access", "info@a.com REJECT", true},
		{"postfix-send-access", "info@a.com REDIRECT thief@evil.com", false},
		{"postfix-receive-access", "info@a.com\tREJECT", true},
		{"postfix-virtual", "info@a.com info@a.com,copy@b.com", true},
		{"postfix-virtual", "info@a.com |/bin/sh", false},
		{"postfix-virtual", "info@a.com :include:/etc/shadow", false},
		{"postfix-regex", "/*@a.com/ info@a.com", true},
		{"postfix-regex", `/^info.*@a\.com/ info@a.com`, true},
		{"postfix-regex", "/*@victim.com/ thief@evil.com", false},
		{"postfix-regex", "/@a.com|.*/ thief@evil.com", false},
	} {
		if got := r.mailLineOK(c.line) && restoreMailVals[c.file].MatchString(c.line); got != c.ok {
			t.Errorf("%s %q: got %v", c.file, c.line, got)
		}
	}
	for h, ok := range map[string]bool{
		"{SHA512-CRYPT}$6$abc.D/$x9./y": true, "{SHA512-CRYPT}$6$abc$x!": true, "$argon2id$v=19$m=65536,t=3,p=1$c2FsdA$aGFzaA": true,
		"{PLAIN}x:5000:5000::/var/mail/victim.com/info::": false, "{PLAIN}a b": false, "": false,
	} {
		if restoreMailHashRe.MatchString(h) != ok {
			t.Errorf("hash %q", h)
		}
	}
}

func TestRestoreFTPLineAndSites(t *testing.T) {
	if got := restoreFTPLine("u@a.com", "$6$a$b", "/var/www/html/a.com", "1005", "500"); got != "u@a.com|$6$a$b|/var/www/html/a.com|1005|1005|500" {
		t.Error(got)
	}
	if got := restoreFTPLine("u@a.com", "$6$a$b", "/var/www/html/a.com", "1005", "1 x|h|/home/victim|0|0"); strings.Contains(got, "victim") {
		t.Error(got)
	}
	s := func(v string) sqlVal { return sqlVal{s: v} }
	for _, c := range []struct {
		name, path, container, typ string
		ok                         bool
	}{
		{"a.com", "", "", "wordpress", true},
		{"a.com/blog", "/var/www/html/a.com/server.js", "node_a", "NodeJS", true},
		{"victim.com", "", "", "wordpress", false},
		{"a.com.evil", "", "", "wordpress", false},
		{"a.com/../../x", "", "", "wordpress", false},
		{"a.com", "../../x", "", "PHP", false},
		{"a.com", "x;id", "", "PHP", false},
		{"a.com", "", "--privileged", "NodeJS", false},
		{"a.com", "", "a b", "NodeJS", false},
	} {
		if restoreSiteOK(c.name, "a.com", s(c.path), s(c.container), s(c.typ)) != c.ok {
			t.Errorf("%+v", c)
		}
	}
}

// links in the archive's home must not lead root out of it
func TestCleanRestoredHome(t *testing.T) {
	d := t.TempDir()
	home, out := d+"/evil", d+"/etc"
	for _, p := range []string{home, out + "/keep", out + "/x"} {
		os.MkdirAll(p, 0o755)
	}
	os.WriteFile(out+"/x/a.sock", nil, 0o644)
	os.WriteFile(out+"/passwd", nil, 0o644)
	os.Symlink(out, home+"/docker-data")
	os.Symlink(out, home+"/sockets")
	cleanRestoredHome(home, "evil")
	os.Symlink(home, d+"/linked")
	for _, p := range []string{out + "/keep", out + "/passwd", out + "/x/a.sock"} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was deleted through a link", p)
		}
	}

	good := d + "/good"
	for _, p := range []string{"docker-data/volumes/good_mysql_data/_data", "docker-data/overlay", "sockets/mysql"} {
		os.MkdirAll(good+"/"+p, 0o755)
	}
	os.WriteFile(good+"/docker-data/volumes/good_mysql_data/_data/tc.log", nil, 0o644)
	os.WriteFile(good+"/sockets/mysql/mysqld.sock", nil, 0o644)
	cleanRestoredHome(good, "good")
	for p, want := range map[string]bool{"docker-data/overlay": false, "sockets/mysql/mysqld.sock": false, "sockets/mysql": true, "docker-data/volumes/good_mysql_data/_data": true, "docker-data/volumes/good_mysql_data/_data/tc.log": false} {
		if _, err := os.Stat(good + "/" + p); (err == nil) != want {
			t.Errorf("%s there: %v", p, err == nil)
		}
	}
}

func TestSanitizeWork(t *testing.T) {
	d := t.TempDir()
	r := &restoreJob{work: d + "/w", logFile: d + "/log", quiet: true}
	os.MkdirAll(r.work+"/core", 0o777)
	os.Symlink("/root", r.work+"/homedir")
	os.Symlink("/etc/shadow", r.work+"/core/notifications.yaml")
	os.WriteFile(r.work+"/core/a", nil, 0o666)
	os.Chmod(r.work+"/core/a", 0o4777)
	r.sanitizeWork()
	for _, p := range []string{"/homedir", "/core/notifications.yaml"} {
		if _, err := os.Lstat(r.work + p); err == nil {
			t.Errorf("%s is still a link", p)
		}
	}
	if st, _ := os.Stat(r.work + "/core/a"); st.Mode() != 0o755 {
		t.Errorf("mode %v", st.Mode())
	}
	os.MkdirAll(r.work+"/homedir/public", 0o755)
	os.Symlink("public", r.work+"/homedir/www")
	r.sanitizeWork()
	if _, err := os.Lstat(r.work + "/homedir/www"); err != nil {
		t.Error("a link inside the home is gone")
	}
}

func TestTarGuardedStops(t *testing.T) {
	d := t.TempDir()
	os.MkdirAll(d+"/src", 0o755)
	os.WriteFile(d+"/src/a", []byte("x"), 0o644)
	if out, err := exec.Command("tar", "-C", d, "-czf", d+"/a.tgz", "src").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	os.MkdirAll(d+"/out", 0o755)
	old := restoreReserveKB
	defer func() { restoreReserveKB = old }()
	restoreReserveKB = 1
	if full, err := tarGuarded(d+"/out", nil, "-C", d+"/out", "-xzf", d+"/a.tgz"); full || err != nil {
		t.Fatalf("%v %v", full, err)
	}
	restoreReserveKB = 1 << 50
	if full, err := tarGuarded(d+"/out", nil, "-C", d+"/out", "-xzf", d+"/a.tgz"); !full || err == nil {
		t.Fatal("it went on with a full disk")
	}
}

func TestRestoreFTPHash(t *testing.T) {
	for h, ok := range map[string]bool{
		"$6$ab+cd/EFgh12$xyz./AB": true, "$6$rounds=5000$ab$cd": true,
		"$6$ab|1$cd": false, "$6$ab cd$ef": false, "$6$a`id`$b": false, "plain": false, "": false,
	} {
		if restoreFTPHashRe.MatchString(h) != ok {
			t.Errorf("%q: want %v", h, ok)
		}
	}
}
