// ##############################################################################
// Script Name: internal/notify/actor_test.go
// Description: Tests for who started a command and for log lines without passwords.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 01.01.2027
// Last Modified: 01.01.2027
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package notify

import (
	"strings"
	"testing"

	"opencli/internal/ojson"
)

func TestActor(t *testing.T) {
	for _, c := range []struct{ env, ssh, sudo, want, text string }{
		{"openadmin|admin1|203.0.113.5", "", "", `{"via":"openadmin","name":"admin1","ip":"203.0.113.5"}`, "Done by admin1 in OpenAdmin from 203.0.113.5."},
		{"api|billing|2001:db8::1", "", "", `{"via":"api","name":"billing","ip":"2001:db8::1"}`, "Done by billing through the API from 2001:db8::1."},
		{"panel", "", "", `{"via":"panel"}`, "Done in OpenPanel."},
		// what came with the request wins over the shell
		{"panel", "203.0.113.5 5 22", "", `{"via":"panel"}`, "Done in OpenPanel."},
		{"", "203.0.113.5 50222 192.0.2.1 22", "", `{"via":"terminal","name":"root","ip":"203.0.113.5"}`, "Done by root in a terminal from 203.0.113.5."},
		{"", "", "ops", `{"via":"terminal","name":"ops"}`, "Done by ops in a terminal."},
		{"openadmin|a\nb|<script>", "", "", `{"via":"openadmin","name":"ab"}`, "Done by ab in OpenAdmin."},
		{"", "", "", "", ""},
		{"nonsense|x|203.0.113.5", "", "", "", ""},
	} {
		t.Setenv(ActorEnv, c.env)
		t.Setenv("OPENCLI_CALLER", map[bool]string{true: "openpanel"}[c.env == "panel"])
		t.Setenv("SSH_CLIENT", "")
		t.Setenv("SSH_CONNECTION", c.ssh)
		t.Setenv("SUDO_USER", c.sudo)
		a, got := Actor(), ""
		if a != nil {
			got = ojson.Compact(a)
		}
		if got != c.want || ActorText(a) != c.text {
			t.Errorf("%q: got %s %q", c.env, got, ActorText(a))
		}
	}
}

func TestCleanLog(t *testing.T) {
	for in, secret := range map[string]string{
		"dial mysql://root:hunter22@db/x failed":       "hunter22",
		"password=hunter22 user=a":                     "hunter22",
		`{"db_password": "hunter22 b", "user":"a"}`:    "hunter22",
		"MYSQL_ROOT_PASSWORD: hunter22":                "hunter22",
		"Authorization: Bearer abcdefgh12345":          "abcdefgh12345",
		"api_key = 'hunter22'":                         "hunter22",
		"license enterprise-0123abcd is not valid":     "0123abcd",
		"got eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ.aBcD-_1": "aBcD-_1",
	} {
		if got := CleanLog(in); strings.Contains(got, secret) || !strings.Contains(got, "***") {
			t.Errorf("%q -> %q", in, got)
		}
	}
	keep := "2027-01-01 12:00:01 [ERROR] Can't open and lock privilege tables: Table 'mysql.db' doesn't exist\nlisten tcp :2083: bind: address already in use"
	if got := CleanLog(keep); got != keep {
		t.Errorf("changed a normal line: %q", got)
	}
	long := CleanLog(strings.Repeat("x\n", 5000) + strings.Repeat("y", 1000) + "\nlast")
	if len(long) > logTotal+10 || !strings.HasSuffix(long, "\nlast") {
		t.Errorf("not limited or lost the end: %d", len(long))
	}
}
