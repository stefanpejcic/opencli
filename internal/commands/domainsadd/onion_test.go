// ##############################################################################
// Script Name: internal/commands/domainsadd/onion_test.go
// Description: Tests for Tor websites, against a real tor when there is one here.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 27.12.2026
// Last Modified: 27.12.2026
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package domainsadd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const onionReal = "duckduckgogg42xjoc72x3sjasowoarfbgcmvfimaftt6twagswzczad.onion"

func onionHomeDir(t *testing.T) (dir string, uid int) {
	t.Helper()
	base := t.TempDir()
	dir = base + "/ana"
	old := torHome
	torHome = func(ctx string) string { return base + "/" + ctx }
	t.Cleanup(func() { torHome = old })
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() == 0 {
		uid = 1234
		os.Chown(dir, uid, uid)
	} else {
		uid = os.Getuid()
	}
	return dir, uid
}

func newOnionT(t *testing.T) (string, []byte, []byte) {
	t.Helper()
	d, pub, sec, err := newOnion()
	if err != nil {
		t.Fatal(err)
	}
	return d, pub, sec
}

func TestOnionAddress(t *testing.T) {
	if !validOnion(onionReal) {
		t.Error("a real v3 address is refused")
	}
	for _, bad := range []string{"3g2upl4pq6kufc4m.onion", "x" + onionReal[1:], strings.ToUpper(onionReal[:56]) + ".onion", "www." + onionReal, onionReal[:55] + ".onion", "onion", ".onion"} {
		if validOnion(bad) {
			t.Errorf("%s is accepted", bad)
		}
	}
}

