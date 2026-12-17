package server

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSyslogInOther(t *testing.T) {
	cases := []struct {
		name, file, content string
		want                bool
	}{
		{"rsyslog list", "rsyslog", "/var/log/syslog\n/var/log/mail.log\n{\n\tweekly\n}\n", true},
		{"brace on the same line", "rsyslog", "/var/log/syslog {\n\tweekly\n}\n", true},
		{"only our own file", "syslog", "/var/log/syslog {\n\tweekly\n}\n", false},
		{"comment", "rsyslog", "# /var/log/syslog\n/var/log/mail.log {\n}\n", false},
		{"other log with the same prefix", "app", "/var/log/syslog-app.log {\n}\n", false},
	}
	for _, c := range cases {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, c.file), []byte(c.content), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := syslogInOther(dir); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
