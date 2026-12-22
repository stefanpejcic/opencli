package mail

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToken(t *testing.T) {
	orig := configPath
	t.Cleanup(func() { configPath = orig })
	configPath = filepath.Join(t.TempDir(), "openpanel.config")
	read := func() string { b, _ := os.ReadFile(configPath); return string(b) }
	os.WriteFile(configPath, []byte("[SMTP]\nmail_security_token=\nkey=secret\n"), 0o644)

	EnsureToken()
	first := read()
	if len(first) != len("[SMTP]\nmail_security_token=\nkey=secret\n")+64 || !strings.HasSuffix(first, "\nkey=secret\n") {
		t.Fatalf("got %q", first)
	}
	if st, _ := os.Stat(configPath); st.Mode().Perm()&0o007 != 0 {
		t.Errorf("every account can read it: %v", st.Mode())
	}
	EnsureToken()
	if read() != first {
		t.Error("a good token was changed")
	}
	SetToken("new")
	if !strings.Contains(read(), "mail_security_token=new\n") {
		t.Errorf("got %q", read())
	}
}
