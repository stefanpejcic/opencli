// ##############################################################################
// Script Name: internal/commands/docker/update_mail_test.go
// Description: Tests for the mail stack in docker-update.
// Usage: go test ./internal/commands/docker
// Author: Stefan Pejcic
// Created: 18.12.2026
// Last Modified: 18.12.2026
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

package docker

import "testing"

func TestUpdMailInFlight(t *testing.T) {
	q := `{"queue_name": "deferred", "queue_id": "26B05146FB9"}
{"queue_name": "active", "queue_id": "5B031146FBC"}
{"queue_name":"incoming","queue_id":"B0718145FB0"}
`
	if n := updMailInFlight(q); n != 2 {
		t.Errorf("got %d, want 2", n)
	}
	if n := updMailInFlight(""); n != 0 {
		t.Errorf("empty queue: got %d", n)
	}
}

func TestUpdLastLine(t *testing.T) {
	if got := updLastLine("a\nError: adapting config\n"); got != "Error: adapting config" {
		t.Errorf("got %q", got)
	}
	if got := updLastLine(""); got != "" {
		t.Errorf("empty: got %q", got)
	}
}
