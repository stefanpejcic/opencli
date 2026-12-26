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
	apply = func(domains []string) { applied += strings.Join(domains, ",") + " " }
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
		if err := SetMail("a.com"); err != nil {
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
	if err := SetMail("a.com"); err != nil || read(mailforward.Accounts) != accounts || read(sendList) != send || read(virtual) != aliases {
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

func TestAccountMail(t *testing.T) {
	d := t.TempDir() + "/"
	Dir, vhosts, sendList, mailforward.Accounts, virtual = d+"s/", d+"v/", d+"send.cf", d+"acc.cf", d+"virtual.cf"
	applied := ""
	apply = func(domains []string) { applied += strings.Join(domains, ",") + " " }
	const accounts = "x@a.com|$6$a|1001\nx@b.com|$6$b|1001\nx@other.com|$6$o|1002\n"
	const aliases = "i@a.com me@gmail.com\ni@b.com me@gmail.com\ni@other.com me@gmail.com\n"
	os.WriteFile(mailforward.Accounts, []byte(accounts), 0o644)
	os.WriteFile(virtual, []byte(aliases), 0o644)
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }

	// b.com has its own suspension, unsuspending the account keeps it
	Save("b.com", State{Services: []string{Mail}, By: "admin"})
	SetMail("b.com")
	before, beforeAliases, beforeSend := read(mailforward.Accounts), read(virtual), read(sendList)
	if err := SetAccountMail([]string{"a.com", "b.com"}, true); err != nil {
		t.Fatal(err)
	}
	if got := read(mailforward.Accounts); strings.Count(got, "!|") != 2 || !strings.Contains(got, "x@other.com|$6$o|1002") {
		t.Fatalf("got %q", got)
	}
	if got := read(sendList); !strings.Contains(got, "a.com REJECT\nb.com REJECT\n") {
		t.Fatalf("got %q", got)
	}
	if got := read(virtual); strings.Count(got, aliasMark) != 2 || !strings.Contains(got, "\ni@other.com me@") {
		t.Fatalf("got %q", got)
	}
	if ByAdmin("a.com") {
		t.Fatal("the domain itself isn't suspended")
	}
	if err := SetAccountMail([]string{"a.com", "b.com"}, false); err != nil {
		t.Fatal(err)
	}
	if read(mailforward.Accounts) != before || read(virtual) != beforeAliases || read(sendList) != beforeSend || !Load("b.com").Has(Mail) {
		t.Fatalf("got %q %q", read(mailforward.Accounts), read(virtual))
	}
	if _, err := os.Stat(Dir + "a.com.json"); !os.IsNotExist(err) {
		t.Fatal("a.com has nothing suspended anymore")
	}
	if applied != "b.com a.com,b.com a.com,b.com " {
		t.Fatal(applied)
	}
}
