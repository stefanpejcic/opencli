package broker

import (
	"bytes"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// every shape the panel calls opencli with must get through
func TestPanelCallsAllowed(t *testing.T) {
	ok := [][]string{
		{"password_breach_check"},
		{"backups-status", "--account=alice", "--json"}, {"backups-list", "--account=alice", "--json"}, {"backups-cancel", "--account=alice", "--json"},
		{"backups-files", "--account=alice", "--snapshot=0123abcd", "--path=/html/example.com/a b", "--json"},
		{"backups-restore", "--account=alice", "--snapshot=0123abcd", "--type=files", "--item=/html/a", "--item=/html/b", "--mode=exact", "--json"},
		{"backups-restore", "--account=alice", "--snapshot=0123abcd", "--type=all", "--json"},
		{"backups-download", "--account=alice", "--snapshot=0123abcd", "--type=database", "--item=shop", "--json"},
		{"domains-docroot", "example.com"},
		{"domain"}, {"port"}, {"version"}, {"admin", "port"},
		{"domains-add", "example.com", "alice", "--docroot", "/var/www/html/example.com", "--skip_containers", "--debug"},
		{"domains-add", "example.com", "alice", "--docroot", "/var/www/html/example.com", "--php_version", "8.3"},
		{"domains-add", ".onion", "alice", "--docroot", "/var/www/html/x"},
		{"domains-add", "x.onion", "alice", "--docroot", "/var/www/html/x", "--hs_ed25519_public_key", "/var/www/html/k.pub", "--hs_ed25519_secret_key", "/var/www/html/k.sec"},
		{"domains-delete", "example.com"},
		{"domains-ssl", "example.com", "status"}, {"domains-ssl", "example.com", "auto"},
		{"domains-ssl", "example.com", "custom", "/var/www/html/example.com_tmp.crt", "/var/www/html/example.com_tmp.key"},
		{"domains-dns", "default", "example.com", "-y"},
		{"domains-docroot", "example.com", "update", "/var/www/html/new"},
		{"domains-suspend", "example.com", "--by=user", "--comment=not paid"},
		{"domains-unsuspend", "example.com"},
		{"domains-varnish", "example.com", "on"}, {"domains-hsts", "example.com", "enable"}, {"domains-cloudflare", "disable", "example.com"},
		{"email-setup", "email", "add", "a@example.com", "-pass word-", "--wait", "--send-welcome"},
		{"email-setup", "email", "update", "a@example.com", "p"},
		{"email-setup", "email", "del", "-y", "a@example.com"},
		{"email-setup", "email", "list"},
		{"email-setup", "email", "restrict", "list", "receive"},
		{"email-setup", "email", "restrict", "add", "send", "a@example.com"},
		{"email-setup", "alias", "add", "a@example.com", "b@other.org"},
		{"email-setup", "alias", "list"},
		{"email-setup", "quota", "set", "a@example.com", "1.5G"}, {"email-setup", "quota", "del", "a@example.com"},
		{"email-setup", "config", "dkim", "domain", "example.com"},
		{"email-webmail"}, {"email-default_sync"},
		{"email-ratelimit", "--usage=alice", "--json"},
		{"email-track", "list", "--json", "--user=alice", "--search=hello world", "--direction=in", "--limit=50", "--offset=0"},
		{"ftp-add", "bob@example.com", "pw", "/var/www/html/example.com", "alice", "--quota=500M"},
		{"ftp-add", "bob@example.com", "pw", "/var/www/html/", "alice"},
		{"ftp-delete", "bob@example.com", "alice"}, {"ftp-password", "bob@example.com", "pw", "alice"},
		{"ftp-path", "bob@example.com", "/var/www/html/x", "alice"}, {"ftp-quota", "bob@example.com", "unlimited", "alice"},
		{"ftp-connections", "alice"},
		{"user-block_ip", "alice"}, {"user-block_ip", "alice", "--list=1.2.3.4 10.0.0.0/8 2001:db8::1"}, {"user-block_ip", "alice", "--delete-all"},
		{"user-rename", "alice", "alice2"}, {"user-backup", "--account", "alice"},
		{"user-litespeed", "alice", "status", "--json"}, {"user-litespeed", "alice", "serial", "ABCD-1234", "--json"},
		{"php-domain", "example.com", "--update", "8.3"},
		{"files-fix_permissions", "alice"}, {"files-fix_permissions", "alice", "wp-content/uploads"},
		{"waf", "tags"}, {"waf", "ids"},
		{"sentinel", "--action=user_password", "--title", "User account password change", "--message", "Password for user account 'alice' has been changed."},
		{"websites-secure", "--list-available-rules"}, {"websites-secure", "example.com", "--rules=xmlrpc wp-config"}, {"websites-secure", "example.com", "--disable-all"},
		{"websites-vulnerability", "example.com"}, {"websites-pagespeed", "example.com/blog"},
		{"cluster-lookup", "https://api.openpanel.com/eol/nodejs.json"}, {"cluster-lookup", "https://hub.docker.com/v2/repositories/library/ruby/tags?page_size=100&page=2"},
		{"panel-svc", "caddy-reload"}, {"panel-svc", "containers", "-a"}, {"panel-svc", "running", "clamav"},
		{"panel-svc", "dns-check", "example.com"}, {"panel-svc", "dns-reload", "example.com"}, {"panel-svc", "mail-dkim", "example.com"},
		{"panel-svc", "mail-master", "ensure"}, {"panel-svc", "doveconf", "quota_mail_size"}, {"panel-svc", "golub-sso", "info@example.com"},
		{"panel-svc", "webmail-token", "wmt_abcdefghijklmnopqrstuvwxyz012345", "info@example.com"}, {"panel-svc", "clamav-ready"}, {"panel-svc", "clamav-scan"}, {"panel-svc", "clamav-kill", "123"},
	}
	for _, a := range ok {
		if err := Check(a); err != nil {
			t.Errorf("%q refused: %v", a, err)
		}
	}
}

// anything that would reach root outside these shapes must not
func TestEscalationsRefused(t *testing.T) {
	bad := [][]string{
		{},
		{"backups-list", "--json"}, {"backups-list", "--account=alice", "--account=alice"}, {"backups-list", "--account=alice", "--reseller=bob"},
		{"backups-files", "--account=alice", "--snapshot=0123abcd", "--path=/account/db"}, {"backups-files", "--account=alice", "--snapshot=0123abcd", "--path=/html/../account"},
		{"backups-files", "--account=alice", "--snapshot=latest", "--path=/html"}, {"backups-download", "--account=alice", "--snapshot=0123abcd", "--type=all"},
		{"backups-restore", "--account=alice", "--snapshot=0123abcd", "--type=files", "--mode=x"}, {"backups-run", "--account=alice"}, {"backups-delete", "--account=alice", "--snapshot=0123abcd"},
		{"backups-key", "--account=alice"}, {"backups-kit", "--account=alice"}, {"backups-config", "get"}, {"backups-accounts"}, {"backups-log", "--account=alice"}, {"backups-stats", "--account=alice"},
		{"backups-handoff", "--account=alice"}, {"backups-takeover", "--account=alice"}, {"backups-recover", "--account=alice"}, {"backups-reindex", "--account=alice"}, {"backups-disable", "--account=alice"},
		{"config", "update", "x", "y"}, {"user-add", "x"}, {"update"}, {"broker"}, {"docker-update"},
		{"user-backup", "--account", "alice", "--output", "/etc"},
		{"user-backup", "--account", "--output=/etc"},
		{"domains-ssl", "example.com", "custom", "/etc/shadow", "/root/.ssh/id_rsa"},
		{"domains-ssl", "example.com", "custom", "/var/www/html/../../etc/shadow", "/var/www/html/k"},
		{"domains-add", "example.com", "alice", "--docroot", "/etc"},
		{"domains-add", ".com", "alice"},
		{"domains-delete", ".onion"},
		{"domains-add", "example.com", "alice", "--skip_dns"},
		{"domains-add", "example.com", "alice", "--with-www"},
		{"domains-add", "-x", "alice"},
		{"domains-docroot", "example.com", "update", "/var/www/html/a/../../../../etc"},
		{"files-fix_permissions", "alice", "../bob"}, {"files-fix_permissions", "alice", "/etc"},
		{"files-fix_permissions", "--all"},
		{"ftp-add", "bob@example.com", "pw", "/etc", "alice"},
		{"ftp-add", "bob@example.com", "pw\nline2", "/var/www/html/", "alice"},
		{"email-setup", "email", "add", "-flag@example.com", "pw"},
		{"email-setup", "debug", "fail2ban"},
		{"email-track", "list", "--all"},
		{"sentinel", "--action=user_password", "--details={}"},
		{"user-rename", "alice", "x y"},
		{"panel-svc", "running", "$(id)"}, {"panel-svc", "dns-check", "a;rm"}, {"panel-svc", "clamav-kill", "-9"},
		{"panel-svc", "doveconf", "auth_mechanisms"}, {"panel-svc", "webmail-token", "../../etc/x"}, {"panel-svc", "mail-master", "add", "openpanel"}, {"panel-svc", "webmail-token", "wmt_abcdefghijklmnopqrstuvwxyz012345"}, {"panel-svc", "golub-sso", "x;id"},
		{"domain", "set", "evil.com"}, {"port", "set", "22"},
		{"cluster-lookup", "file:///etc/shadow"}, {"cluster-lookup", "--help"}, {"cluster-lookup", "https://a.test/ x"}, {"cluster-lookup", "https://a.test/", "/etc/passwd"},
		{"waf", "ruleset", "x"},
		{"domains-delete", "example.com\x00"},
	}
	for _, a := range bad {
		if err := Check(a); err == nil {
			t.Errorf("%q allowed", a)
		}
	}
}

// fake opencli: prints args, echoes stdin, writes stderr, exits with the code in $3 or sleeps
const fakeOpencli = `#!/bin/sh
[ "$1 $2" = "broker --exec" ] || { echo "not called through broker --exec" >&2; exit 99; }
shift 2
case "$1" in
  config) echo "opencli broker refused this command: command config is not allowed from the panel" >&2; exit 126 ;;
  domains-ssl) echo "out:$*"; cat; echo "err" >&2; exit 3 ;;
  domains-delete) sleep 30 ;;
esac
`

func startBroker(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "opencli")
	if err := os.WriteFile(bin, []byte(fakeOpencli), 0o755); err != nil {
		t.Fatal(err)
	}
	oldBin, oldPeers := Binary, allowedPeers
	Binary = bin
	allowedPeers = func() map[uint32]bool { return map[uint32]bool{uint32(os.Getuid()): true} }
	t.Cleanup(func() { Binary, allowedPeers = oldBin, oldPeers })
	sock := filepath.Join(dir, "b", "broker.sock")
	go func() { _ = Serve(sock, t.Logf) }()
	for i := 0; i < 100; i++ {
		if c, err := net.Dial("unix", sock); err == nil {
			c.Close()
			return sock
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("broker did not start")
	return ""
}

// runs Client in a child test binary so its os.Stdout/Stdin are ours to set
func TestMain(m *testing.M) {
	if sock := os.Getenv("BROKER_TEST_CLIENT"); sock != "" {
		os.Exit(Client(sock, strings.Fields(os.Getenv("BROKER_TEST_ARGS"))))
	}
	os.Exit(m.Run())
}

func client(t *testing.T, sock, args, stdin string) (string, string, int, *exec.Cmd) {
	t.Helper()
	c := exec.Command(os.Args[0])
	c.Env = append(os.Environ(), "BROKER_TEST_CLIENT="+sock, "BROKER_TEST_ARGS="+args)
	c.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	}
	return out.String(), errb.String(), code, c
}

func TestRoundTrip(t *testing.T) {
	sock := startBroker(t)
	out, errs, code, _ := client(t, sock, "domains-ssl example.com status", "from stdin\n")
	if out != "out:domains-ssl example.com status\nfrom stdin\n" || errs != "err\n" || code != 3 {
		t.Fatalf("got out=%q err=%q code=%d", out, errs, code)
	}
	_, errs, code, _ = client(t, sock, "config update x y", "")
	if code != RefusedCode || !strings.Contains(errs, "not allowed") {
		t.Fatalf("refusal: err=%q code=%d", errs, code)
	}
}

// a client that goes away takes the command with it, like a cancelled exec.CommandContext
func TestDisconnectKills(t *testing.T) {
	sock := startBroker(t)
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFrame(c, fArgs, []byte(`["domains-delete","example.com"]`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	before := sleepers(t)
	c.Close()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sleepers(t) < before {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("command still running after the client left")
}

func sleepers(t *testing.T) int {
	out, _ := exec.Command("pgrep", "-c", "-f", "^sleep 30$").Output()
	n := 0
	for _, ch := range strings.TrimSpace(string(out)) {
		n = n*10 + int(ch-'0')
	}
	return n
}
