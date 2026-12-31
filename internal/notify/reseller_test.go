package notify

import (
	"strings"
	"testing"
	"time"

	"opencli/internal/conf"
)

func TestResellerNotifications(t *testing.T) {
	old := ResellerDir
	ResellerDir = t.TempDir()
	defer func() { ResellerDir = old }()
	since := time.Now().Add(-time.Hour)
	same := func(want string) func(string) bool { return func(m string) bool { return m == want } }
	add := func(name, title, msg string) bool {
		return AddReseller(name, "ssl", "warning", title, msg, "demo", since, same(msg))
	}
	if !add("alfa", "T", "one") || add("alfa", "T", "one") {
		t.Fatal("the same problem is reported once")
	}
	if !add("alfa", "T", "two") || !add("beta", "T", "one") {
		t.Fatal("another problem or another reseller is a new one")
	}
	raw := conf.Read(ResellerLog("alfa"))
	if strings.Count(raw, "\n") != 2 || !strings.Contains(raw, `"count":2`) || !strings.Contains(raw, `"account":"demo"`) {
		t.Fatalf("unexpected log: %s", raw)
	}
	ResolveReseller("alfa", "T")
	if strings.Count(conf.Read(ResellerLog("alfa")), "resolved_at") != 2 || strings.Contains(conf.Read(ResellerLog("beta")), "resolved_at") {
		t.Fatal("only this reseller's entries are resolved")
	}
	if !add("alfa", "T", "one") {
		t.Fatal("a problem that came back is new")
	}
}
