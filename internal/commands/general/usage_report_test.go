package general

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func usageServer(t *testing.T, config string) string {
	t.Helper()
	dir := t.TempDir()
	saved := []string{usageReportURL, usageConfig, usageDir, usageHome, usageFeaturesJSON, usagePluginsList, usageRootEnv}
	savedNow, savedRows, savedSleep := usageNow, usageAccountRows, usageSleep
	t.Cleanup(func() {
		usageReportURL, usageConfig, usageDir, usageHome, usageFeaturesJSON, usagePluginsList, usageRootEnv = saved[0], saved[1], saved[2], saved[3], saved[4], saved[5], saved[6]
		usageNow, usageAccountRows, usageSleep = savedNow, savedRows, savedSleep
	})
	usageConfig, usageDir, usageHome = filepath.Join(dir, "openpanel.config"), filepath.Join(dir, "usage"), filepath.Join(dir, "home")
	usageFeaturesJSON, usagePluginsList, usageRootEnv = filepath.Join(dir, "features.json"), filepath.Join(dir, "plugins.yml"), filepath.Join(dir, ".env")
	os.MkdirAll(usageDir, 0o755)
	os.MkdirAll(filepath.Join(usageHome, "ana"), 0o755)
	os.WriteFile(filepath.Join(usageHome, "ana", "analytics.optout"), nil, 0o644)
	os.WriteFile(usageConfig, []byte(config), 0o644)
	os.WriteFile(usageFeaturesJSON, []byte(`[{"name":"dns"},{"name":"wordpress"}]`), 0o644)
	os.WriteFile(usagePluginsList, []byte("# folder  text\nplugins:\n  - folder: bootstrap\n    name: Bootstrap Plugin\n"), 0o644)
	os.WriteFile(usageRootEnv, []byte(`VERSION="2.0.40"`+"\n"), 0o644)
	usageNow = func() time.Time { return time.Date(2026, 12, 22, 5, 10, 0, 0, time.Local) }
	usageAccountRows = func() ([][]string, error) {
		return [][]string{{"1", "mark"}, {"2", "philip"}, {"3", "ana"}}, nil
	}
	return dir
}

func usageDay(t *testing.T, day, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(usageDir, day+".json"), []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
}

const usageOn = "enabled_modules=\"wordpress,dns,acme-hosting,bootstrap,favorites\"\nkey=enterprise-secret\nusage_stats=on\nusage_stats_share=on\n"

func TestUsagePayloadHasNothingPersonal(t *testing.T) {
	usageServer(t, usageOn)
	usageDay(t, "2026-12-21", `{"dns":{"1":{"session":[3,1,0],"jwt":[2,2,1]},"2":{"session":[1,0,0]},"3":{"session":[90,0,0]},"99":{"session":[7,0,0]}},
		"acme-hosting":{"1":{"session":[4,0,0]}},"websites":{"2":{"session":[0,0,2]}},"dashboard":{"1":{"session":[9,0,0]}}}`)
	p, err := usagePayloadFor("2026-12-21")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	for _, private := range []string{"acme", "secret", "mark", "philip", "ana"} {
		if strings.Contains(string(raw), private) {
			t.Errorf("%q is in the report: %s", private, raw)
		}
	}
	if p.Edition != "enterprise" || p.Version != "2.0.40" || p.Accounts != "1-20" || p.ActiveUsers != 2 || p.OptedOut != 1 {
		t.Errorf("payload %s", raw)
	}
	if !slices.Equal(p.Enabled, []string{"bootstrap", "dns", "plugin:other", "wordpress"}) {
		t.Errorf("enabled %v", p.Enabled)
	}
	dns := p.Features["dns"]
	if len(p.Features) != 3 || dns.Users != 2 || dns.Uses != 6 || dns.Writes != 3 || dns.Errors != 1 || dns.Via["session"] != 4 || dns.Via["jwt"] != 2 {
		t.Errorf("features %s", raw)
	}
	if w := p.Features["websites"]; w.Users != 0 || w.Errors != 2 {
		t.Errorf("websites %+v", w)
	}
}

