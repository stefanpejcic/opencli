package grant

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setup(t *testing.T) {
	d := t.TempDir()
	KeyFile, PubFile = filepath.Join(d, "grant.key"), filepath.Join(d, "grant.pub")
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
	for _, bad := range []string{p[0] + "." + p[1] + "x." + p[2], p[0] + "." + p[1] + "." + p[2][:len(p[2])-2] + "AA", "g1.e30.", "", "x." + p[1] + "." + p[2], strings.Repeat("a", 3000)} {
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
