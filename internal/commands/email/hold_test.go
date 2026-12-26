// ##############################################################################
// Script Name: internal/commands/email/hold_test.go
// Description: Tests for holding queued email of suspended domains.
// Author: Stefan Pejcic
// Created: 26.12.2026
// Last Modified: 26.12.2026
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

package email

import (
	"slices"
	"testing"
)

func TestHoldPlan(t *testing.T) {
	queue := parseQueue(`{"queue_name":"deferred","queue_id":"AAAAA1","sender":"spam@Bad.com","recipients":[]}
{"queue_name":"active","queue_id":"AAAAA2","sender":"x@notbad.com"}
{"queue_name":"active","queue_id":"AAAAA3","sender":"x@sub.bad.com"}
{"queue_name":"hold","queue_id":"AAAAA4","sender":"spam@bad.com"}
{"queue_name":"deferred","queue_id":"AAAAA5","sender":"MAILER-DAEMON"}
{"queue_name":"deferred","queue_id":"-r ALL","sender":"spam@bad.com"}
{"queue_name":"deferred","queue_id":"ALL","sender":"spam@bad.com"}
`)
	if len(queue) != 7 {
		t.Fatalf("read %d messages", len(queue))
	}
	held := map[string]string{"GONE99": "bad.com"}
	bad := true
	off := func(d string) bool { return bad && d == "bad.com" }
	deleted := false
	gone := func(string) bool { return deleted }
	hold, release := suHoldPlan(queue, held, off, gone)
	if !slices.Equal(hold, []string{"AAAAA1"}) || len(release) != 0 {
		t.Fatalf("hold %v release %v", hold, release)
	}
	if len(held) != 1 || held["AAAAA1"] != "bad.com" {
		t.Fatalf("remembered %v", held)
	}

	// still suspended, nothing to do
	queue[0].Queue = "hold"
	if hold, release = suHoldPlan(queue, held, off, gone); len(hold)+len(release) != 0 || len(held) != 1 {
		t.Fatalf("hold %v release %v held %v", hold, release, held)
	}

	// deleted while suspended, the spam doesn't go out
	bad, deleted = false, true
	left := map[string]string{"AAAAA1": "bad.com"}
	if hold, release = suHoldPlan(queue, left, off, gone); len(hold)+len(release) != 0 || len(left) != 0 {
		t.Fatalf("deleted domain: hold %v release %v held %v", hold, release, left)
	}
	deleted = false

	// unsuspended: AAAAA4 was held by the administrator and stays
	if hold, release = suHoldPlan(queue, held, off, gone); len(hold) != 0 || !slices.Equal(release, []string{"AAAAA1"}) || len(held) != 0 {
		t.Fatalf("hold %v release %v held %v", hold, release, held)
	}
}
