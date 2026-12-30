package sentinel

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"opencli/internal/ojson"
)

func logLine(at time.Time, ip, method, uri string, status int, agent string) string {
	return fmt.Sprintf(`{"ts":%d.5,"request":{"remote_ip":"%s","method":"%s","uri":"%s","headers":{"User-Agent":["%s"]}},"size":100,"status":%d}`, at.Unix(), ip, method, uri, agent, status) + "\n"
}

func TestRecentHits(t *testing.T) {
	base, now := t.TempDir(), time.Now()
	write := func(domain, body string) {
		_ = os.MkdirAll(filepath.Join(base, domain), 0o755)
		if err := os.WriteFile(filepath.Join(base, domain, "access.log"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := strings.Repeat(logLine(now.Add(-time.Hour), "192.0.2.1", "GET", "/old", 200, "x"), 30)
	write("a.com", old+strings.Repeat(logLine(now, "192.0.2.1", "POST", "/wp-login.php?token=secret", 403, "python"), 90)+logLine(now, "192.0.2.2", "GET", "/", 200, "Firefox")+"not json\n")
	write("b.com", strings.Repeat(logLine(now, "192.0.2.1", "GET", "/.env", 404, "python"), 10))
	hits, partial := recentHits(base, now.Add(-10*time.Minute))
	if len(hits) != 101 || partial {
		t.Fatalf("%d hits, partial %v", len(hits), partial)
	}
	d := describe(hits, "192.0.2.1", partial)
	owners := map[string]string{"a.com": "ana"}
	got := ojson.Compact(d.object(owners))
	for _, want := range []string{`"requests":100,"refused":100,"bytes":10000`, `{"domain":"a.com","user":"ana","requests":90}`, `{"path":"POST /wp-login.php","domain":"a.com","requests":90,"status":403}`, `{"name":"python","requests":100}`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in %s", want, got)
		}
	}
	if strings.Contains(got, "secret") {
		t.Error("the query string must stay out")
	}
	if d.guess() != "Looks like password guessing on the WordPress login of a.com." {
		t.Error(d.guess())
	}
	if text := d.text(owners); !strings.Contains(text, "Websites: a.com (ana) 90, b.com 10") {
		t.Error(text)
	}
	if everyone := describe(hits, "", false); everyone.requests != 101 {
		t.Errorf("%+v", everyone)
	}
	if g := describe(hits, "192.0.2.9", false).guess(); !strings.Contains(g, "held open") {
		t.Error(g)
	}
	if g := describe(hits, "192.0.2.2", false).guess(); g != "" {
		t.Errorf("one request says nothing: %s", g)
	}
}

func TestTrafficGuess(t *testing.T) {
	var scan, bot, same []hit
	for i := range 400 {
		scan = append(scan, hit{domain: "a.com", ip: "1", path: fmt.Sprintf("GET /x%d.php", i), status: 404})
		bot = append(bot, hit{domain: "a.com", ip: "1", path: fmt.Sprintf("GET /p%d", i), status: 200, agent: "SomeBot/1.0"})
		same = append(same, hit{domain: "a.com", ip: "1", path: "GET /sale", status: 200, agent: "Firefox"})
	}
	for want, hits := range map[string][]hit{"weak spots": scan, "crawler": bot, "over and over: GET /sale": same} {
		if g := describe(hits, "1", false).guess(); !strings.Contains(g, want) {
			t.Errorf("want %q, got %q", want, g)
		}
	}
	if g := synGuess(tally{"192.0.2.1": 900, "192.0.2.2": 200}, 1100); !strings.Contains(g, "192.0.2.1") {
		t.Error(g)
	}
	many := tally{}
	for i := range 1000 {
		many[fmt.Sprint(i)] = 1
	}
	if g := synGuess(many, 1000); !strings.Contains(g, "fake") {
		t.Error(g)
	}
	for l, want := range map[string]string{"SYN-RECV 0 0 192.0.2.9:443 198.51.100.1:5555": "198.51.100.1", "ESTAB 0 0 [::1]:443 [::ffff:198.51.100.2]:5555": "198.51.100.2", "ESTAB 0 0 [::1]:443 [2001:db8::1]:5555": "2001:db8::1"} {
		if got := peerIP(l); got != want {
			t.Errorf("%s: %s", l, got)
		}
	}
}
