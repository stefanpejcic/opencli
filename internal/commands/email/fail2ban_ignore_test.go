package email

import (
	"reflect"
	"strings"
	"testing"
)

func TestSrvParseNetworks(t *testing.T) {
	subnets, gws := srvParseNetworks("10.89.0.40/24 10.89.0.1\n\n10.89.3.7/24 10.89.3.1\nbogus\n")
	if !reflect.DeepEqual(subnets, []string{"10.89.0.0/24", "10.89.3.0/24"}) {
		t.Fatalf("subnets %v", subnets)
	}
	if !reflect.DeepEqual(gws, []string{"10.89.0.1", "10.89.3.1"}) {
		t.Fatalf("gateways %v", gws)
	}
	if s, g := srvParseNetworks(""); s != nil || g != nil {
		t.Fatalf("empty gave %v %v", s, g)
	}
}

func TestSrvMergeIgnoreIPNewFile(t *testing.T) {
	got, changed := srvMergeIgnoreIP("", []string{"10.89.0.0/24"})
	if !changed || !strings.HasPrefix(got, "[DEFAULT]\n") || !strings.Contains(got, "\nignoreip = 127.0.0.1/8 ::1 10.89.0.0/24\n") {
		t.Fatalf("got %q", got)
	}
	// running it again on its own output changes nothing
	if again, changed := srvMergeIgnoreIP(got, []string{"10.89.0.0/24"}); changed || again != got {
		t.Fatalf("not idempotent: %q", again)
	}
}

func TestSrvMergeIgnoreIPKeepsAdminSettings(t *testing.T) {
	in := "[DEFAULT]\nbantime = 1w\nignoreip = 127.0.0.1/8, 203.0.113.5\n\n[dovecot]\nignoreip = 1.2.3.4\nmaxretry = 3\n"
	got, changed := srvMergeIgnoreIP(in, []string{"10.89.0.0/24"})
	want := "[DEFAULT]\nbantime = 1w\nignoreip = 127.0.0.1/8 203.0.113.5 10.89.0.0/24\n\n[dovecot]\nignoreip = 1.2.3.4\nmaxretry = 3\n"
	if !changed || got != want {
		t.Fatalf("got %q", got)
	}
}

func TestSrvMergeIgnoreIPNoDefaultSection(t *testing.T) {
	in := "[postfix]\nmaxretry = 10\n"
	got, changed := srvMergeIgnoreIP(in, []string{"10.89.1.0/24"})
	if !changed || !strings.HasPrefix(got, "[DEFAULT]\n") || !strings.HasSuffix(got, "[postfix]\nmaxretry = 10\n") || !strings.Contains(got, "10.89.1.0/24") {
		t.Fatalf("got %q", got)
	}
}

func TestSrvMergeIgnoreIPDefaultWithoutIgnore(t *testing.T) {
	in := "[DEFAULT]\nbantime = 1d\n[dovecot]\nenabled = true\n"
	got, _ := srvMergeIgnoreIP(in, []string{"10.89.0.0/24"})
	lines := strings.Split(got, "\n")
	if lines[0] != "[DEFAULT]" || !strings.HasPrefix(lines[2], "ignoreip = ") || !strings.Contains(got, "bantime = 1d\n[dovecot]") {
		t.Fatalf("got %q", got)
	}
}
