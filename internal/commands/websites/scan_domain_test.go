// ##############################################################################
// Script Name: internal/commands/websites/scan_domain_test.go
// Description: Tests for matching a scanned site with its domain.
// Usage: go test ./internal/commands/websites/
// Author: Stefan Pejcic
// Created: 31.12.2026
// Last Modified: 31.12.2026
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

package websites

import "testing"

func TestSiteDomainID(t *testing.T) {
	ids := map[string]string{"example.com": "7", "www.example.net": "9", "example.net": "8"}
	lookup := func(name string) string { return ids[name] }
	for name, want := range map[string][2]string{
		"example.com":     {"7", "example.com"},
		"www.example.com": {"7", "example.com"},
		"www.example.net": {"9", "www.example.net"},
		"www.example.org": {"", "www.example.org"},
	} {
		if id, domain := siteDomainID(name, lookup); id != want[0] || domain != want[1] {
			t.Errorf("%s = %q %q, want %v", name, id, domain, want)
		}
	}
}
