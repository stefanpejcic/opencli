package useracct

import (
	"strings"
	"testing"
)

// what a reseller types in ends up in this query, so a backslash before a quote must not end the string
func TestInsertSQLKeepsValuesInTheirStrings(t *testing.T) {
	j := &addJob{username: "newuser", hashed: "scrypt:1$a$b", email: `x\', 1, 'root'); DELETE FROM users; -- `, planID: "1", reseller: `res\'x`}
	got := j.insertSQL()
	for _, want := range []string{`'x\\\', 1, \'root\'); DELETE FROM users; -- '`, `'res\\\'x'`} {
		if !strings.Contains(got, want) {
			t.Errorf("%s isn't in %s", want, got)
		}
	}
	j.reseller = ""
	if strings.Contains(j.insertSQL(), "owner") {
		t.Error("an account without a reseller got an owner")
	}
}

func TestNewAccountEmail(t *testing.T) {
	for _, ok := range []string{"a@b.com", "first.last+tag@sub.example.co.uk", "newuser", "имејл@пример.срб"} {
		if !addContactRe.MatchString(ok) {
			t.Errorf("%q should be fine", ok)
		}
	}
	for _, bad := range []string{"", "-a@b.com", "--reseller=other", "a b@c.com", "a@b.com\nX", "a@b.com\r", "a\x00@b.com", `a\'@b.com`, "a'@b.com", `a"@b.com`, "<a@b.com>", "a`id`@b.com"} {
		if addContactRe.MatchString(bad) {
			t.Errorf("%q should be refused", bad)
		}
	}
}
