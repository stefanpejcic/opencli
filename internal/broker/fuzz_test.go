package broker

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"opencli/internal/grant"
)

func FuzzCheck(f *testing.F) {
	for _, s := range []string{"domains-add\x00a.com\x00ana\x00--docroot\x00/var/www/html/a", "domains-ssl\x00a.com\x00custom\x00/var/www/html/c\x00/var/www/html/k",
		"files-fix_permissions\x00ana\x00a/../b", "websites-secure\x00a.com\x00--rules=x", "panel-svc\x00caddy-reload", "ftp-add\x00a@b.com\x00pw\x00/var/www/html/../../etc\x00ana", "email-setup\x00email\x00add\x00a@b.com\x00--x"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		args := strings.Split(s, "\x00")
		if Check(args) != nil {
			return
		}
		if _, ok := allowed[args[0]]; !ok {
			t.Fatalf("%q isn't on the list", args)
		}
		for _, a := range args {
			if strings.ContainsAny(a, "\n\r") {
				t.Fatalf("a line break in %q", args)
			}
		}
		for i, a := range args {
			_, v, _ := strings.Cut(a, "=")
			for _, p := range []string{a, v} {
				if strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "/var/www/html") && !freeText(args, i) {
					t.Fatalf("a path outside the docroot in %q", args)
				}
				if strings.HasPrefix(p, "/var/www/html") && strings.Contains("/"+p+"/", "/../") && !freeText(args, i) {
					t.Fatalf("a path that climbs in %q", args)
				}
			}
		}
		if _, err := refs(args); err != nil {
			t.Fatalf("allowed, but the owner check can't read %q: %v", args, err)
		}
	})
}

// freeText is a password, a message, a search or a serial, they may look like anything
func freeText(args []string, i int) bool {
	switch args[0] {
	case "sentinel", "email-track", "domains-suspend", "user-litespeed":
		return true
	case "email-setup":
		return i == 4
	case "ftp-add", "ftp-password":
		return i == 2
	}
	return args[0] == "panel-svc"
}

func FuzzFrame(f *testing.F) {
	f.Add([]byte{'A', 0, 0, 0, 2, '[', ']'})
	f.Add([]byte{'G', 0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, b []byte) {
		_, p, err := readFrame(bytes.NewReader(b))
		if err == nil && len(p) > len(b) {
			t.Fatal("more than was sent")
		}
	})
}

// nothing gets in without a password, token or grant the broker made
func FuzzAuth(f *testing.F) {
	for _, s := range []string{`{"op":"password","user":"ana","secret":"x"}`, `{"op":"set-password","grant":"g1.e30.AA","secret":"x"}`, `{"op":"renew","grant":"g1.eyJ1IjoiYW5hIn0.AAAA"}`,
		`{"op":"twofa","grant":"g1..","code":"000000"}`, `{"op":"passkey","user_id":1,"cred_id":"x","client_data":"e30","auth_data":"AA","sig":"AA"}`, `{"op":"mcp-add","new_token":{}}`, `{"op":"reset-use","secret":"x","code":"y"}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var r AuthRequest
		if json.Unmarshal(b, &r) != nil || r.Op == "autoupdate" || r.Op == "mcp" || r.Op == "reset-request" {
			return
		}
		if r.Secret == "mysecret123" || r.Secret == "tok123" {
			return
		}
		grantSetup(t)
		wrote := false
		old := exec1
		exec1 = func(string) error { wrote = true; return nil }
		defer func() { exec1 = old }()
		lookupPasskey = func(int, string) (string, []byte, bool) { return "ana", make([]byte, 64), true }
		if rep := Auth(r); rep.Grant != "" || wrote {
			t.Fatalf("%s gave %+v, wrote %v", b, rep, wrote)
		}
		if len(Grants.Users(now())) != 0 {
			t.Fatal("a login registered")
		}
	})
}

func FuzzGrant(f *testing.F) {
	f.Add("g1.eyJ1IjoiYW5hIn0.AAAA")
	f.Fuzz(func(t *testing.T, s string) {
		grantSetup(t)
		if _, err := grant.Parse(s, now()); err == nil {
			t.Fatalf("made up grant %q accepted", s)
		}
	})
}
