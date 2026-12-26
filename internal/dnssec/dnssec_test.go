package dnssec

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const testZone = "$TTL 1h\n@ IN SOA ns1.x.com. root.x.com. (\n 2026010101 ; Serial number\n 1h\n 15m\n 30d\n 1h )\n@ IN NS ns1.x.com.\n@ IN A 192.0.2.1\n"

func TestZones(t *testing.T) {
	old := named
	defer func() { named = old }()
	named = t.TempDir() + "/named.conf.local"
	os.WriteFile(named, []byte(`zone "a.com" IN { type master; file "/etc/bind/zones/a.com.zone.signed"; };
zone "b.com" IN { type master; file "/etc/bind/zones/b.com.zone"; };
`), 0o644)
	if z := Zones(); len(z) != 1 || z[0] != "a.com" || Enabled("b.com") {
		t.Fatalf("got %v", z)
	}
}

// signs with the real dnssec-signzone when it's there
func TestRefresh(t *testing.T) {
	if _, err := exec.LookPath("dnssec-signzone"); err != nil {
		t.Skip("no BIND tools")
	}
	oldDir, oldRun := dir, run
	defer func() { dir, run = oldDir, oldRun }()
	dir = t.TempDir() + "/"
	sh := func(script string) (string, error) {
		out, err := exec.Command("bash", "-c", script).CombinedOutput()
		return string(out), err
	}
	run = sh
	path := dir + "t.com.zone"
	if out, err := sh("cd " + dir + " && dnssec-keygen -a RSASHA256 -b 2048 -n ZONE t.com && dnssec-keygen -a RSASHA256 -b 2048 -f KSK -n ZONE t.com"); err != nil {
		t.Fatal(out)
	}
	inc := ""
	keys, _ := os.ReadDir(dir)
	for _, k := range keys {
		if strings.HasSuffix(k.Name(), ".key") {
			inc += "$INCLUDE " + k.Name() + "\n"
		}
	}
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s+inc), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	refresh := func(want bool) {
		t.Helper()
		if did, err := Refresh("t.com"); err != nil || did != want {
			t.Fatalf("signed %v, want %v: %v", did, want, err)
		}
	}
	write(testZone)
	refresh(true)
	refresh(false)
	if out, err := sh("cd " + dir + " && dnssec-verify -o t.com t.com.zone.signed"); err != nil {
		t.Fatal(out)
	}

	// an edit reaches the signed file
	time.Sleep(20 * time.Millisecond)
	write(strings.Replace(testZone, "2026010101", "2026010105", 1) + "new IN A 192.0.2.7\n")
	refresh(true)
	if s := read(path + ".signed"); !strings.Contains(s, "192.0.2.7") || !strings.Contains(s, "2026010106") {
		t.Fatal("the edit isn't in the signed zone")
	}

	// old signatures: signed again, with a higher serial
	old := time.Now().Add(-8 * 24 * time.Hour)
	os.Chtimes(path, old.Add(-time.Hour), old.Add(-time.Hour))
	os.Chtimes(path+".signed", old, old)
	refresh(true)
	if strings.Contains(read(path), "2026010105") {
		t.Fatal("the serial wasn't raised")
	}
	refresh(false)

	// a zone BIND refuses keeps its last signed file
	good := read(path + ".signed")
	time.Sleep(20 * time.Millisecond)
	write(testZone + "bad IN A nope\n")
	if _, err := Refresh("t.com"); err == nil || read(path+".signed") != good {
		t.Fatalf("a broken zone: %v", err)
	}
}

func TestNewKeys(t *testing.T) {
	if _, err := exec.LookPath("dnssec-keygen"); err != nil {
		t.Skip("no BIND tools")
	}
	oldDir, oldRun := dir, run
	defer func() { dir, run = oldDir, oldRun }()
	dir = t.TempDir() + "/"
	run = func(script string) (string, error) {
		out, err := exec.Command("bash", "-c", script).CombinedOutput()
		return string(out), err
	}
	// a key left from a deleted domain isn't used
	if out, err := run("cd " + dir + " && dnssec-keygen -a NSEC3RSASHA1 -b 2048 -n ZONE t.com"); err != nil {
		t.Fatal(out)
	}
	keys, err := NewKeys("t.com")
	if err != nil || len(keys) != 2 {
		t.Fatalf("got %v %v", keys, err)
	}
	os.WriteFile(dir+"t.com.zone", []byte(testZone+"$INCLUDE "+keys[0]+".key\n$INCLUDE "+keys[1]+".key\n"), 0o644)
	if err := Sign("t.com"); err != nil {
		t.Fatal(err)
	}
	if out, err := run("cd " + dir + " && dnssec-verify -o t.com t.com.zone.signed"); err != nil {
		t.Fatal(out)
	}
	// one DS record for the registrar: algorithm 13, SHA-256
	ds, _ := os.ReadFile(dir + "dsset-t.com.")
	if strings.Count(string(ds), " DS ") != 1 || !strings.Contains(string(ds), " 13 2 ") {
		t.Fatalf("DS records: %s", ds)
	}
	if _, err := NewKeys("bad..name"); err == nil {
		t.Fatal("no error for a bad name")
	}
}
