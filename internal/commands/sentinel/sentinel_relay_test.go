package sentinel

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAlertsGoThroughTheMaster(t *testing.T) {
	oldDir, oldHook, oldMail, oldHost := clusterDir, webhookURL, emailAlert, hostname
	t.Cleanup(func() {
		clusterDir, webhookURL, emailAlert, hostname, relayFrom, relayIP = oldDir, oldHook, oldMail, oldHost, "", ""
	})
	clusterDir, emailAlert, relayFrom = t.TempDir(), "no", ""
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = append(sent, string(b))
	}))
	defer srv.Close()
	webhookURL = srv.URL
	r := &run{out: io.Discard}
	seen, outbox := filepath.Join(clusterDir, "master_seen"), filepath.Join(clusterDir, "outbox.jsonl")

	os.WriteFile(seen, nil, 0o600)
	r.sendNotification("critical", "MySQL is down", "It does not answer")
	raw, _ := os.ReadFile(outbox)
	if len(sent) != 0 || strings.Count(string(raw), "\n") != 1 || !strings.Contains(string(raw), "MySQL is down") {
		t.Fatalf("sent %v, outbox %s", sent, raw)
	}
	r.sendLeftovers()
	if len(sent) != 0 {
		t.Fatal("the master still listens, nothing to send here")
	}

	old := time.Now().Add(-masterSilent - time.Second)
	os.Chtimes(seen, old, old)
	r.sendLeftovers()
	if len(sent) != 1 || !strings.Contains(sent[0], "MySQL is down") || isFile(outbox) {
		t.Fatalf("leftovers: %v", sent)
	}

	sent = nil
	if r.relay("bad\nname", "", strings.NewReader("[]")) != 1 || r.relay("ana", "", strings.NewReader("nope")) != 1 {
		t.Fatal("bad input must fail")
	}
	if r.relay("ana.example.com", "203.0.113.9", strings.NewReader(`[{"severity":"critical","title":"Disk\\n full","message":"91%"}]`)) != 0 || len(sent) != 1 || !strings.Contains(sent[0], "[ana.example.com (203.0.113.9)] Disk") || !strings.Contains(sent[0], "91%") {
		t.Fatalf("relay: %v", sent)
	}
}
