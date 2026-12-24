// ##############################################################################
// Script Name: internal/passwd/hash_test.go
// Description: Tests for the password hash made with openssl.
// Usage: go test ./internal/passwd/
// Author: Stefan Pejcic
// Created: 24.12.2026
// Last Modified: 24.12.2026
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

package passwd

import (
	"os/exec"
	"strings"
	"testing"
)

func TestHash(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("no openssl")
	}
	for _, pw := range []string{"abc123", "with space ", "-starts-with-a-dash", `q"'$\`, "šđčć", "two\nlines"} {
		got := Hash(pw, "abcdefgh")
		// "--" isn't known to older openssl, so the dash one is only checked for being a hash
		if !strings.HasPrefix(got, "$6$abcdefgh$") || len(got) != 98 {
			t.Errorf("%q: %q is no hash", pw, got)
			continue
		}
		if strings.HasPrefix(pw, "-") {
			continue
		}
		if want, _ := exec.Command("openssl", "passwd", "-6", "-salt", "abcdefgh", pw).Output(); strings.TrimSpace(string(want)) != got {
			t.Errorf("%q: %q, openssl says %q", pw, got, want)
		}
	}
}
