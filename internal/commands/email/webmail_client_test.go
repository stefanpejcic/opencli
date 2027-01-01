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

func TestGolubEnvHasTheBrand(t *testing.T) {
	dir := t.TempDir()
	oldBrand, oldCompose := brandAppsEnv, webmailYML
	t.Cleanup(func() { brandAppsEnv, webmailYML = oldBrand, oldCompose })
	golubEnvFile = filepath.Join(dir, "golub.env")
	golubSSOKey = filepath.Join(dir, "sso.key")
	dovecotKey = filepath.Join(dir, "dovecot.key")
	brandAppsEnv = filepath.Join(dir, "brand-apps", "brand.env")
	webmailYML = filepath.Join(dir, "compose.yml")
	os.Mkdir(filepath.Dir(brandAppsEnv), 0o755)
	env := func() string {
		t.Helper()
		if _, err := golubEnv(); err != nil {
			t.Fatal(err)
		}
		return conf.Read(golubEnvFile)
	}
	os.WriteFile(golubEnvFile, []byte("GOLUB_BRAND_NAME=Mine\nGOLUB_BRAND_ACCENT=#112233\n"), 0o600)
	if got := env(); !strings.Contains(got, "GOLUB_BRAND_NAME=Mine\n") {
		t.Errorf("without branding in OpenAdmin the lines of the admin stay: %s", got)
	}
	os.WriteFile(brandAppsEnv, []byte("NAME=Acme Hosting\nLOGO=/brand/logo.svg\nLOGO_DARK=/brand/logo_dark.svg\nICON=/brand/favicon.png\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "brand-apps", "favicon.png"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "brand-apps", "logo.svg"), []byte("<svg/>"), 0o644)
	got := env()
	if !strings.Contains(got, "GOLUB_BRAND_NAME=Acme Hosting\n") || strings.Contains(got, "Mine") || !strings.Contains(got, "ACCENT=#112233") {
		t.Errorf("name: %s", got)
	}
	if strings.Contains(got, "GOLUB_BRAND_LOGO") {
		t.Errorf("a logo without the mount stops Golub: %s", got)
	}
	os.WriteFile(webmailYML, []byte("services:\n  golub:\n    volumes:\n      - /etc/openpanel/openpanel/brand-apps:/brand:ro\n"), 0o644)
	got = env()
	if !strings.Contains(got, "GOLUB_BRAND_LOGO=/brand/logo.svg\n") || strings.Contains(got, "LOGO_DARK") || !strings.Contains(got, "GOLUB_BRAND_ICON=/brand/favicon.png\n") {
		t.Errorf("only the logo that exists: %s", got)
	}
	os.WriteFile(brandAppsEnv, []byte("NAME=\nLOGO=\nLOGO_DARK=\n"), 0o644)
	if got = env(); strings.Contains(got, "BRAND_NAME") || strings.Contains(got, "LOGO") {
		t.Errorf("not cleared: %s", got)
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

func TestComposeImage(t *testing.T) {
	text := "services:\n  mailserver:\n    image: mailserver/docker-mailserver:15.1.0\n  # another image: no\n  roundcube: # webmail\n    image: roundcube/roundcubemail\n" +
		"  golub:\n    container_name: openadmin_golub\n    image: \"ghcr.io/stefanpejcic/golub:0.5.0\" # pinned\n  other:\n    image: ${X:-a}\n  empty:\n    build: .\nnetworks:\n"
	for service, want := range map[string]string{
		"roundcube": "docker.io/roundcube/roundcubemail", "golub": "ghcr.io/stefanpejcic/golub:0.5.0", "other": "", "empty": "", "nope": "",
	} {
		if got := composeImage(text, service); got != want {
			t.Errorf("%s: %q, want %q", service, got, want)
		}
	}
}

func TestWriteDovecotMaster(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config", "dovecot-masters.cf")
	for range 2 {
		if err := writeDovecotMaster(file, "secret"); err != nil {
			t.Fatal(err)
		}
	}
	got := conf.Read(file)
	if !strings.HasPrefix(got, dovecotMasterUser+"|{SHA512-CRYPT}$6$") || strings.Count(got, "\n") != 1 || strings.Contains(got, "secret") {
		t.Fatalf("got %q", got)
	}
}
