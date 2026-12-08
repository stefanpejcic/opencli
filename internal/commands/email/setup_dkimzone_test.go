package email

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	os.WriteFile(zone, []byte("@ IN NS ns1.example.net.\n"), 0o644)

	suAddDKIMToZone("example.com")
	got, _ := os.ReadFile(zone)
	if !strings.Contains(string(got), "mail._domainkey\t14400\tIN\tTXT") || !strings.HasPrefix(string(got), "@ IN NS ns1.example.net.\n") {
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
