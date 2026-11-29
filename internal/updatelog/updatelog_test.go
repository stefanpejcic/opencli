package updatelog

import "testing"

func TestRedact(t *testing.T) {
	cases := map[string]string{
		"podman run --name=openpanel_mysql -e MYSQL_ROOT_PASSWORD=abc123 -e MYSQL_PASSWORD=x9 -e MYSQL_DATABASE=panel": "podman run --name=openpanel_mysql -e MYSQL_ROOT_PASSWORD=*** -e MYSQL_PASSWORD=*** -e MYSQL_DATABASE=panel",
		"['podman', 'run', '-e', 'MYSQL_ROOT_PASSWORD=abc']":                                                           "['podman', 'run', '-e', 'MYSQL_ROOT_PASSWORD=***']",
		`ADMIN_TOKEN="a b c" VERSION="2.0.32"`:                                                                         `ADMIN_TOKEN=*** VERSION="2.0.32"`,
	}
	for in, want := range cases {
		if got := string(Redact([]byte(in))); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}
