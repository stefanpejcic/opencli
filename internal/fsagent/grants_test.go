package fsagent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"opencli/internal/grant"
	"opencli/internal/owner"
)

func grantEnv(t *testing.T) {
	d := t.TempDir()
	grant.KeyFile, grant.PubFile, grant.RevokedFile = filepath.Join(d, "k"), filepath.Join(d, "p"), filepath.Join(d, "revoked", "list.json")
	if err := grant.Ensure(); err != nil {
		t.Fatal(err)
	}
	owner.Reset()
	owner.Lookup = func(d string) (string, error) {
		if strings.HasPrefix(d, "broken") {
			return "", errors.New("no database")
		}
		return map[string]string{"ana.example.com": "ana", "bob.example.com": "bob", "ana.example.com.log.example.net": "bob"}[d], nil
	}
	enforce.Lock()
	enforce.on, enforce.at = true, time.Now().Add(time.Hour)
	enforce.Unlock()
	t.Cleanup(func() {
		enforce.Lock()
		enforce.at = time.Time{}
		enforce.Unlock()
	})
}

func sign(t *testing.T, u string) string {
	g, err := grant.Sign(grant.New(u, 1, grant.Full, "password", time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestAccountAgentGrant(t *testing.T) {
	grantEnv(t)
	a := &Agent{Home: "/home/ana"}
	if a.permit(Request{Op: "stat", Path: "/home/ana/x"}) != ErrNoGrant {
		t.Fatal("ran without a grant")
	}
	if a.addGrant(sign(t, "bob")) == nil {
		t.Fatal("took another account's grant")
	}
	h, _ := grant.Sign(grant.New("ana", 1, grant.Half, "password", time.Now()))
	if a.addGrant(h) == nil || a.addGrant("g1.x.y") == nil {
		t.Fatal("took a half or broken grant")
	}
	if err := a.addGrant(sign(t, "ana")); err != nil {
		t.Fatal(err)
	}
	if err := a.permit(Request{Op: "exec", Path: "/home/ana"}); err != nil {
		t.Fatal(err)
	}
}

func TestSystemAgentGrant(t *testing.T) {
	grantEnv(t)
	a := &Agent{Home: "/", system: []sysRoot{{dir: "/x"}}}
	if a.permit(Request{Op: "stat", Path: "/etc/openpanel/caddy/Caddyfile"}) != nil {
		t.Fatal("shared file not readable before a login")
	}
	if a.permit(Request{Op: "open", Flag: 1, Path: "/etc/openpanel/caddy/Caddyfile"}) == nil {
		t.Fatal("shared file written with no login at all")
	}
	if a.permit(Request{Op: "open", Path: mailConfigDir + "/postfix-accounts.cf"}) == nil || a.permit(Request{Op: "open", Path: mailConfigDir + "/postfix-regex.cf"}) != nil {
		t.Fatal("mail config files")
	}
	if err := a.addGrant(sign(t, "ana")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/etc/openpanel/caddy/domains/ana.example.com.conf", "/etc/bind/zones/ana.example.com.zone",
		"/etc/bind/zones/backups/ana.example.com.zone.20261117091147", "/var/mail/ana.example.com/info/cur/1",
		"/home/ana/backup.env", "/etc/openpanel/openpanel/core/users/ana/activity.log", "/etc/openpanel/ftp/users/ana/x",
		"/etc/openpanel/caddy/Caddyfile", "/var/log/caddy/domlogs/ana.example.com/access.log", "/etc/openpanel/openpanel/websites/ana.example.com.json"} {
		if err := a.permit(Request{Op: "open", Path: p}); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	for _, p := range []string{"/etc/openpanel/caddy/domains/bob.example.com.conf", "/etc/bind/zones/bob.example.com.zone",
		"/var/mail/bob.example.com/info/cur/1", "/home/bob/backup.env", "/etc/openpanel/openpanel/core/users/bob/emails.yml",
		"/etc/openpanel/ftp/users/bob/x", "/var/log/caddy/coraza_waf/bob.example.com.log"} {
		if a.permit(Request{Op: "open", Path: p}) == nil {
			t.Errorf("%s allowed", p)
		}
	}
	if a.permit(Request{Op: "open", Path: "/etc/openpanel/openpanel/core/users/ana/logintoken.txt"}) == nil {
		t.Error("logintoken.txt readable")
	}
	if a.permit(Request{Op: "rename", Path: "/var/mail/ana.example.com/a", Path2: "/var/mail/bob.example.com/a"}) == nil {
		t.Error("rename into another account's dir")
	}
}

const wr = syscall.O_WRONLY | syscall.O_CREAT | syscall.O_TRUNC

func systemWithAna(t *testing.T) *Agent {
	grantEnv(t)
	a := &Agent{Home: "/", system: []sysRoot{{dir: "/x"}}}
	if err := a.addGrant(sign(t, "ana")); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestSystemAgentKeys(t *testing.T) {
	a := systemWithAna(t)
	acme, custom := "/etc/openpanel/caddy/ssl/acme-v02.api.letsencrypt.org-directory/", "/etc/openpanel/caddy/ssl/custom/"
	for _, r := range []Request{
		{Op: "open", Path: acme + "ana.example.com/ana.example.com.crt"},
		{Op: "open", Path: custom + "ana.example.com/fullchain.pem"},
		{Op: "stat", Path: acme + "ana.example.com/ana.example.com.key"},
		{Op: "stat", Path: custom + "ana.example.com/key.pem"},
	} {
		if err := a.permit(r); err != nil {
			t.Errorf("%s %s: %v", r.Op, r.Path, err)
		}
	}
	for _, r := range []Request{
		{Op: "open", Path: acme + "bob.example.com/bob.example.com.key"},
		{Op: "open", Path: acme + "ana.example.com/ana.example.com.key"},
		{Op: "open", Path: custom + "ana.example.com/key.pem"},
		{Op: "open", Path: "/etc/openpanel/caddy/ssl/local/x.example.com/x.example.com.key"},
		{Op: "open", Path: custom + "ana.example.com/fullchain.pem", Flag: wr},
		{Op: "rename", Path: custom + "ana.example.com/key.pem", Path2: custom + "ana.example.com/fullchain.pem"},
		{Op: "rename", Path: custom + "ana.example.com/key.pem", Path2: "/etc/openpanel/caddy/domains/ana.example.com.conf"},
		{Op: "chmod", Path: custom, Mode: 0o777},
		{Op: "remove", Path: custom + "ana.example.com/fullchain.pem"},
	} {
		if a.permit(r) == nil {
			t.Errorf("%s %s allowed", r.Op, r.Path)
		}
	}
}

func TestSystemAgentWrites(t *testing.T) {
	a := systemWithAna(t)
	core, sites := "/etc/openpanel/openpanel/core/users", "/etc/openpanel/openpanel/websites"
	for _, r := range []Request{
		{Op: "open", Flag: wr, Path: core + "/ana/activity.log"},
		{Op: "mkdirall", Path: core + "/ana"},
		{Op: "open", Flag: wr, Path: "/etc/openpanel/caddy/domains/ana.example.com.conf"},
		{Op: "open", Flag: wr, Path: "/etc/bind/zones/ana.example.com.zone.mv-123"},
		{Op: "mkdirall", Path: "/var/mail/ana.example.com/info/cur"},
		{Op: "mkdirall", Path: sites + "/cache_speed"},
		{Op: "open", Flag: wr, Path: sites + "/cache_speed/ana.example.com_blog_a.json"},
		{Op: "open", Path: sites + "/ana.example.com_blog.json"},
		{Op: "open", Flag: wr, Path: mailDefaults},
		{Op: "open", Path: "/var/log/caddy/coraza_waf/all.log.2.gz"},
		{Op: "open", Path: "/var/log/caddy/stats/ana/ana.example.com.html"},
		{Op: "readdir", Path: "/etc/bind/zones"},
		{Op: "open", Path: "/etc/openpanel/ftp/users/ana/users.list"},
	} {
		if err := a.permit(r); err != nil {
			t.Errorf("%s %s: %v", r.Op, r.Path, err)
		}
	}
	for _, r := range []Request{
		{Op: "rename", Path: core, Path2: "/etc/openpanel/openpanel/core/old"},
		{Op: "removeall", Path: core},
		{Op: "removeall", Path: "/etc/openpanel/caddy/domains"},
		{Op: "chmod", Path: "/etc/bind/zones/backups", Mode: 0o777},
		{Op: "rename", Path: core + "/ana", Path2: core + "/bob"},
		{Op: "open", Flag: wr, Path: "/etc/openpanel/caddy/Caddyfile"},
		{Op: "open", Flag: wr, Path: "/etc/openpanel/caddy/coraza_rules.conf"},
		{Op: "open", Flag: syscall.O_RDWR, Path: "/etc/openpanel/caddy/check.conf"},
		{Op: "open", Flag: wr, Path: sites + "/cache_speed/bob.example.com.json"},
		{Op: "open", Path: sites + "/cache_speed/bob.example.com_blog.json"},
		{Op: "open", Path: sites + "/history/2026-11-19/bob.example.com.json"},
		{Op: "remove", Path: sites + "/cache_speed"},
		{Op: "remove", Path: mailDefaults},
		{Op: "open", Flag: wr, Path: mailConfigDir + "/postfix-send-access.cf"},
		{Op: "open", Path: mailConfigDir + "/postfix-regex.cf.bak"},
		{Op: "open", Path: "/var/log/caddy/stats/bob/bob.example.com.html"},
		{Op: "open", Flag: wr, Path: "/etc/openpanel/ftp/users/ana/users.list"},
		{Op: "mkdirall", Path: "/etc/openpanel/ftp/users/ana"},
		// nobody's domain, a longer domain of another account, no answer from the database
		{Op: "open", Path: "/var/mail/gone.example.com/info/cur/1"},
		{Op: "readdir", Path: "/var/mail/gone.example.com"},
		{Op: "open", Flag: wr, Path: "/etc/openpanel/caddy/domains/gone.example.com.conf"},
		{Op: "open", Path: "/etc/openpanel/caddy/domains/ana.example.com.log.example.net.conf"},
		{Op: "stat", Path: "/etc/openpanel/caddy/domains/broken.example.com.conf"},
		{Op: "open", Path: "/var/log/caddy/coraza_waf/all.login.example.com.log"},
	} {
		if a.permit(r) == nil {
			t.Errorf("%s %s allowed", r.Op, r.Path)
		}
	}
	if err := a.permit(Request{Op: "stat", Path: "/etc/bind/zones/gone.example.com.zone"}); err != nil {
		t.Errorf("stat of nobody's domain: %v", err)
	}
}

func TestRevokedGrantStopsAgent(t *testing.T) {
	grantEnv(t)
	a := &Agent{Home: "/home/ana"}
	g := sign(t, "ana")
	if err := a.addGrant(g); err != nil {
		t.Fatal(err)
	}
	if err := grant.RevokeUser("ana", "", time.Time{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if a.permit(Request{Op: "stat", Path: "/home/ana"}) != ErrNoGrant || a.addGrant(g) == nil {
		t.Fatal("a revoked grant still works")
	}
}

// a link the account made in its mailbox must not reach the domain next to it
func TestSystemAgentStaysInOwnDir(t *testing.T) {
	dir := t.TempDir()
	old := domainDirs
	domainDirs = []string{dir}
	t.Cleanup(func() { domainDirs = old })
	for _, d := range []string{"ana.example.com/info", "bob.example.com/info"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.WriteFile(filepath.Join(dir, "bob.example.com/info/mail"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "ana.example.com/info/mail"), []byte("x"), 0o644)
	os.Symlink("../../bob.example.com/info", filepath.Join(dir, "ana.example.com/info/out"))
	os.Symlink("mail", filepath.Join(dir, "ana.example.com/info/in"))
	a, err := NewSystem([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	do := func(op, p, p2 string, flag int) int {
		r := Request{Op: op, Path: filepath.Join(dir, p), Flag: flag, Mode: 0o755}
		if p2 != "" {
			r.Path2 = filepath.Join(dir, p2)
		}
		resp, f := a.do(r, nil)
		if f != nil {
			f.Close()
		}
		return resp.Errno
	}
	for _, p := range []string{"ana.example.com/info/mail", "ana.example.com/info/in"} {
		if e := do("open", p, "", 0); e != 0 {
			t.Errorf("open %s: %v", p, syscall.Errno(e))
		}
	}
	if do("open", "ana.example.com/info/out/mail", "", 0) == 0 || do("open", "ana.example.com/info/out/new", "", wr) == 0 ||
		do("readdir", "ana.example.com/info/out", "", 0) == 0 || do("removeall", "ana.example.com/info/out/mail", "", 0) == 0 ||
		do("rename", "ana.example.com/info/out/mail", "ana.example.com/info/got", 0) == 0 {
		t.Error("followed a link to another domain")
	}
	if e := do("rename", "ana.example.com/info/mail", "ana.example.com/info/b", 0); e != 0 {
		t.Errorf("rename: %v", syscall.Errno(e))
	}
	if do("rename", "ana.example.com/info/b", "bob.example.com/info/b", 0) != int(syscall.EXDEV) {
		t.Error("rename to another domain")
	}
	if e := do("mkdirall", "new.example.com/a/b", "", 0); e != 0 {
		t.Errorf("mkdirall of a new domain: %v", syscall.Errno(e))
	}
	if e := do("open", "nothing.example.com/a", "", 0); e != int(syscall.ENOENT) {
		t.Errorf("missing: %v", syscall.Errno(e))
	}
	if _, err := os.Stat(filepath.Join(dir, "bob.example.com/info/mail")); errors.Is(err, fs.ErrNotExist) {
		t.Error("bob's mail is gone")
	}
}

func TestOpenRefusesDirs(t *testing.T) {
	c, home := start(t)
	os.Mkdir(home+"/d", 0o755)
	os.WriteFile(home+"/d/f", nil, 0o644)
	if resp, _ := call(t, c, Request{Op: "hasdir", Path: home}); resp.Errno != 0 || resp.Code != 1 {
		t.Errorf("hasdir: %+v", resp)
	}
	if resp, _ := call(t, c, Request{Op: "hasdir", Path: home + "/d"}); resp.Errno != 0 || resp.Code != 0 {
		t.Errorf("hasdir without folders: %+v", resp)
	}
	for _, p := range []string{home, home + "/d"} {
		if resp, fds := call(t, c, Request{Op: "open", Path: p}); resp.Errno != int(syscall.EISDIR) || len(fds) != 0 {
			t.Errorf("open of %s: %+v", p, resp)
		}
	}
	dir := t.TempDir()
	a, err := NewSystem([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	if resp, f := a.do(Request{Op: "open", Path: dir}, nil); resp.Errno != int(syscall.EISDIR) || f != nil {
		t.Errorf("system: %+v", resp)
	}
}

func TestPanelReadsOnlyItsOwnKey(t *testing.T) {
	a := systemWithAna(t)
	old := caddyfile
	caddyfile = filepath.Join(t.TempDir(), "Caddyfile")
	t.Cleanup(func() { caddyfile = old })
	os.WriteFile(caddyfile, []byte("ana.example.com {\n}\n# START HOSTNAME IP #\n192.0.2.10 {\n  tls {\n  }\n}\n# END HOSTNAME IP #\n# START HOSTNAME DOMAIN #\nserver.example.net {\n    reverse_proxy localhost:2087\n}\nhttp://other.example.net {\n}\n# END HOSTNAME DOMAIN #\n# START USERPANEL DOMAIN #\npanel.example.net {\n}\n# END USERPANEL DOMAIN #\nbob.example.com {\n}\n"), 0o644)
	acme, custom := sslDir+"/acme-v02.api.letsencrypt.org-directory/", sslDir+"/custom/"
	for _, p := range []string{acme + "server.example.net/server.example.net.key", acme + "192.0.2.10/192.0.2.10.key", custom + "panel.example.net/key.pem", custom + "server.example.net/server.example.net.key"} {
		if err := a.permit(Request{Op: "open", Path: p}); err != nil {
			t.Errorf("%s: %v", p, err)
		}
		if a.permit(Request{Op: "open", Path: p, Flag: wr}) == nil || a.permit(Request{Op: "rename", Path: p, Path2: custom + "ana.example.com/fullchain.pem"}) == nil {
			t.Errorf("%s can be changed", p)
		}
	}
	for _, d := range []string{"ana.example.com", "bob.example.com", "other.example.net", "x.server.example.net", "192.0.2.11"} {
		if a.permit(Request{Op: "open", Path: acme + d + "/" + d + ".key"}) == nil || a.permit(Request{Op: "open", Path: custom + d + "/key.pem"}) == nil {
			t.Errorf("key of %s is readable", d)
		}
	}
}
