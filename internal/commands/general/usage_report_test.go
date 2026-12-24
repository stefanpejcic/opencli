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
	saved := []string{usageReportURL, usageConfig, usageDir, usageHome, usageFeaturesJSON, usagePluginsList, usageRootEnv, usageStateDir}
	savedNow, savedRows, savedSleep := usageNow, usageAccountRows, usageSleep
	t.Cleanup(func() {
		usageReportURL, usageConfig, usageDir, usageHome, usageFeaturesJSON, usagePluginsList, usageRootEnv, usageStateDir = saved[0], saved[1], saved[2], saved[3], saved[4], saved[5], saved[6], saved[7]
		usageNow, usageAccountRows, usageSleep = savedNow, savedRows, savedSleep
	})
	usageConfig, usageDir, usageHome = filepath.Join(dir, "openpanel.config"), filepath.Join(dir, "usage"), filepath.Join(dir, "home")
	usageFeaturesJSON, usagePluginsList, usageRootEnv = filepath.Join(dir, "features.json"), filepath.Join(dir, "plugins.yml"), filepath.Join(dir, ".env")
	usageStateDir = filepath.Join(dir, "report")
	os.MkdirAll(usageDir, 0o755)
	os.MkdirAll(usageStateDir, 0o755)
	os.MkdirAll(filepath.Join(usageHome, "ana"), 0o755)
	os.WriteFile(filepath.Join(usageHome, "ana", "analytics.optout"), nil, 0o644)
	os.WriteFile(usageConfig, []byte(config), 0o644)
	os.WriteFile(usageFeaturesJSON, []byte(`[{"name":"dns"},{"name":"wordpress"}]`), 0o644)
	os.WriteFile(usagePluginsList, []byte("# folder  text\nplugins:\n  - folder: bootstrap\n    name: Bootstrap Plugin\n"), 0o644)
	os.WriteFile(usageRootEnv, []byte(`VERSION="2.0.40"`+"\n"), 0o644)
	oldMail, oldRows, oldOS, oldState := usageMailAccounts, usageRows, usageOSRelease, usageClusterState
	t.Cleanup(func() {
		usageMailAccounts, usageRows, usageOSRelease, usageClusterState = oldMail, oldRows, oldOS, oldState
	})
	usageMailAccounts, usageOSRelease, usageClusterState = filepath.Join(dir, "accounts.cf"), filepath.Join(dir, "os-release"), filepath.Join(dir, "state.json")
	usageRows = func(sql string) ([][]string, error) {
		switch {
		case strings.Contains(sql, "FROM plans"):
			return [][]string{{"4", "1", "2"}}, nil
		case strings.Contains(sql, "FROM sites"):
			return [][]string{{"1", "wordpress", "6.9.1"}, {"1", "NodeJS", "acme"}, {"2", "acme-shop", "1"}, {"3", "wordpress", "6.8"}}, nil
		}
		return [][]string{{"1", "mark-shop.com", "8.4"}, {"1", "philip.rs", "8.4"}, {"2", "acme.c0m", "acme"}, {"3", "ana.net", "8.2"}}, nil
	}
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

// a Monday, the days in the tests are from its week
var usageWeek = time.Date(2026, 12, 21, 0, 0, 0, 0, time.Local)

const usageOn = "enabled_modules=\"wordpress,dns,acme-hosting,bootstrap,favorites\"\nkey=enterprise-secret\nusage_stats=on\nusage_stats_share=on\n"

// the panel owns the folder, a link in it must not make root read something else
func TestUsageDayIsNotReadThroughALink(t *testing.T) {
	dir := usageServer(t, usageOn)
	other := filepath.Join(dir, "other.json")
	os.WriteFile(other, []byte(`{"dns":{"1":{"session":[3,1,0]}}}`), 0o600)
	os.Symlink(other, filepath.Join(usageDir, "2026-12-21.json"))
	if p, err := usagePayloadFor(usageWeek); err != nil || len(p.Features) != 0 {
		t.Errorf("read through a link: %+v, %v", p, err)
	}
}

