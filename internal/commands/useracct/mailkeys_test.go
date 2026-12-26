// ##############################################################################
// Script Name: internal/commands/useracct/mailkeys_test.go
// Description: Tests for matching mailserver lines on restore.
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

package useracct

import "testing"

func TestMailKeys(t *testing.T) {
	have := mailKeys([]string{"abob@x.com|1G", "/^sales@x\\.com$/ bob@x.com", "Info@x.com a@x.com", ""})
	for l, want := range map[string]bool{
		"bob@x.com|5G": false, "abob@x.com|5G": true, "/^sales@x\\.com$/ other@x.com": true, "info@x.com\ta@x.com": true, "": false,
	} {
		if have[mailKey(l)] != want {
			t.Errorf("%q = %v", l, !want)
		}
	}
}
