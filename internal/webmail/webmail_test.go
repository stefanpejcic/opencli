package webmail

import (
	"os"
	"path/filepath"
	"testing"
)

func TestService(t *testing.T) {
	EnvFile = filepath.Join(t.TempDir(), "mailserver.env")
	if Service() != "roundcube" || Container() != "openadmin_roundcube" {
		t.Fatal("no env file means roundcube")
	}
	for in, want := range map[string]string{"WEBMAIL_CLIENT=golub\n": "golub", "WEBMAIL_CLIENT=roundcube\n": "roundcube", "WEBMAIL_CLIENT=\n": "roundcube", "WEBMAIL_CLIENT=sogo\n": "roundcube"} {
		os.WriteFile(EnvFile, []byte("SSL_TYPE=\n"+in), 0o644)
		if got := Service(); got != want {
			t.Errorf("%q: %s", in, got)
		}
	}
}

func TestPinHost(t *testing.T) {
	f := filepath.Join(t.TempDir(), "compose.yml")
	base := "services:\n  roundcube:\n    image: r\n    container_name: openadmin_roundcube\n    hostname: localhost\n\n  golub:\n    container_name: openadmin_golub\n    restart: always\n"
	pin := "    extra_hosts: # opencli domain\n      - \"srv.example.com:192.0.2.1\"\n"
	want := "services:\n  roundcube:\n    image: r\n    container_name: openadmin_roundcube\n" + pin + "    hostname: localhost\n\n  golub:\n    container_name: openadmin_golub\n" + pin + "    restart: always\n"
	read := func() string { b, _ := os.ReadFile(f); return string(b) }
	os.WriteFile(f, []byte(base), 0o644)
	for range 2 { // a second run replaces the pin
		if PinHost(f, "srv.example.com", "192.0.2.1"); read() != want {
			t.Fatalf("got\n%s", read())
		}
	}
	if PinHost(f, "", ""); read() != base {
		t.Errorf("not removed\n%s", read())
	}
	// the admin's own extra_hosts stay, only golub gets the pin
	own := "services:\n  roundcube:\n    container_name: openadmin_roundcube\n    restart: always\n    extra_hosts:\n      - \"a:192.0.2.9\"\n  golub:\n    container_name: openadmin_golub\n"
	os.WriteFile(f, []byte(own), 0o644)
	if PinHost(f, "srv.example.com", "192.0.2.1"); read() != own+pin {
		t.Errorf("own extra_hosts\n%s", read())
	}
}

func TestAddRoundcubeDB(t *testing.T) {
	f := filepath.Join(t.TempDir(), "compose.yml")
	for name, c := range map[string]struct{ in, want string }{
		"ours":      {"  roundcube:\n    volumes:\n      - ./roundcube-plugins/autologin.php:/var/www/html/public_html/autologin.php:ro\n    ports:\n", "  roundcube:\n    volumes:\n      - ./roundcube-plugins/autologin.php:/var/www/html/public_html/autologin.php:ro\n      - ./docker-data/roundcube/db:/var/roundcube/db\n    ports:\n"},
		"re-dumped": {"    volumes:\n    - ./roundcube-plugins/autologin.php:/var/www/html/public_html/autologin.php:ro\n", "    volumes:\n    - ./roundcube-plugins/autologin.php:/var/www/html/public_html/autologin.php:ro\n    - ./docker-data/roundcube/db:/var/roundcube/db\n"},
		"own path":  {"      - /data/rc:/var/roundcube/db\n      - ./a/autologin.php:/var/www/html/public_html/autologin.php:ro\n", ""},
		"custom":    {"  roundcube:\n    image: mine\n", ""},
	} {
		os.WriteFile(f, []byte(c.in), 0o644)
		added := AddRoundcubeDB(f)
		b, _ := os.ReadFile(f)
		want := c.want
		if want == "" {
			want = c.in
		}
		if string(b) != want || added != (c.want != "") {
			t.Errorf("%s: added %v\n%s", name, added, b)
		}
		if AddRoundcubeDB(f) {
			t.Errorf("%s: added twice", name)
		}
	}
}
