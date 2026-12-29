package email

import (
	"errors"
	"strings"
	"testing"
)

func TestBulkRunKeepsOrderAndReportsEach(t *testing.T) {
	old := bulkExec
	defer func() { bulkExec = old }()
	var gotArgs []string
	var gotIn string
	bulkExec = func(_, stdin string, args ...string) (string, error) {
		gotArgs, gotIn = args, stdin
		return "0\ta@x.com\t\n1\tb@x.com\t2026-12-29 16:48:43+00:00 \x1b[1;31mERROR\x1b[0m updatemailuser: no such account\n", errors.New("container died")
	}
	res, ok := bulkRun(bulkRequest{Action: "password", Value: "s3cret", Emails: []string{"A@x.com", "../etc", "b@x.com", "c@x.com", "a@x.com"}})
	if !ok || len(res) != 5 {
		t.Fatalf("%v %v", ok, res)
	}
	if strings.Contains(strings.Join(gotArgs, " "), "s3cret") {
		t.Fatal("the password is in the process arguments")
	}
	if gotIn != "s3cret\na@x.com\nb@x.com\nc@x.com\n" {
		t.Fatalf("stdin %q", gotIn)
	}
	if !res[0].OK || res[1].OK || res[2].Error != "no such account" || res[3].OK || !res[4].OK {
		t.Fatalf("%+v", res)
	}
}

func TestBulkRunRefusesBadValues(t *testing.T) {
	old := bulkExec
	defer func() { bulkExec = old }()
	bulkExec = func(string, string, ...string) (string, error) { t.Fatal("ran"); return "", nil }
	for _, r := range []bulkRequest{{Action: "nope"}, {Action: "password"}, {Action: "password", Value: "a\nb@x.com"}, {Action: "quota", Value: "1; rm"}} {
		r.Emails = []string{"a@x.com"}
		if _, ok := bulkRun(r); ok {
			t.Errorf("%+v was accepted", r)
		}
	}
}
