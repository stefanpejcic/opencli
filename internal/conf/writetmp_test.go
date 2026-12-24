// ##############################################################################
// Script Name: internal/conf/writetmp_test.go
// Description: Tests for writing files at fixed names in /tmp.
// Usage: go test ./internal/conf/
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

package conf

import (
	"os"
	"testing"
)

func TestWriteTmp(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(dir+"/target", []byte("keep"), 0o600)
	os.Symlink(dir+"/target", dir+"/link")
	if WriteTmp(dir+"/link", []byte("x"), 0o644) == nil || Read(dir+"/target") != "keep" {
		t.Error("a symlink was followed")
	}
	if err := WriteTmp(dir+"/new", []byte("longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteTmp(dir+"/new", []byte("x"), 0o600); err != nil || Read(dir+"/new") != "x" {
		t.Errorf("%v, got %q", err, Read(dir+"/new"))
	}
}
