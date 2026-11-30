package email

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const smtpBlockSample = `# SMTP_BLOCK = "1" is only a comment here
SMTP_BLOCK = "0"
SMTP_ALLOWLOCAL = "1"
SMTP_PORTS = "25,465,587"
SMTP_ALLOWUSER = ""
SMTP_ALLOWGROUP = "mail,mailman"
`

func smtpBlockTempConf(t *testing.T, content string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "csf.conf")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	old := smtpBlockCSF
	smtpBlockCSF = p
	t.Cleanup(func() { smtpBlockCSF = old })
}

func TestSmtpBlockReadSkipsComments(t *testing.T) {
	smtpBlockTempConf(t, smtpBlockSample)
	got := smtpBlockRead()
	want := smtpBlockState{Enabled: false, Ports: "25,465,587", AllowUsers: []string{}, AllowGroups: []string{"mail", "mailman"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestSmtpBlockSetOnlyChangesItsKeys(t *testing.T) {
	smtpBlockTempConf(t, smtpBlockSample)
	smtpBlockSet(map[string]string{"SMTP_BLOCK": "1", "SMTP_PORTS": "25"})
	b, _ := os.ReadFile(smtpBlockCSF)
	s := string(b)
	for _, want := range []string{`# SMTP_BLOCK = "1" is only a comment here`, `SMTP_BLOCK = "1"`, `SMTP_PORTS = "25"`, `SMTP_ALLOWGROUP = "mail,mailman"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
	if strings.Count(s, "SMTP_PORTS") != 1 {
		t.Fatalf("SMTP_PORTS duplicated:\n%s", s)
	}
	if st := smtpBlockRead(); !st.Enabled || st.Ports != "25" {
		t.Fatalf("state after set: %+v", st)
	}
}

func TestSmtpBlockSetAppendsMissingKey(t *testing.T) {
	smtpBlockTempConf(t, "TCP_IN = \"22\"\n")
	smtpBlockSet(map[string]string{"SMTP_BLOCK": "1", "SMTP_PORTS": "25"})
	if st := smtpBlockRead(); !st.Enabled || st.Ports != "25" {
		t.Fatalf("state after append: %+v", st)
	}
}

func TestSmtpBlockListEdit(t *testing.T) {
	cases := []struct {
		list    []string
		name    string
		add     bool
		want    []string
		changed bool
	}{
		{nil, "stefan", true, []string{"stefan"}, true},
		{[]string{"stefan"}, "stefan", true, []string{"stefan"}, false},
		{[]string{"alice", "stefan"}, "stefan", false, []string{"alice"}, true},
		{[]string{"alice"}, "stefan", false, []string{"alice"}, false},
	}
	for _, c := range cases {
		got, changed := smtpBlockListEdit(c.list, c.name, c.add)
		if !reflect.DeepEqual(got, c.want) || changed != c.changed {
			t.Errorf("edit(%v, %q, %v) = %v, %v; want %v, %v", c.list, c.name, c.add, got, changed, c.want, c.changed)
		}
	}
}

func TestSmtpBlockUserRe(t *testing.T) {
	for _, ok := range []string{"stefan", "user_1", "a-b"} {
		if !smtpBlockUserRe.MatchString(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "Stefan", `a"b`, "a,b", "a b", "1abc"} {
		if smtpBlockUserRe.MatchString(bad) {
			t.Errorf("%q should be rejected", bad)
		}
	}
}