func TestOnionKeys(t *testing.T) {
	d, pub, sec := newOnionT(t)
	d2, pub2, sec2 := newOnionT(t)
	if d == d2 || !validOnion(d) {
		t.Fatal(d, d2)
	}
	for range 50 {
		d, pub, sec := newOnionT(t)
		if err := checkOnionKeys(d, pub, sec); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		pub, sec []byte
		want     string
	}{
		"other address": {pub2, sec2, "the keys are for " + d2},
		"other secret":  {pub, sec2, "doesn't belong"},
		"swapped":       {sec, pub, "not a Tor v3 public key"},
		"pem":           {pub, []byte("-----BEGIN PRIVATE KEY-----"), "not a Tor v3 secret key"},
	} {
		if err := checkOnionKeys(d, c.pub, c.sec); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOnionSetupAndDelete(t *testing.T) {
	home, uid := onionHomeDir(t)
	var ds []string
	for range 3 {
		d, pub, sec := newOnionT(t)
		if _, err := setupOnion("ana", d, "apache", pub, sec); err != nil {
			t.Fatal(err)
		}
		ds = append(ds, d)
	}
	hs := home + "/tor/hidden_service/"
	first := hs + strings.TrimSuffix(ds[0], ".onion")
	for p, mode := range map[string]os.FileMode{home + "/tor/torrc": 0o600, hs: 0o700, first: 0o700, first + "/authorized_clients": 0o700, first + "/" + onionSecFile: 0o600, first + "/hostname": 0o600} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != mode || int(st.Sys().(*syscall.Stat_t).Uid) != uid {
			t.Errorf("%s: %v uid %d", p, st.Mode(), st.Sys().(*syscall.Stat_t).Uid)
		}
	}
	os.WriteFile(home+"/tor/torrc", append([]byte("# mine\nLog notice stdout\n"), mustRead(t, home+"/tor/torrc")...), 0o600)

	// adding again with the same keys, like a restore does, doesn't double the lines
	pub, sec, ok := readOnionKeys("ana", ds[1])
	if !ok {
		t.Fatal("no keys")
	}
	if _, err := setupOnion("ana", ds[1], "nginx", pub, sec); err != nil {
		t.Fatal(err)
	}
	rc := string(mustRead(t, home+"/tor/torrc"))
	if strings.Count(rc, "HiddenServiceDir") != 3 || strings.Count(rc, "nginx:80") != 1 || strings.Count(rc, "apache:80") != 2 {
		t.Errorf("torrc:\n%s", rc)
	}

	left, err := deleteOnion("ana", ds[1])
	if err != nil || !left {
		t.Fatal(left, err)
	}
	rc = string(mustRead(t, home+"/tor/torrc"))
	if strings.Contains(rc, "nginx") || strings.Count(rc, "HiddenServiceDir") != 2 || !strings.HasPrefix(rc, "# mine\nLog notice stdout\n") {
		t.Errorf("torrc:\n%s", rc)
	}
	for i, want := range []bool{true, false, true} {
		if _, _, ok := readOnionKeys("ana", ds[i]); ok != want {
			t.Errorf("keys of %d: %v", i, ok)
		}
	}
	deleteOnion("ana", ds[0])
	if left, err := deleteOnion("ana", ds[2]); left || err != nil {
		t.Error(left, err)
	}
}

func TestOnionDeleteOldLayout(t *testing.T) {
	home, _ := onionHomeDir(t)
	rc := ""
	for _, n := range []string{"", "/1", "/2"} {
		os.MkdirAll(home+"/tor/hidden_service"+n, 0o755)
		os.WriteFile(home+"/tor/hidden_service"+n+"/hostname", []byte("site"+strings.Trim(n, "/")+".onion\n"), 0o600)
		os.WriteFile(home+"/tor/hidden_service"+n+"/"+onionSecFile, []byte("k"), 0o600)
		rc += "HiddenServiceDir /var/lib/tor/hidden_service" + n + "/\nHiddenServicePort 80 apache:80\n\n"
	}
	os.WriteFile(home+"/tor/torrc", []byte(rc), 0o600)
	if left, err := deleteOnion("ana", "site.onion"); !left || err != nil {
		t.Fatal(left, err)
	}
	if left, err := deleteOnion("ana", "site2.onion"); !left || err != nil {
		t.Fatal(left, err)
	}
	if got := string(mustRead(t, home+"/tor/torrc")); got != "HiddenServiceDir /var/lib/tor/hidden_service/1/\nHiddenServicePort 80 apache:80\n\n" {
		t.Errorf("torrc:\n%s", got)
	}
	found, _ := filepath.Glob(home + "/tor/hidden_service/*/" + onionSecFile)
	if len(found) != 1 || !strings.Contains(found[0], "/1/") {
		t.Error(found)
	}
}

func TestOnionUndo(t *testing.T) {
	home, _ := onionHomeDir(t)
	a, pub, sec := newOnionT(t)
	if _, err := setupOnion("ana", a, "apache", pub, sec); err != nil {
		t.Fatal(err)
	}
	before := string(mustRead(t, home+"/tor/torrc"))
	b, pub, sec := newOnionT(t)
	undo, err := setupOnion("ana", b, "apache", pub, sec)
	if err != nil {
		t.Fatal(err)
	}
	undo()
	if _, _, ok := readOnionKeys("ana", b); ok || string(mustRead(t, home+"/tor/torrc")) != before {
		t.Error("not put back")
	}
	// keys that were there before are the only copy, they stay
	pub, sec, _ = readOnionKeys("ana", a)
	undo, _ = setupOnion("ana", a, "apache", pub, sec)
	undo()
	if _, _, ok := readOnionKeys("ana", a); !ok {
		t.Error("undo deleted the keys of a restored account")
	}
}

func TestOnionOddTorrc(t *testing.T) {
	home, _ := onionHomeDir(t)
	d, pub, sec := newOnionT(t)
	os.MkdirAll(home+"/tor/torrc", 0o755)
	if _, err := setupOnion("ana", d, "apache", pub, sec); err != nil || !strings.Contains(string(mustRead(t, home+"/tor/torrc")), "HiddenServiceDir") {
		t.Errorf("torrc made as a folder: %v", err)
	}
	// planted by the account
	secret := filepath.Dir(home) + "/secret"
	os.WriteFile(secret, []byte("x"), 0o600)
	os.Remove(home + "/tor/torrc")
	os.Symlink(secret, home+"/tor/torrc")
	if _, err := setupOnion("ana", d, "apache", pub, sec); err == nil || string(mustRead(t, secret)) != "x" {
		t.Errorf("torrc link followed: %v", err)
	}
	os.RemoveAll(home + "/tor")
	os.MkdirAll(filepath.Dir(home)+"/else", 0o755)
	os.Symlink(filepath.Dir(home)+"/else", home+"/tor")
	if _, err := setupOnion("ana", d, "apache", pub, sec); err == nil {
		t.Error("tor folder link followed")
	}
	if ents, _ := os.ReadDir(filepath.Dir(home) + "/else"); len(ents) > 0 {
		t.Error("wrote outside of the account")
	}
}

// Tor has to take the files as they are and keep the address
func TestOnionWithRealTor(t *testing.T) {
	bin, err := exec.LookPath("tor")
	u, uerr := user.Lookup("debian-tor")
	if err != nil || uerr != nil || os.Getuid() != 0 {
		t.Skip("needs tor and root")
	}
	home, _ := onionHomeDir(t)
	for p := filepath.Dir(home); p != "/tmp" && p != "/"; p = filepath.Dir(p) {
		os.Chmod(p, 0o755)
	}
	var uid, gid int
	fmt.Sscan(u.Uid, &uid)
	fmt.Sscan(u.Gid, &gid)
	os.Chown(home, uid, gid)
	var ds []string
	for range 2 {
		d, pub, sec := newOnionT(t)
		if _, err := setupOnion("ana", d, "127.0.0.1", pub, sec); err != nil {
			t.Fatal(err)
		}
		// tor writes it again from the keys
		os.Remove(home + "/tor/hidden_service/" + strings.TrimSuffix(d, ".onion") + "/hostname")
		ds = append(ds, d)
	}
	rc := strings.ReplaceAll(string(mustRead(t, home+"/tor/torrc")), "/var/lib/tor/", home+"/tor/")
	os.MkdirAll(home+"/data", 0o700)
	os.Chown(home+"/data", uid, gid)
	os.WriteFile(home+"/rc", []byte(rc+"DataDirectory "+home+"/data\nSocksPort 0\nDisableNetwork 1\n"), 0o644)
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	c := exec.CommandContext(ctx, bin, "-f", home+"/rc")
	c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}}
	out, _ := c.CombinedOutput()
	if strings.Contains(string(out), "[err]") || ctx.Err() == nil {
		t.Fatalf("tor stopped:\n%s", out)
	}
	for _, d := range ds {
		if got := strings.TrimSpace(string(mustRead(t, home+"/tor/hidden_service/"+strings.TrimSuffix(d, ".onion")+"/hostname"))); got != d {
			t.Errorf("tor serves %s, not %s", got, d)
		}
	}
}

