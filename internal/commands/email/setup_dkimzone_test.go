package email

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSuAddDKIMToZone(t *testing.T) {
	oldZone, oldKey := suZoneDir, suDKIMDir
	t.Cleanup(func() { suZoneDir, suDKIMDir = oldZone, oldKey })
	dir := t.TempDir()
	suZoneDir, suDKIMDir = dir+"/zones/", dir+"/keys/"
	os.MkdirAll(suZoneDir, 0o755)
	os.MkdirAll(suDKIMDir+"example.com", 0o755)
	os.WriteFile(suDKIMDir+"example.com/mail.txt", []byte("mail._domainkey\tIN\tTXT\t( \"v=DKIM1; k=rsa; \"\n\t  \"p=AAAA\" )  ; ----- DKIM key mail for example.com\n"), 0o600)
	zone := filepath.Join(suZoneDir, "example.com.zone")
	os.WriteFile(zone, []byte("@ IN SOA ns1. root. ( 2020010101 ; Serial number\n@ IN NS ns1.example.net.\n"), 0o644)

	suAddDKIMToZone("example.com")
	got, _ := os.ReadFile(zone)
	if !strings.Contains(string(got), "mail._domainkey\t14400\tIN\tTXT") || !strings.Contains(string(got), "@ IN NS ns1.example.net.\n") || strings.Contains(string(got), "2020010101") {
		t.Fatalf("zone after add:\n%s", got)
	}

	suAddDKIMToZone("example.com")
	again, _ := os.ReadFile(zone)
	if string(again) != string(got) {
		t.Fatal("second run changed the zone")
	}

	// no zone here, nothing is created
	suAddDKIMToZone("other.com")
	if _, err := os.Stat(filepath.Join(suZoneDir, "other.com.zone")); err == nil {
		t.Fatal("created a zone")
	}
	suAddDKIMToZone("../example.com")
}

func TestSuBumpSerial(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	zone := func(s string) string { return "@ IN SOA ns1. root. (\n\t" + s + "\t; Serial number\n\t1h ; Refresh\n" }
	cases := map[string]string{
		"2026120901": "2026121001", // older day starts today at 01
		"2026121001": "2026121002", // same day counts up
		"2026121099": "2026121100", // never goes back, even past 99
		"2027010105": "2027010106", // a serial ahead of the clock keeps going up
	}
	for in, want := range cases {
		if got := suBumpSerial(zone(in), now); got != zone(want) {
			t.Errorf("%s: got %q", in, got)
		}
	}
	if got := suBumpSerial("@ IN NS ns1.\n", now); got != "@ IN NS ns1.\n" {
		t.Errorf("zone without serial changed: %q", got)
	}
}
