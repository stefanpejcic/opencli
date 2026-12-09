package crowdsec

import (
	"strings"
	"testing"
)

func TestLocalConfigNewFile(t *testing.T) {
	got := localConfig("", 818, true)
	if !strings.Contains(got, "listen_uri: 127.0.0.1:818") || !strings.Contains(got, "sharing: true") {
		t.Fatalf("unexpected config:\n%s", got)
	}
}

func TestLocalConfigKeepsAdminKeys(t *testing.T) {
	old := "# mine\napi:\n  server:\n    listen_uri: 127.0.0.1:8189\n    online_client:\n      sharing: true\n    log_level: debug\ncommon:\n  log_max_size: 50\n"
	got := localConfig(old, 819, false)
	for _, want := range []string{"# mine", "listen_uri: 127.0.0.1:819\n", "sharing: false\n", "log_level: debug", "log_max_size: 50"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "8189") {
		t.Fatalf("old port left behind:\n%s", got)
	}
}

func TestLocalConfigAppendsWhenNoAPISection(t *testing.T) {
	got := localConfig("common:\n  log_max_size: 50\n", 818, true)
	if !strings.HasPrefix(got, "common:\n  log_max_size: 50\napi:\n") || !strings.Contains(got, "listen_uri: 127.0.0.1:818") {
		t.Fatalf("unexpected config:\n%s", got)
	}
}
