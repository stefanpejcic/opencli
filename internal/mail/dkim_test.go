// ##############################################################################
// Script Name: internal/mail/dkim_test.go
// Description: Tests for removing DKIM keys.
// Usage: imported by command packages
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

package mail

import (
	"os"
	"testing"

	"opencli/internal/conf"
)

func TestRemoveDKIM(t *testing.T) {
	dkimDir = t.TempDir()
	for _, d := range []string{"example.com", "shop.example.com"} {
		os.MkdirAll(dkimDir+"/keys/"+d, 0o755)
	}
	os.WriteFile(dkimDir+"/KeyTable", []byte("mail._domainkey.example.com example.com:mail:/k\nmail._domainkey.shop.example.com shop.example.com:mail:/k\n"), 0o600)
	os.WriteFile(dkimDir+"/SigningTable", []byte("*@example.com mail._domainkey.example.com\n*@shop.example.com mail._domainkey.shop.example.com\n"), 0o600)
	for _, bad := range []string{"", ".", "..", "../keys", "example.org"} {
		RemoveDKIM(bad)
	}
	RemoveDKIM("example.com")
	if conf.IsDir(dkimDir+"/keys/example.com") || !conf.IsDir(dkimDir+"/keys/shop.example.com") {
		t.Fatal("wrong key folders left")
	}
	if got := conf.Read(dkimDir + "/KeyTable"); got != "mail._domainkey.shop.example.com shop.example.com:mail:/k\n" {
		t.Fatalf("KeyTable = %q", got)
	}
	if got := conf.Read(dkimDir + "/SigningTable"); got != "*@shop.example.com mail._domainkey.shop.example.com\n" {
		t.Fatalf("SigningTable = %q", got)
	}
}
