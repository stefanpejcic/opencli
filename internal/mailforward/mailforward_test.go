package mailforward

import (
	"os"
	"strings"
	"testing"
	"time"
)

const (
	files = "ana@a.com|{SHA512-CRYPT}$6$a|1001\niva@a.com|$6$i\nold@a.com|$6$here|1001\nx@b.com|$6$x|1002|userdb_quota_rule=*:storage=1M\n# note\n"
	there = "ana@a.com:{SHA512-CRYPT}$6$a:1005:1005::/var/mail/a.com/ana/home::\niva@a.com:$6$i:1:1::/var/mail/a.com/iva/home::\nold@a.com:$6$there:1:1::/var/mail/a.com/old/home::\nx@b.com:$6$x:1:1::/var/mail/b.com/x/home::"
)

// works like accounts.sh in the mailserver
func fake(t *testing.T) func() string {
	Accounts, wait, poll = t.TempDir()+"/a.cf", 50*time.Millisecond, time.Millisecond
	os.WriteFile(Accounts, []byte(files), 0o644)
	t.Setenv("PATH", t.TempDir()) // no podman
	Loaded = func() string {
		var out []string
		b, _ := os.ReadFile(Accounts)
		for _, l := range strings.Split(string(b), "\n") {
			f := append(strings.Split(l, "|"), "", "")
			if u, d, ok := strings.Cut(f[0], "@"); ok {
				out = append(out, f[0]+":"+f[1]+":1:1::/var/mail/"+d+"/"+u+"/home::"+f[3])
			}
		}
		return strings.Join(out, "\n")
	}
	return func() string { b, _ := os.ReadFile(Accounts); return string(b) }
}

func TestOnAndOff(t *testing.T) {
	read := fake(t)
	on, skipped, err := On([]string{"a.com"}, "10.0.0.2", there)
	if on != 2 || skipped != 1 || err != nil {
		t.Fatal(on, skipped, err)
	}
	want := strings.NewReplacer("$6$a|1001\n", "$6$a|1001|proxy=y host=10.0.0.2 starttls=any-cert\n", "$6$i\n", "$6$i||proxy=y host=10.0.0.2 starttls=any-cert\n").Replace(files)
	if read() != want {
		t.Fatalf("got %q", read())
	}
	if n, err := Off([]string{"b.com"}); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := Off([]string{"a.com"}); n != 2 || err != nil || read() != files {
		t.Fatalf("%d %v %q", n, err, read())
	}
}

func TestOtherFieldsStay(t *testing.T) {
	read := fake(t)
	On([]string{"b.com"}, "10.0.0.2", there)
	if !strings.Contains(read(), "|1002|userdb_quota_rule=*:storage=1M proxy=y host=10.0.0.2 starttls=any-cert\n") {
		t.Fatalf("got %q", read())
	}
	// a second move replaces the address
	On([]string{"b.com"}, "10.0.0.3", there)
	if strings.Count(read(), "proxy=y") != 1 || !strings.Contains(read(), "10.0.0.3") {
		t.Fatalf("got %q", read())
	}
	if Off([]string{"b.com"}); read() != files {
		t.Fatalf("got %q", read())
	}
}

func TestNotAppliedIsTakenBack(t *testing.T) {
	read := fake(t)
	Loaded = func() string { return there }
	if on, _, err := On([]string{"a.com"}, "10.0.0.2", there); on != 0 || err == nil || read() != files {
		t.Fatalf("%d %v %q", on, err, read())
	}
	if _, _, err := On([]string{"a.com"}, "fd00::1", there); err == nil || read() != files {
		t.Fatal("an address with : would break the line")
	}
}

func TestStoppedMailserver(t *testing.T) {
	read := fake(t)
	On([]string{"a.com"}, "10.0.0.2", there)
	Loaded = func() string { return "" }
	if n, err := Off([]string{"a.com"}); n != 2 || err != nil || read() != files {
		t.Fatal(n, err)
	}
}
