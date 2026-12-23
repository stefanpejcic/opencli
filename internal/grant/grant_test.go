package grant

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setup(t *testing.T) {
	d := t.TempDir()
	KeyFile, PubFile, RevokedFile = filepath.Join(d, "grant.key"), filepath.Join(d, "grant.pub"), filepath.Join(d, "revoked", "list.json")
	mu.Lock()
	priv, pub = nil, nil
	mu.Unlock()
}

func TestSignParse(t *testing.T) {
	setup(t)
	now := time.Unix(1_800_000_000, 0)
	g, err := Sign(New("ana", 7, Full, "password", now))
	if err != nil {
		t.Fatal(err)
	}
	c, err := ParseFull(g, now.Add(time.Hour))
	if err != nil || c.User != "ana" || c.ID != 7 || c.SID == "" {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := Parse(g, now.Add(TTL)); err != ErrExpired {
		t.Fatalf("expired: %v", err)
	}
	// any changed byte breaks it
	p := strings.Split(g, ".")
	// the first character, the last byte of a signature is often 0 already and writing 0 there changes nothing
	flip := "A"
	if p[2][0] == 'A' {
		flip = "B"
	}
	for _, bad := range []string{p[0] + "." + p[1] + "x." + p[2], p[0] + "." + p[1] + "." + flip + p[2][1:], "g1.e30.", "", "x." + p[1] + "." + p[2], strings.Repeat("a", 3000)} {
		if _, err := Parse(bad, now); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	h, _ := Sign(New("ana", 7, Half, "password", now))
	if _, err := ParseFull(h, now); err == nil {
		t.Error("a half grant is not a login")
	}
	// another key's grant
	setup(t)
	if _, err := Parse(g, now); err == nil {
		t.Error("grant of another key accepted")
	}
}

func TestRenewed(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := New("ana", 7, Full, "password", now)
	r, ok := Renewed(c, now.Add(MaxAge-time.Hour))
	if !ok || r.Exp != now.Add(MaxAge).Unix() {
		t.Fatalf("%v %d", ok, r.Exp-now.Unix())
	}
	if _, ok := Renewed(c, now.Add(MaxAge)); ok {
		t.Error("renewed past MaxAge")
	}
	if _, ok := Renewed(New("ana", 7, Half, "password", now), now); ok {
		t.Error("renewed a half grant")
	}
}

func TestSet(t *testing.T) {
	setup(t)
	now := time.Unix(1_800_000_000, 0)
	var s Set
	g, _ := Sign(New("ana", 7, Full, "password", now))
	if _, err := s.Add(g, now); err != nil {
		t.Fatal(err)
	}
	if !s.Has("ana", now) || s.Has("bob", now) || s.Has("ana", now.Add(TTL)) {
		t.Error("Has")
	}
	h, _ := Sign(New("bob", 8, Half, "password", now))
	if _, err := s.Add(h, now); err == nil {
		t.Error("half grant added")
	}
}

func TestSetKeepsEveryLogin(t *testing.T) {
	setup(t)
	now := time.Unix(1_800_000_000, 0)
	var s Set
	c := New("ana", 7, Full, "password", now)
	c.Ctx = "anactx"
	g1, _ := Sign(c)
	g2, _ := Sign(c)
	c1, _ := s.Add(g1, now)
	s.Add(g2, now)
	if err := RevokeSID(c1.SID, now, now); err != nil {
		t.Fatal(err)
	}
	if !s.Has("ana", now) || !s.HasContext("anactx", now) || s.Account("anactx", now) != "ana" {
		t.Fatal("one ended login took the other with it")
	}
	if err := RevokeUser("ANA", "", time.Time{}, now); err != nil {
		t.Fatal(err)
	}
	if s.Has("ana", now) || s.HasContext("anactx", now) || s.Account("ana", now) != "" || len(s.Users(now)) != 0 {
		t.Fatal("revoked account still counts")
	}
}

func TestRevokedList(t *testing.T) {
	setup(t)
	now := time.Unix(1_800_000_000, 0)
	c := New("ana", 7, Full, "password", now)
	c.SID = "s1"
	if Revoked(c, now) {
		t.Fatal("revoked without a list")
	}
	// entries of expired grants go
	RevokeSID("old", now.Add(-keepRevoked-time.Second), now)
	RevokeSID("s1", now.Add(time.Minute), now)
	RevokeSID("s1", now.Add(time.Hour), now)
	if l, _ := readRevoked(RevokedFile); len(l.SID) != 1 {
		t.Fatalf("%+v", l)
	}
	if Revoked(c, now) || !Ending(c) || !Revoked(c, now.Add(time.Minute)) {
		t.Fatal("the earliest end wins")
	}
	if fi, _ := os.Stat(RevokedFile); fi.Mode().Perm() != 0o644 {
		t.Fatal("the agents can't read it")
	}
	// a broken file keeps the last good list, without one everything is refused
	os.WriteFile(RevokedFile, []byte("{"), 0o644)
	if Revoked(c, now) {
		t.Fatal("dropped the cached list")
	}
	revoked.l = nil
	if !Revoked(c, now) {
		t.Fatal("unreadable list let a grant through")
	}
}
