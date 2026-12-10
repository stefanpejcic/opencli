// ##############################################################################
// Script Name: internal/commands/waf/waf_test.go
// Description: Manage CorazaWAF
// Usage: opencli waf <status|enable|disable|domain|user|plugins|tags|ids|update|reload|stats|count> [options]
// Author: Stefan Pejcic
// Created: 30.11.2026
// Last Modified: 09.12.2026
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

package waf

import (
	"strings"
	"testing"
)

// only waf handlers get the marker, at any depth, and the rest of the config is left alone
func TestMarkRules(t *testing.T) {
	cfg := `{"apps":{"http":{"servers":{"srv0":{"listen":[":443"],"routes":[{"handle":[{"handler":"subroute","routes":[{"handle":[{"handler":"waf","directives":"\n  Include /rules/*.conf\n  SecRuleEngine On\n"},{"handler":"reverse_proxy","upstreams":[{"dial":"127.0.0.1:32779"}],"directives":"not a waf"}]}]}]}],"max_header_bytes":1048576}}}}}`
	out, n, err := markRules([]byte(cfg), "1796040000")
	if err != nil {
		t.Fatalf("markRules: %v", err)
	}
	if n != 1 {
		t.Fatalf("marked %d handlers, want 1", n)
	}
	s := string(out)
	if !strings.Contains(s, `"directives":"# rules 1796040000\n\n  Include /rules/*.conf\n  SecRuleEngine On\n"`) {
		t.Fatalf("waf directives not marked:\n%s", s)
	}
	if !strings.Contains(s, `"directives":"not a waf"`) || !strings.Contains(s, `"max_header_bytes":1048576`) {
		t.Fatalf("other values changed:\n%s", s)
	}
}

// a config that isn't JSON is an error, never an empty reload
func TestMarkRulesBadJSON(t *testing.T) {
	if _, _, err := markRules([]byte("Error: adapting config"), "1"); err == nil {
		t.Fatal("markRules accepted bad JSON")
	}
}