func mustRead(t *testing.T, f string) []byte {
	t.Helper()
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// a restored account must not announce an address that stayed with another account
func TestForgetOnions(t *testing.T) {
	base := t.TempDir()
	old := torHome
	torHome = func(ctx string) string { return base + "/" + ctx }
	t.Cleanup(func() { torHome = old })
	if err := os.MkdirAll(base+"/ana/tor", 0o755); err != nil {
		t.Fatal(err)
	}
	if HasOnions("ana") {
		t.Fatal("no torrc, but it has hidden services")
	}
	if err := ForgetOnions("ana"); err != nil {
		t.Fatal(err)
	}
	torrc := "Log notice stdout\n" + torrcWith(torrcWith("", "one", "nginx"), "two", "nginx") + "HiddenServiceDir /var/lib/tor/hidden_service/\nHiddenServicePort 80 nginx:80\n\nSocksPort 0\n"
	if err := os.WriteFile(base+"/ana/tor/torrc", []byte(torrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if !HasOnions("ana") {
		t.Fatal("hidden services not found")
	}
	if err := ForgetOnions("ana"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(base + "/ana/tor/torrc")
	if got := string(b); got != "Log notice stdout\nSocksPort 0\n" || HasOnions("ana") {
		t.Fatalf("%q", got)
	}
}
