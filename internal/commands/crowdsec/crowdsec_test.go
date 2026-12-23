package crowdsec

import (
	"os"
	"path/filepath"
	"slices"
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

func TestListedIPs(t *testing.T) {
	f := filepath.Join(t.TempDir(), "list")
	os.WriteFile(f, []byte("# SSH Whitelist\n203.0.113.7\n198.51.100.0/24 # office\n\n203.0.113.7\ntcp|in|d=22|s=192.0.2.1\nnot-an-ip\n2001:db8::1\n"), 0o644)
	want := []string{"198.51.100.0/24", "2001:db8::1", "203.0.113.7"}
	if got := listedIPs(f); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := listedIPs(f + "-missing"); len(got) != 0 {
		t.Errorf("missing file gave %v", got)
	}
}
