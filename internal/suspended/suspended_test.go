package suspended

import (
	"os"
	"strings"
	"testing"

	"opencli/internal/domainlock"
)

func TestOf(t *testing.T) {
	for line, want := range map[string]string{
		"ftp-add a@x.com pw /var/www/html/ bob --quota=5":    "bob",
		"ftp-delete a@x.com bob":                             "bob",
		"ftp-password a@x.com pw bob --debug":                "bob",
		"ftp-quota a@x.com 500 bob":                          "bob",
		"ftp-quota a@x.com bob":                              "bob",
		"ftp-list bob":                                       "",
		"user-varnish bob":                                   "",
		"user-varnish bob enable":                            "bob",
		"user-litespeed bob":                                 "bob",
		"user-login bob":                                     "bob",
		"user-login bob --delete":                            "",
		"user-ip bob":                                        "",
		"user-ip bob delete":                                 "bob",
		"user-delete bob -y":                                 "",
		"user-unsuspend bob":                                 "",
		"user-transfer --account bob --host 1.2.3.4":         "bob",
		"user-transfer --mail-only --account bob --host 1.2": "",
		"user-transfer --undo --account bob":                 "",
		"files-fix_permissions --all":                        "",
		"files-fix_permissions --debug bob /x":               "bob",
		"websites-scan -all":                                 "",
		"php-snuffleupagus --reload":                         "",
		"domains-add x.com bob":                              "bob",
		"domains-delete x.com":                               "",
		"domains-ssl x.com":                                  "",
		"domains-ssl x.com status":                           "",
		"domains-ssl x.com custom /a /b":                     "@x.com",
		"domains-ssl --notify":                               "",
		"domains-hsts X.com enable":                          "@x.com",
		"domains-cloudflare":                                 "",
		"domains-cloudflare enable --all -y":                 "",
		"domains-cloudflare enable x.com y.com -y":           "@x.com,y.com",
		"domains-ratelimit stats x.com":                      "",
		"domains-ratelimit default 5 6":                      "",
		"domains-ratelimit trusted add 1.2.3.4":              "",
		"domains-ratelimit --user bob y.com 600 2000":        "bob@y.com",
		"domains-ratelimit --all off":                        "",
		"domains-docroot x.com":                              "",
		"domains-docroot x.com update /var/www/html/b":       "@x.com",
		"domains-dns show x.com":                             "",
		"domains-dns restart":                                "",
		"domains-dns default x.com -y":                       "@x.com",
		"domains-dnssec x.com":                               "@x.com",
		"domains-dnssec x.com --check":                       "",
		"domains-update_ns --all -y":                         "",
		"domains-update_ns x.com":                            "@x.com",
		"php-domain x.com":                                   "",
		"php-domain x.com --update 8.3":                      "@x.com",
		"websites-secure x.com --list-active-rules":          "",
		"websites-secure x.com --rules=a":                    "@x.com",
		"email-setup email add A@x.com pw --send-welcome":    "@x.com",
		"email-setup --send-welcome email add a@x.com pw":    "@x.com",
		"email-setup email update a@x.com pw":                "@x.com",
		"email-setup email del -y a@x.com":                   "",
		"email-setup email list":                             "",
		"email-setup email restrict add send a@x.com":        "",
		"email-setup email restrict del send a@x.com":        "@x.com",
		"email-setup quota set a@x.com 5G":                   "@x.com",
		"email-setup alias add b@x.com me@gmail.com":         "@x.com",
		"email-setup alias del b@x.com me@gmail.com":         "",
		"email-setup config dkim domain x.com":               "@x.com",
		"email-setup config dkim":                            "",
		"domains-varnish x.com":                              "",
		"domains-varnish x.com on --short":                   "@x.com",
	} {
		f := strings.Fields(line)
		o := Of(f[0], f[1:])
		got := o.User
		if len(o.Domains) > 0 {
			got += "@" + strings.Join(o.Domains, ",")
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", line, got, want)
		}
	}
	// no arguments at all may not crash
	for _, c := range []string{"ftp-add", "ftp-quota", "domains-cloudflare", "domains-docroot", "domains-ratelimit", "email-setup", "files-fix_permissions", "user-transfer"} {
		Of(c, nil)
	}
}

func TestBlocks(t *testing.T) {
	t.Setenv(passEnv, "")
	rows := [][]string{{"SUSPENDED_20261225231500_bob_2"}}
	query = func(string) [][]string { return rows }
	if m := Blocks("user-login", []string{"bob_2"}); !strings.Contains(m, "'bob_2' is suspended") {
		t.Fatal(m)
	}
	if m := Blocks("domains-dns", []string{"show", "x.com"}); m != "" {
		t.Fatal(m)
	}
	// someone else has the name now
	rows = append(rows, []string{"bob_2"})
	if m := Blocks("user-login", []string{"bob_2"}); m != "" {
		t.Fatal(m)
	}
	rows = rows[:1]
	if m := Blocks("user-delete", []string{"bob_2", "-y"}); m != "" || os.Getenv(passEnv) != "1" {
		t.Fatal("delete has to work, with everything it runs")
	}
	if m := Blocks("email-setup", []string{"alias", "add", "a@x.com", "b@x.com"}); m != "" {
		t.Fatal(m)
	}
}

func TestPanelCantDeleteAdminSuspendedDomain(t *testing.T) {
	t.Setenv(passEnv, "")
	query = func(string) [][]string { return nil }
	domainlock.Dir = t.TempDir() + "/"
	try := func(caller string) bool {
		t.Setenv("OPENCLI_CALLER", caller)
		os.Unsetenv(passEnv)
		return Blocks("domains-delete", []string{"x.com"}) == ""
	}
	if !try("openpanel") {
		t.Fatal("nothing is suspended")
	}
	domainlock.Save("x.com", domainlock.State{Services: []string{domainlock.Mail}, By: "user"})
	if !try("openpanel") {
		t.Fatal("the user's own suspension")
	}
	domainlock.Save("x.com", domainlock.State{Services: []string{domainlock.Mail}, By: "admin"})
	if try("openpanel") {
		t.Fatal("a user could lift it")
	}
	if !try("") {
		t.Fatal("the administrator can delete it")
	}
}
