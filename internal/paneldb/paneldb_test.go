package paneldb

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setup(t *testing.T, cnf string) (*[]string, *bool) {
	Cnf = filepath.Join(t.TempDir(), "my.cnf")
	os.WriteFile(Cnf, []byte(cnf), 0o640)
	rootPass = func() string { return "rootpw" }
	var sqls []string
	leaks := false
	run = func(user, pass, sql string) (string, error) {
		sqls = append(sqls, user+": "+sql)
		switch {
		case strings.Contains(sql, "information_schema.columns"):
			return "users\tid\nusers\tusername\nusers\tpassword\nusers\totp_secret\nusers\temail\ndomains\tdomain_id\nsites\tid\nplans\tid\nmcp_tokens\tid\nusers_pwd\tid\n", nil
		case user == User && strings.Contains(sql, "SELECT password") && !leaks:
			return "", errors.New("denied")
		}
		return "", nil
	}
	return &sqls, &leaks
}

const old = "[client]\nuser = panel\ndatabase = panel\npassword = rootpw\nhost = openpanel_mysql\nskip-ssl\n"

func TestEnsure(t *testing.T) {
	sqls, _ := setup(t, old)
	if ch, err := Ensure(false); !ch || err != nil {
		t.Fatal(ch, err)
	}
	b, _ := os.ReadFile(Cnf)
	if s := string(b); strings.Contains(s, "rootpw") || !strings.Contains(s, "user = openpanel_ui\n") || !strings.Contains(s, "host = openpanel_mysql\n") || !Limited() {
		t.Fatalf("%s", s)
	}
	all := strings.Join(*sqls, "\n")
	if !strings.Contains(all, "GRANT SELECT (`id`,`username`,`email`) ON `panel`.`users`") {
		t.Fatal(all)
	}
	for _, bad := range []string{"ON `panel`.* ", "UPDATE ON `panel`.`users`", "INSERT, UPDATE, DELETE ON `panel`.`domains`", "user_passkeys"} {
		if strings.Contains(all, bad) {
			t.Errorf("%s in\n%s", bad, all)
		}
	}
	if ch, err := Ensure(false); ch || err != nil {
		t.Fatal("second run changed it", err)
	}
	if ch, _ := Ensure(true); !ch {
		t.Fatal("no new password")
	}
	if ch, err := Off(); !ch || err != nil || Limited() {
		t.Fatal(ch, err)
	}
	if b, _ = os.ReadFile(Cnf); string(b) != old {
		t.Fatalf("%s", b)
	}
}

func TestEnsureKeepsTheFileWhenHashesStayReadable(t *testing.T) {
	_, leaks := setup(t, old)
	*leaks = true
	if _, err := Ensure(false); err == nil {
		t.Fatal("accepted")
	}
	if b, _ := os.ReadFile(Cnf); string(b) != old {
		t.Fatal("file changed")
	}
}
