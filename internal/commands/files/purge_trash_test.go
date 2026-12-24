// ##############################################################################
// Script Name: internal/commands/files/purge_trash_test.go
// Description: Tests for the deletion dates of files in the trash.
// Usage: go test ./internal/commands/files/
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

package files

import (
	"testing"
	"time"
)

func TestPurgeEpoch(t *testing.T) {
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.Local).Unix()
	for _, s := range []string{"2026-01-02T03:04:05", "2026-01-02 03:04:05"} {
		if got := purgeEpoch(s); got != want {
			t.Errorf("%q: %d, want %d", s, got, want)
		}
	}
	if got := purgeEpoch("not a date"); got != 0 {
		t.Errorf("got %d", got)
	}
}
