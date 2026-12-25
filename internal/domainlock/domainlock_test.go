package domainlock

import (
	"os"
	"strings"
	"testing"

	"opencli/internal/mailforward"
)

func TestMail(t *testing.T) {
	d := t.TempDir() + "/"
	Dir, vhosts, sendList, mailforward.Accounts, virtual = d+"s/", d+"v/", d+"send.cf", d+"acc.cf", d+"virtual.cf"
	applied := ""
	apply = func(domain string) { applied += domain + " " }
	os.MkdirAll(vhosts, 0o755)
	os.WriteFile(vhosts+"shop.a.com.conf", nil, 0o644)
	os.WriteFile(vhosts+"aa.com.conf", nil, 0o644)
	const accounts = "x@a.com|{SHA512-CRYPT}$6$x$y/z.|1001\ny@a.com|$6$q||proxy=y\nx@shop.a.com|$6$s|1001\n"
	const send = "bad@a.com \t\t REJECT\n"
	os.WriteFile(mailforward.Accounts, []byte(accounts), 0o644)
	os.WriteFile(sendList, []byte(send), 0o644)
	const aliases = "# mine\ninfo@a.com me@gmail.com,x@a.com\nout@a.com me@gmail.com\nin@a.com x@shop.a.com\nz@aa.com me@gmail.com\n"
	os.WriteFile(virtual, []byte(aliases), 0o644)
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }

	if err := Save("a.com", State{Services: []string{Mail, FTP}, By: "admin"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := SetMail("a.com", true); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := read(mailforward.Accounts), strings.NewReplacer("z.|1001", "z.!|1001|userdb_sieve_max_redirects=0", "$6$q||proxy=y", "$6$q!||proxy=y userdb_sieve_max_redirects=0").Replace(accounts); got != want {
		t.Fatalf("got %q", got)
	}
	if got := read(sendList); got != send+listStart+"\na.com REJECT\nshop.a.com DUNNO\n"+listEnd+"\n" {
		t.Fatalf("got %q", got)
	}
	if got, want := read(virtual), "# mine\n#suspended info@a.com me@gmail.com,x@a.com\ninfo@a.com x@a.com\n#suspended out@a.com me@gmail.com\nin@a.com x@shop.a.com\nz@aa.com me@gmail.com\n"; got != want {
		t.Fatalf("got %q", got)
	}
	if WholeAliases(read(virtual), "") != aliases || WholeAliases(read(virtual), "aa.com") != read(virtual) {
		t.Fatal("aliases don't come back")
	}
	if applied != "a.com a.com " {
		t.Fatal(applied)
	}
	if err := Save("a.com", State{}); err != nil {
		t.Fatal(err)
	}
	if err := SetMail("a.com", false); err != nil || read(mailforward.Accounts) != accounts || read(sendList) != send || read(virtual) != aliases {
		t.Fatalf("%v %q %q", err, read(mailforward.Accounts), read(sendList))
	}
}

func TestReadOnlyTakesKnownServices(t *testing.T) {
	p := t.TempDir() + "/x.json"
	os.WriteFile(p, []byte(`{"services":["mail","../x","web"],"by":"root"}`), 0o644)
	if s := Read(p); len(s.Services) != 1 || !s.Has(Mail) || s.By != "user" {
		t.Fatalf("%+v", s)
	}
}

func TestStopped(t *testing.T) {
	Dir = t.TempDir() + "/"
	Save("a.com", State{Stopped: []string{"app", "-rf"}, Context: "bob"})
	Save("b.com", State{Stopped: []string{"app", "x"}, Context: "bob", Services: []string{Mail}})
	Save("c.com", State{Stopped: []string{"app"}, Context: "ana"})
	if got := strings.Join(Stopped("bob"), " "); got != "app app x" {
		t.Fatal(got)
	}
	DropStopped("bob", "app")
	if got := strings.Join(append(Stopped("bob"), Stopped("ana")...), " "); got != "x app" || !Load("b.com").Has(Mail) {
		t.Fatal(got)
	}
}
