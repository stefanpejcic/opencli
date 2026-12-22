package email

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestForceReloadChangesOnlyTheAccountsChecksum(t *testing.T) {
	f := t.TempDir() + "/chksum"
	os.WriteFile(f, []byte("ab12  /tmp/docker-mailserver/postfix-accounts.cf\ncd34  /tmp/docker-mailserver/dovecot-quotas.cf\n"), 0o644)
	if out, err := exec.Command("sh", "-c", strings.Replace(suForceReload, "/tmp/docker-mailserver-config-chksum", f, 1)).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	if b, _ := os.ReadFile(f); string(b) != "0  /tmp/docker-mailserver/postfix-accounts.cf\ncd34  /tmp/docker-mailserver/dovecot-quotas.cf\n" {
		t.Fatalf("%s", b)
	}
}

func TestUnresolvedWebmailHosts(t *testing.T) {
	if !srvUnresolvedHosts("      - ROUNDCUBEMAIL_DEFAULT_HOST=${OVERRIDE_HOSTNAME:+ssl://}${OVERRIDE_HOSTNAME:-mailserver}\n") {
		t.Fatal("template not seen")
	}
	for _, s := range []string{"mailserver", "ssl://mail.example.com"} {
		if srvUnresolvedHosts("      - ROUNDCUBEMAIL_DEFAULT_HOST=" + s + "\n") {
			t.Fatal(s)
		}
	}
}