func TestUsageReportNeedsBothSettingsAndAnAddress(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer srv.Close()
	for _, c := range []struct{ config, url string }{
		{"usage_stats=on\nusage_stats_share=off\n", srv.URL},
		{"usage_stats=on\n", srv.URL},
		{"usage_stats=off\nusage_stats_share=on\n", srv.URL},
		{usageOn, ""},
	} {
		usageServer(t, c.config)
		usageReportURL = c.url
		usageDay(t, "2026-12-21", `{"dns":{"1":{"session":[3,1,0]}}}`)
		os.WriteFile(usageSentFile(), []byte("2026-12-20\n"), 0o640)
		os.WriteFile(usageIDFile(), []byte("old-id\n"), 0o640)
		if code := usageReport(nil); code != 0 {
			t.Errorf("%+v: exit %d", c, code)
		}
		if _, err := os.Stat(usageIDFile()); (err == nil) != (c.url == "") {
			t.Errorf("%+v: id kept: %v", c, err == nil)
		}
	}
	if hits != 0 {
		t.Fatalf("%d requests were sent", hits)
	}
}

func TestUsageReportCatchesUp(t *testing.T) {
	usageServer(t, usageOn)
	var days, ids []string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p usagePayload
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &p); err != nil || r.Method != http.MethodPost {
			t.Errorf("%s %s: %v", r.Method, b, err)
		}
		w.WriteHeader(status)
		if status == http.StatusOK {
			days, ids = append(days, p.Day), append(ids, p.InstallID)
		}
	}))
	defer srv.Close()
	usageReportURL = srv.URL
	for _, d := range []string{"2026-12-10", "2026-12-16", "2026-12-19", "2026-12-21"} {
		usageDay(t, d, `{"dns":{"1":{"session":[3,1,0]}}}`)
	}

	// the day before the admin agreed isn't sent
	if code := usageReport(nil); code != 0 || len(days) != 0 {
		t.Fatalf("first run: exit %d, sent %v", code, days)
	}
	os.WriteFile(usageSentFile(), []byte("2026-12-09\n"), 0o640)
	status = http.StatusBadGateway
	if code := usageReport(nil); code != 1 || strings.TrimSpace(read(t, usageSentFile())) == "2026-12-21" {
		t.Fatalf("a refused report counted as sent: exit %d", code)
	}
	status = http.StatusOK
	if code := usageReport(nil); code != 0 || !slices.Equal(days, []string{"2026-12-16", "2026-12-19", "2026-12-21"}) {
		t.Fatalf("exit %d, sent %v", code, days)
	}
	if ids[0] != ids[2] || len(ids[0]) != 36 || ids[0] != strings.TrimSpace(read(t, usageIDFile())) {
		t.Fatalf("ids %v", ids)
	}
	var waited time.Duration
	usageSleep = func(d time.Duration) { waited = d }
	if usageReport([]string{"--wait"}); len(days) != 3 || waited <= 0 || waited > 30*time.Minute {
		t.Fatalf("sent twice: %v, waited %s", days, waited)
	}
}

func TestUsageReportWaitsForTheDatabase(t *testing.T) {
	usageServer(t, usageOn)
	usageReportURL = "http://127.0.0.1:1"
	usageAccountRows = func() ([][]string, error) { return nil, errors.New("down") }
	usageDay(t, "2026-12-21", `{"dns":{"1":{"session":[3,1,0]}}}`)
	os.WriteFile(usageSentFile(), []byte("2026-12-20\n"), 0o640)
	if code := usageReport(nil); code != 1 || strings.TrimSpace(read(t, usageSentFile())) != "2026-12-20" {
		t.Fatalf("exit %d", code)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