func TestUsagePayloadHasNothingPersonal(t *testing.T) {
	usageServer(t, usageOn)
	usageDay(t, "2026-12-21", `{"dns":{"1":{"session":[3,1,0],"jwt":[2,2,1]},"2":{"session":[1,0,0]},"3":{"session":[90,0,0]},"99":{"session":[7,0,0]}},
		"acme-hosting":{"1":{"session":[4,0,0]}},"websites":{"2":{"session":[0,0,2]}},"dashboard":{"1":{"session":[9,0,0]}}}`)
	p, err := usagePayloadFor(usageWeek)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	for _, private := range []string{"acme", "secret", "mark", "philip", "ana"} {
		if strings.Contains(string(raw), private) {
			t.Errorf("%q is in the report: %s", private, raw)
		}
	}
	if p.Edition != "enterprise" || p.Version != "2.0.40" || p.ActiveUsers != 2 || p.OptedOut != 1 {
		t.Errorf("payload %s", raw)
	}
	if m := p.Totals.ModulesPerUser; len(m) != 1 || m["1-3"] != 2 {
		t.Errorf("modules per user %v", m)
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

func TestUsageTotals(t *testing.T) {
	usageServer(t, usageOn)
	os.WriteFile(usageMailAccounts, []byte("info@mark-shop.com|{SHA512}x\nana@ana.net|{SHA512}x\nold@gone.org|x\n"), 0o600)
	os.WriteFile(usageOSRelease, []byte("ID=debian\nVERSION_ID=\"13\"\n"), 0o644)
	os.WriteFile(usageClusterState, []byte(`{"role": "master"}`), 0o644)
	os.MkdirAll(filepath.Join(usageHome, "mark"), 0o755)
	os.MkdirAll(filepath.Join(usageHome, "philip"), 0o755)
	os.WriteFile(filepath.Join(usageHome, "mark", ".env"), []byte("WEB_SERVER=\"nginx\"\nMYSQL_TYPE=\"mariadb\"\nREDIS_VERSION=\"8.6.9-alpine\"\nNGINX_VERSION=acme-build\nACME_VERSION=1\n"), 0o644)
	os.WriteFile(filepath.Join(usageHome, "philip", ".env"), []byte("WEB_SERVER=\"acme\"\n"), 0o644)
	// nobody opened the panel that week, the numbers still go
	p, err := usagePayloadFor(usageWeek)
	if err != nil {
		t.Fatal(err)
	}
	p.Totals.Arch, p.Totals.CPUCores, p.Totals.RAMGB = "amd64", 4, 8
	raw, _ := json.Marshal(p.Totals)
	// ana opted out, so only the number of users has that account
	want := `{"users":3,"resellers":1,"plans":4,"domains":3,"websites":3,"mail_server":true,"mailboxes":1,"cluster":"master","os":"debian 13","arch":"amd64","cpu_cores":4,"ram_gb":8,"two_factor":2,"auto_update":false,"own_theme":false,` +
		`"site_types":{"nodejs":1,"other":1,"wordpress":1},"app_versions":{"nodejs:other":1,"wordpress:6.9.1":1},"domain_endings":{"com":1,"other":1,"rs":1},"php_versions":{"8.4":2,"other":1},"web_servers":{"nginx":1,"other":1},"databases":{"mariadb":1},"images":{"nginx:other":1,"redis:8.6.9-alpine":1},"domains_per_user":{"1":1,"2-5":1},"modules_per_user":{}}`
	if string(raw) != want {
		t.Errorf("got  %s\nwant %s", raw, want)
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
		os.WriteFile(usageSentFile(), []byte("2026-11-30\n"), 0o640)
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

func TestUsageReportIsSentOnceAWeek(t *testing.T) {
	usageServer(t, usageOn)
	var got []usagePayload
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p usagePayload
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &p); err != nil || r.Method != http.MethodPost {
			t.Errorf("%s %s: %v", r.Method, b, err)
		}
		w.WriteHeader(status)
		if status == http.StatusOK {
			got = append(got, p)
		}
	}))
	defer srv.Close()
	usageReportURL = srv.URL
	// the Sunday before and the Monday after belong to other weeks
	usageDay(t, "2026-12-27", `{"dns":{"1":{"session":[50,0,0]}}}`)
	usageDay(t, "2026-12-28", `{"dns":{"1":{"session":[3,1,0]}}}`)
	usageDay(t, "2026-12-30", `{broken`)
	usageDay(t, "2027-01-03", `{"dns":{"1":{"session":[2,0,0]},"2":{"session":[1,0,0]}}}`)
	usageDay(t, "2027-01-04", `{"dns":{"1":{"session":[70,0,0]}}}`)
	at := func(month time.Month, day int) {
		usageNow = func() time.Time { return time.Date(2026, month, day, 5, 10, 0, 0, time.Local) }
	}

	// nothing goes out in the week sharing starts, day 34 is Sunday January 3
	for _, day := range []int{29, 34} {
		at(12, day)
		if code := usageReport(nil); code != 0 || len(got) != 0 {
			t.Fatalf("Dec %d: exit %d, sent %v", day, code, got)
		}
	}
	at(13, 4)
	status = http.StatusBadGateway
	if code := usageReport(nil); code != 1 || strings.TrimSpace(read(t, usageSentFile())) != "2026-12-21" {
		t.Fatalf("a refused report counted as sent: exit %d", code)
	}
	status = http.StatusOK
	var waited time.Duration
	usageSleep = func(d time.Duration) { waited += d }
	at(13, 6)
	if code := usageReport([]string{"--wait"}); code != 0 || len(got) != 1 || waited <= 0 || waited > 30*time.Minute {
		t.Fatalf("exit %d, sent %v, waited %s", code, got, waited)
	}
	if dns := got[0].Features["dns"]; got[0].Week != "2026-12-28" || dns.Uses != 6 || dns.Users != 2 || got[0].ActiveUsers != 2 {
		t.Fatalf("report %+v, dns %+v", got[0], dns)
	}
	if id := got[0].InstallID; len(id) != 36 || id != strings.TrimSpace(read(t, usageIDFile())) {
		t.Fatalf("id %q", id)
	}
	waited = 0
	if usageReport([]string{"--wait"}); len(got) != 1 || waited != 0 {
		t.Fatalf("sent twice or waited for nothing: %d reports, %s", len(got), waited)
	}
}

func TestUsageReportRemovesOldCounts(t *testing.T) {
	usageServer(t, "usage_stats=off\nusage_stats_share=off\n")
	for _, d := range []string{"2026-09-01", "2026-12-21"} {
		usageDay(t, d, `{}`)
	}
	usageReport(nil)
	left, _ := filepath.Glob(filepath.Join(usageDir, "*.json"))
	if len(left) != 1 || filepath.Base(left[0]) != "2026-12-21.json" {
		t.Fatalf("left %v", left)
	}
}

func TestUsageReportWaitsForTheDatabase(t *testing.T) {
	usageServer(t, usageOn)
	usageReportURL = "http://127.0.0.1:1"
	usageAccountRows = func() ([][]string, error) { return nil, errors.New("down") }
	usageDay(t, "2026-12-21", `{"dns":{"1":{"session":[3,1,0]}}}`)
	os.WriteFile(usageSentFile(), []byte("2026-11-30\n"), 0o640)
	if code := usageReport(nil); code != 1 || strings.TrimSpace(read(t, usageSentFile())) != "2026-11-30" {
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
