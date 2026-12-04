package email

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"opencli/internal/conf"
)

func TestKeyFileKeepsTheFirstKey(t *testing.T) {
	p := filepath.Join(t.TempDir(), "k.key")
	a, err := keyFile(p)
	if err != nil || len(a) != 64 {
		t.Fatalf("%q %v", a, err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	if b, _ := keyFile(p); b != a {
		t.Error("key changed on second read")
	}
}

func TestGolubEnvKeepsSessionKey(t *testing.T) {
	dir := t.TempDir()
	golubEnvFile = filepath.Join(dir, "golub.env")
	golubSSOKey = filepath.Join(dir, "sso.key")
	dovecotKey = filepath.Join(dir, "dovecot.key")
	os.WriteFile(dovecotKey, []byte("masterpass\n"), 0o600)

	if err := golubWriteEnv(); err != nil {
		t.Fatal(err)
	}
	first, _ := conf.Raw(golubEnvFile, "GOLUB_SECRET_KEY")
	if err := golubWriteEnv(); err != nil {
		t.Fatal(err)
	}
	second, _ := conf.Raw(golubEnvFile, "GOLUB_SECRET_KEY")
	if first == "" || first != second {
		t.Fatalf("session key changed: %q -> %q", first, second)
	}
	env := conf.Read(golubEnvFile)
	sso, _ := os.ReadFile(golubSSOKey)
	for _, want := range []string{"GOLUB_MASTER_USER=openpanel", "GOLUB_MASTER_PASSWORD=masterpass", "GOLUB_SSO_SECRET=" + string(sso)} {
		if !strings.Contains(env, want) {
			t.Errorf("missing %q in\n%s", want, env)
		}
	}
	if st, _ := os.Stat(golubEnvFile); st.Mode().Perm() != 0o600 {
		t.Errorf("golub.env mode %v", st.Mode())
	}
}

const golubTestCompose = `services:
  roundcube:
    container_name: openadmin_roundcube
    extra_hosts: # opencli domain
      - "srv.example.com:203.0.113.5"
    environment:
      - ROUNDCUBEMAIL_DEFAULT_HOST=%RC%
  golub:
    container_name: openadmin_golub
    environment:
      - GOLUB_IMAP_HOST=%HOST%
      - GOLUB_IMAP_TLS=none
      - GOLUB_SMTP_HOST=mailserver
      - GOLUB_SMTP_TLS=none
`

func golubCompose(t *testing.T, rc, host string) string {
	p := filepath.Join(t.TempDir(), "compose.yml")
	os.WriteFile(p, []byte(strings.NewReplacer("%RC%", rc, "%HOST%", host).Replace(golubTestCompose)), 0o644)
	return p
}

func TestGolubSyncRoundcubeTLS(t *testing.T) {
	p := golubCompose(t, "ssl://srv.example.com", "mailserver")
	golubSyncRoundcube(p)
	golubSyncRoundcube(p)
	got := conf.Read(p)
	for _, want := range []string{"GOLUB_IMAP_HOST=srv.example.com", "GOLUB_SMTP_HOST=srv.example.com", "GOLUB_IMAP_TLS=implicit", "GOLUB_SMTP_TLS=implicit",
		"container_name: openadmin_golub\n    extra_hosts: # opencli domain\n      - \"srv.example.com:203.0.113.5\"\n    environment:"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Count(got, "extra_hosts:") != 2 {
		t.Errorf("pin added more than once:\n%s", got)
	}
}

func TestGolubSyncRoundcubeLeavesOthers(t *testing.T) {
	for _, c := range [][2]string{{"mailserver", "mailserver"}, {"ssl://srv.example.com", "custom.example.com"}} {
		p := golubCompose(t, c[0], c[1])
		before := conf.Read(p)
		golubSyncRoundcube(p)
		if conf.Read(p) != before {
			t.Errorf("rc=%s golub=%s changed:\n%s", c[0], c[1], conf.Read(p))
		}
	}
}
