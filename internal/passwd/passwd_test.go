// ##############################################################################
// Script Name: internal/passwd/passwd_test.go
// Description: Tests for passwd.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 21.11.2026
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

package passwd

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestScore(t *testing.T) {
	// expected values come from lib/password_strength.sh run under C.UTF-8
	cases := map[string]int{"": 0, "abc": 17, "abcdefgh": 33, "Abcdefgh1!": 83, "Abcdefgh1234!": 100, "šđčćž": 0, "ŠĐ": 0, "abc€": 33, "€€€€€€€€": 33}
	for in, want := range cases {
		if got := Score(in); got != want {
			t.Errorf("Score(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestPwnedCount(t *testing.T) {
	// sha1("password") is 5BAA61E4C9B93F3F0682250B6CF8331B7EE68FD8
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/range/5BAA6" || r.Header.Get("Add-Padding") != "true" {
			w.WriteHeader(400)
			return
		}
		fmt.Fprint(w, "0018A45C4D1DEF81644B54AB7F969B88D65:0\r\n1E4C9B93F3F0682250B6CF8331B7EE68FD8:9659365\r\n")
	}))
	defer srv.Close()
	orig := pwnedURL
	pwnedURL = srv.URL + "/range/"
	t.Cleanup(func() { pwnedURL = orig })

	if n, err := pwnedCount("password"); err != nil || n != 9659365 {
		t.Errorf("password: got %d, %v", n, err)
	}
	// a different prefix gets a 400 from the fake server
	if _, err := pwnedCount("Xk9#pLq2!vRt"); err == nil {
		t.Error("expected an error for a non-200 answer")
	}
}
