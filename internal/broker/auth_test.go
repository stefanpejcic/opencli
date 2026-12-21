package broker

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"opencli/internal/grant"
	"opencli/internal/owner"
	"opencli/internal/totp"
)

func grantSetup(t *testing.T) {
	d := t.TempDir()
	grant.KeyFile, grant.PubFile = filepath.Join(d, "k"), filepath.Join(d, "p")
	if err := grant.Ensure(); err != nil {
		t.Fatal(err)
	}
	failures.m = map[string][]time.Time{}
	usedCodes.m = map[string]time.Time{}
	owner.Reset()
	Grants = grant.Set{}
	// "mysecret123", werkzeug pbkdf2
	hash := "pbkdf2:sha256:50000$bP9gjtsvApwP6ht2$1a3f65e3042f59a9096f14f8ec2eb7e32bbb0de788d40167218795a4e91cb0ee"
	accounts := map[string]account{
		"ana": {ID: 1, Username: "ana", Hash: hash},
		"bob": {ID: 2, Username: "bob", Hash: hash, Twofa: true, OTP: "JBSWY3DPEHPK3PXP"},
	}
	lookupAccount = func(u string) (account, bool) { a, ok := accounts[u]; return a, ok }
	owner.Lookup = func(d string) string {
		return map[string]string{"ana.example.com": "ana", "bob.example.com": "bob"}[d]
	}
	tok := filepath.Join(d, "ana-token")
	os.WriteFile(tok, []byte("tok123\n"), 0o600)
	loginTokenFile = func(u string) string {
		if u == "ana" {
			return tok
		}
		return filepath.Join(d, "none")
	}
}

func TestAuthPassword(t *testing.T) {
	grantSetup(t)
	r := Auth(AuthRequest{Op: "password", User: "ana", Secret: "mysecret123"})
	if r.Err != "" || r.Twofa {
		t.Fatalf("%+v", r)
	}
	if c, err := grant.ParseFull(r.Grant, time.Now()); err != nil || c.User != "ana" {
		t.Fatalf("%+v %v", c, err)
	}
	if r := Auth(AuthRequest{Op: "password", User: "ana", Secret: "wrong"}); r.Grant != "" {
		t.Fatal("wrong password got a grant")
	}
	// 2FA: half grant, then the code
	h := Auth(AuthRequest{Op: "password", User: "bob", Secret: "mysecret123"})
	if !h.Twofa || h.Grant == "" {
		t.Fatalf("%+v", h)
	}
	if _, err := Grants.Add(h.Grant, time.Now()); err == nil {
		t.Fatal("a half grant registered")
	}
	code, _ := totp.Code("JBSWY3DPEHPK3PXP", time.Now())
	if r := Auth(AuthRequest{Op: "twofa", Grant: h.Grant, Code: "000000"}); r.Grant != "" && code != "000000" {
		t.Fatal("wrong code got a grant")
	}
	f := Auth(AuthRequest{Op: "twofa", Grant: h.Grant, Code: code})
	if f.Err != "" {
		t.Fatalf("%+v", f)
	}
	if r := Auth(AuthRequest{Op: "twofa", Grant: h.Grant, Code: code}); r.Grant != "" {
		t.Fatal("a code used twice")
	}
	if r := Auth(AuthRequest{Op: "twofa", Grant: f.Grant, Code: code}); r.Grant != "" {
		t.Fatal("a full grant took the 2FA step")
	}
	// too many guesses
	for i := 0; i < maxFailures; i++ {
		Auth(AuthRequest{Op: "password", User: "ana", Secret: "wrong"})
	}
	if r := Auth(AuthRequest{Op: "password", User: "ana", Secret: "mysecret123"}); r.Grant != "" {
		t.Fatal("no limit on guesses")
	}
}

func TestAuthTokenRenew(t *testing.T) {
	grantSetup(t)
	if r := Auth(AuthRequest{Op: "token", User: "ana", Secret: "tok123"}); r.Grant == "" {
		t.Fatalf("%+v", r)
	}
	if r := Auth(AuthRequest{Op: "token", User: "bob", Secret: "tok123"}); r.Grant != "" {
		t.Fatal("token of another account")
	}
	if r := Auth(AuthRequest{Op: "token", User: "ana", Secret: "nope"}); r.Grant != "" {
		t.Fatal("wrong token")
	}
	g, _ := grant.Sign(grant.New("ana", 1, grant.Full, "password", time.Now()))
	if r := Auth(AuthRequest{Op: "renew", Grant: g}); r.Grant == "" {
		t.Fatalf("%+v", r)
	}
	// renamed account: same name, other id
	g2, _ := grant.Sign(grant.New("ana", 9, grant.Full, "password", time.Now()))
	if r := Auth(AuthRequest{Op: "renew", Grant: g2}); r.Grant != "" {
		t.Fatal("renewed for another id")
	}
}

