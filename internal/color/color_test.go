// ##############################################################################
// Script Name: internal/color/color_test.go
// Description: Colors are only for a terminal.
// Usage: go test ./internal/color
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
// ##############################################################################
package color

import "testing"

func TestEnabled(t *testing.T) {
	for _, c := range []struct {
		tty           bool
		noColor, term string
		want          bool
	}{
		{true, "", "xterm-256color", true},
		{true, "", "", true},
		{false, "", "xterm-256color", false},
		{true, "1", "xterm-256color", false},
		{true, "", "dumb", false},
	} {
		if got := enabled(c.tty, c.noColor, c.term); got != c.want {
			t.Errorf("%+v got %v", c, got)
		}
	}
}

func TestPlainWhenOff(t *testing.T) {
	was := On
	t.Cleanup(func() { On = was })
	On = false
	if got := Red("a") + Orange("b") + Green("c") + State(false, "d") + Code("\033[1m"); got != "abcd" {
		t.Errorf("got %q", got)
	}
	On = true
	if got := State(false, "x"); got != "\033[31mx\033[0m" {
		t.Errorf("got %q", got)
	}
}
