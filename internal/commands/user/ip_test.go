// ##############################################################################
// Script Name: internal/commands/user/ip_test.go
// Description: Tests for the IP address check of user-ip.
// Author: Stefan Pejcic
// Created: 23.11.2023
// Last Modified: 20.11.2026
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

package user

import "testing"

func TestIPAllowed(t *testing.T) {
	const allowed = "192.0.2.10 192.0.2.11 2001:db8::1 "
	for ip, want := range map[string]bool{
		"192.0.2.10": true, "2001:db8::1": true,
		"192.0.2.1": false, "192.0.2.10|": false, ".*": false, "192.0.2.10|\n}": false, "192.0.2.10 192.0.2.11": false, "": false,
	} {
		if got := ipAllowed(allowed, ip); got != want {
			t.Errorf("%q = %v", ip, got)
		}
	}
}

func TestIPReplace(t *testing.T) {
	const zone = "@ IN A 1.2.3.4\nwww IN A 1.2.3.45\nx IN A 11.2.3.4\n@ IN TXT \"v=spf1 ip4:1.2.3.4 -all\"\nm IN A 1x2.3.4"
	const want = "@ IN A 9.9.9.9\nwww IN A 1.2.3.45\nx IN A 11.2.3.4\n@ IN TXT \"v=spf1 ip4:9.9.9.9 -all\"\nm IN A 1x2.3.4"
	if got := ipReplace(zone, "1.2.3.4", "9.9.9.9"); got != want {
		t.Fatalf("got\n%s", got)
	}
	if got := ipReplace("@ IN AAAA 2001:db8::1\nb IN AAAA 2001:db8::11\n", "2001:db8::1", "2001:db8::2"); got != "@ IN AAAA 2001:db8::2\nb IN AAAA 2001:db8::11\n" {
		t.Fatalf("got %q", got)
	}
}
