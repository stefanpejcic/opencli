package fsagent

import (
	"path/filepath"
	"testing"
	"time"

	"opencli/internal/grant"
	"opencli/internal/owner"
)

func grantEnv(t *testing.T) {
	d := t.TempDir()
	grant.KeyFile, grant.PubFile = filepath.Join(d, "k"), filepath.Join(d, "p")
	if err := grant.Ensure(); err != nil {
		t.Fatal(err)
	}
	owner.Reset()
	owner.Lookup = func(d string) string {
		return map[string]string{"ana.example.com": "ana", "bob.example.com": "bob"}[d]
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
	if a.permit(Request{Op: "open", Flag: 1, Path: "/etc/openpanel/caddy/Caddyfile"}) != ErrNoGrant {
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
