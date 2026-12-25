package domainlock

import (
	"os"
	"strings"
	"testing"

	"opencli/internal/mailforward"
)

func TestMail(t *testing.T) {
	d := t.TempDir() + "/"
	Dir, vhosts, sendList, mailforward.Accounts = d+"s/", d+"v/", d+"send.cf", d+"acc.cf"
	applied := ""
	apply = func(domain string) { applied += domain + " " }
	os.MkdirAll(vhosts, 0o755)
	os.WriteFile(vhosts+"shop.a.com.conf", nil, 0o644)
	os.WriteFile(vhosts+"aa.com.conf", nil, 0o644)
	const accounts = "x@a.com|{SHA512-CRYPT}$6$x$y/z.|1001\ny@a.com|$6$q||proxy=y\nx@shop.a.com|$6$s|1001\n"
	const send = "bad@a.com \t\t REJECT\n"
	os.WriteFile(mailforward.Accounts, []byte(accounts), 0o644)
	os.WriteFile(sendList, []byte(send), 0o644)
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }

	if err := Save("a.com", State{Services: []string{Mail, FTP}, By: "admin"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := SetMail("a.com", true); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := read(mailforward.Accounts), strings.NewReplacer("z.|", "z.!|", "$6$q|", "$6$q!|").Replace(accounts); got != want {
		t.Fatalf("got %q", got)
	}
	if got := read(sendList); got != send+listStart+"\na.com REJECT\nshop.a.com DUNNO\n"+listEnd+"\n" {
		t.Fatalf("got %q", got)
	}
	if applied != "a.com a.com " {
		t.Fatal(applied)
	}
	if err := Save("a.com", State{}); err != nil {
		t.Fatal(err)
	}
	if err := SetMail("a.com", false); err != nil || read(mailforward.Accounts) != accounts || read(sendList) != send {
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