func TestCheckOwner(t *testing.T) {
	grantSetup(t)
	g, _ := grant.Sign(grant.New("ana", 1, grant.Full, "password", time.Now()))
	if r := Auth(AuthRequest{Op: "register", Grant: g}); r.Err != "" {
		t.Fatal(r.Err)
	}
	for _, ok := range [][]string{
		{"domains-delete", "ana.example.com"},
		{"domains-add", "new.example.org", "ana"},
		{"email-setup", "email", "add", "info@ana.example.com", "pw"},
		{"email-setup", "alias", "add", "info@ana.example.com", "someone@gmail.com"},
		{"panel-svc", "webmail-token", "wmt_abcdefghijklmnopqrstuvwxyz012345", "info@ana.example.com"},
		{"websites-pagespeed", "ana.example.com/blog"},
		{"user-rename", "ana", "ana2"},
		{"files-fix_permissions", "ana"},
		{"panel-svc", "caddy-reload"},
	} {
		if err := CheckOwner(ok, &Grants); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range [][]string{
		{"domains-delete", "bob.example.com"},
		{"domains-delete", "nobody.example.com"},
		{"domains-add", "bob.example.com", "ana"},
		{"domains-add", "new.example.org", "bob"},
		{"panel-svc", "golub-sso", "info@bob.example.com"},
		{"panel-svc", "webmail-token", "wmt_abcdefghijklmnopqrstuvwxyz012345", "info@bob.example.com"},
		{"email-setup", "alias", "add", "info@bob.example.com", "x@ana.example.com"},
		{"ftp-add", "ftp@bob.example.com", "pw", "/var/www/html", "ana"},
		{"files-fix_permissions", "bob"},
		{"user-backup", "--account", "bob"},
		{"email-ratelimit", "--usage=bob"},
	} {
		if err := CheckOwner(bad, &Grants); err == nil {
			t.Errorf("%q allowed", bad)
		}
	}
}

func TestPasskeyChallenge(t *testing.T) {
	grantSetup(t)
	r := Auth(AuthRequest{Op: "passkey-begin"})
	if r.Challenge == "" || !takeChallenge(r.Challenge) || takeChallenge(r.Challenge) {
		t.Fatal("a challenge is good once")
	}
	if takeChallenge("made-up") {
		t.Fatal("unknown challenge")
	}
	// a broken assertion gets nothing
	if r := Auth(AuthRequest{Op: "passkey", UserID: 1, CredID: "x", ClientData: "e30", AuthData: "AA", Sig: "AA"}); r.Grant != "" {
		t.Fatal("grant for a broken assertion")
	}
}

func TestAutoUpdateGrant(t *testing.T) {
	grantSetup(t)
	homeDir = t.TempDir()
	lookupContext = func(c string) (account, bool) { return lookupAccount(c) }
	autoUpdates.m = map[string]time.Time{}
	dir := filepath.Join(homeDir, "ana", "docker-data/volumes/ana_html_data/_data/backups/ana.example.com")
	os.MkdirAll(dir, 0o755)
	if r := Auth(AuthRequest{Op: "autoupdate", User: "ana", Code: "ana.example.com"}); r.Grant != "" {
		t.Fatal("grant without auto-update on")
	}
	os.WriteFile(filepath.Join(dir, "auto-update.json"), []byte(`{"enabled":true,"last_run":0}`), 0o644)
	if r := Auth(AuthRequest{Op: "autoupdate", User: "ana", Code: "ana.example.com"}); r.Grant == "" {
		t.Fatalf("%+v", r)
	}
	if r := Auth(AuthRequest{Op: "autoupdate", User: "ana", Code: "ana.example.com"}); r.Grant != "" {
		t.Fatal("twice a day")
	}
	// a link out of the home is not followed
	os.MkdirAll(filepath.Join(homeDir, "bob", "docker-data/volumes/bob_html_data/_data/backups"), 0o755)
	os.Symlink(dir, filepath.Join(homeDir, "bob", "docker-data/volumes/bob_html_data/_data/backups/x"))
	if autoUpdateOn("bob", "x") {
		t.Fatal("followed a link out of the home")
	}
	if r := Auth(AuthRequest{Op: "autoupdate", User: "ana", Code: "../x"}); r.Grant != "" {
		t.Fatal("dotdot")
	}
}
