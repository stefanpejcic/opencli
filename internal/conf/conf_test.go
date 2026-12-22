// ##############################################################################
// Script Name: internal/conf/conf_test.go
// Description: Reading and writing config files
// Usage: go test ./internal/conf/
// Author: Stefan Pejcic
// Created: 22.12.2026
// Last Modified: 22.12.2026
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

package conf

import "testing"

func TestSetModule(t *testing.T) {
	for _, c := range []struct {
		in   string
		on   bool
		want string
	}{
		{`"account,dns"`, true, `"account,dns,waf"`},
		{`account,dns`, true, `account,dns,waf`},
		{`"account,dns",waf`, true, `"account,dns,waf"`},
		{`"account,waf,dns"`, true, `"account,waf,dns"`},
		{`"account,waf_rules"`, true, `"account,waf_rules,waf"`},
		{`""`, true, `"waf"`},
		{`"account,waf,dns"`, false, `"account,dns"`},
		{`"account,dns",waf`, false, `"account,dns"`},
		{`"waf"`, false, `""`},
		{`waf,dns`, false, `dns`},
		{`"account,waf_rules"`, false, `"account,waf_rules"`},
	} {
		if got := setModule(c.in, "waf", c.on); got != c.want {
			t.Errorf("%s %v: got %s, want %s", c.in, c.on, got, c.want)
		}
	}
}
