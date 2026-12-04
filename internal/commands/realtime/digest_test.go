// ##############################################################################
// Script Name: internal/commands/realtime/digest_test.go
// Description: Tests for the real-time scan notification digest.
// Usage: go test ./...
// Author: Stefan Pejcic
// Created: 30.11.2026
// Last Modified: 30.11.2026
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

package realtime

import (
	"strings"
	"testing"
	"time"
)

func hitsFor(user string, n int, quarantined bool) []outcome {
	var out []outcome
	for i := 0; i < n; i++ {
		out = append(out, outcome{user: user, path: "/home/" + user + "/f.php", display: "/var/www/html/f.php", sig: "Eicar", quarantined: quarantined})
	}
	return out
}

func TestDigestAdd(t *testing.T) {
	now := time.Now()
	d := &digest{ID: "x", Start: now.Unix()}
	d.add(append(hitsFor("a", 3, true), hitsFor("b", 1, false)...), "clamav", now)
	d.add(hitsFor("a", 30, true), "clamav", now.Add(time.Minute))
	if found, q, _ := d.total(); found != 34 || q != 33 {
		t.Fatalf("totals: %d found, %d quarantined", found, q)
	}
	if u := d.Users["a"]; u.New != 33 || u.First != now.Unix() || len(u.Files) != digestFiles || len(d.Files) != digestFiles {
		t.Fatalf("new %d, first %d, files %d, digest files %d", u.New, u.First, len(u.Files), len(d.Files))
	}
}

func TestDigestDue(t *testing.T) {
	now := time.Now()
	d := &digest{ID: "x", Start: now.Unix()}
	d.add(hitsFor("a", 1, true), "clamav", now)
	if d.due(now.Add(digestFirst - time.Second)) {
		t.Error("the first email waits for the first wave")
	}
	if !d.due(now.Add(digestFirst)) {
		t.Error("the first email is due after the wait")
	}
	d.Sent, d.SentAt = now.Add(digestFirst).Unix(), 1
	if d.due(now.Add(time.Hour)) {
		t.Error("nothing new since the email")
	}
	d.add(hitsFor("b", 5, true), "clamav", now.Add(2*time.Minute))
	if d.due(now.Add(3 * time.Minute)) {
		t.Error("detections are still coming in")
	}
	if !d.due(now.Add(2*time.Minute + digestQuiet)) {
		t.Error("quiet long enough, the summary is due")
	}
	// an outbreak that never goes quiet still gets a summary now and then
	d.Last = now.Add(digestFirst + digestEvery).Unix()
	if !d.due(now.Add(digestFirst + digestEvery)) {
		t.Error("an hour since the last email")
	}
	at := time.Unix(d.Last, 0)
	if !d.open(at) || d.open(at.Add(digestGap)) || d.open(now.Add(digestMaxAge)) {
		t.Error("open follows the gap and the max age")
	}
	var none *digest
	if none.open(now) {
		t.Error("no digest is not an open one")
	}
}

func TestDigestText(t *testing.T) {
	now := time.Now()
	d := &digest{ID: "realtime-1", Start: now.Unix()}
	d.add(hitsFor("a", 1, true), "clamav", now)
	title, message, details := d.text()
	if !strings.HasPrefix(message, "1 malicious file on account a. ClamAV flagged") || !strings.Contains(message, "moved to quarantine") || !strings.Contains(details, `"digest_id":"realtime-1"`) {
		t.Fatalf("%s | %s", message, details)
	}
	for i := 0; i < 15; i++ {
		d.add(hitsFor("user"+string(rune('a'+i)), i+2, i%2 == 0), "clamav", now)
	}
	title2, message, _ := d.text()
	if title != title2 {
		t.Fatal("the title changed with the counts, a snooze wouldn't match any more")
	}
	// the account with the most files leads, the list stops at ten
	if !strings.HasPrefix(message, "136 malicious files on 16 accounts: usero (16), usern (15)") || !strings.Contains(message, "and 6 more.") || !strings.Contains(message, "left in place") {
		t.Fatal(message)
	}
}

func TestDigestScanners(t *testing.T) {
	now := time.Now()
	d := &digest{ID: "x", Start: now.Unix()}
	d.add(hitsFor("a", 1, true), "clamav", now)
	d.add(hitsFor("a", 1, true), "imunify", now)
	d.add(hitsFor("b", 1, true), "clamav", now)
	if l := d.label(); l != "ClamAV and ImunifyAV" {
		t.Fatal(l)
	}
	if _, message, details := d.text(); !strings.Contains(message, "ClamAV and ImunifyAV flagged them") || !strings.Contains(details, `"scanners":["clamav","imunify"]`) {
		t.Fatalf("%s | %s", message, details)
	}
	removed := []outcome{{user: "c", path: "/home/c/x.php", display: "/var/www/html/x.php", sig: "s", removed: true}}
	d.add(removed, "maldet", now)
	if d.label() != "ClamAV, ImunifyAV and maldet" || d.remover() != "maldet" {
		t.Fatal(d.label(), d.remover())
	}
}

func TestErrorDue(t *testing.T) {
	runDir, stateDir = t.TempDir(), t.TempDir()
	if !ErrorDue() || ErrorDue() {
		t.Fatal("one error notification per hour")
	}
}

func TestOutcomeTailCleaned(t *testing.T) {
	cases := map[string]string{
		outcomeTail("ImunifyAV", 2, 0, 2): "ImunifyAV cleaned them and kept a copy of each original.",
		outcomeTail("ImunifyAV", 3, 1, 2): "1 moved to quarantine, 2 cleaned by ImunifyAV, 0 left in place.",
		outcomeTail("maldet", 2, 0, 2):    "maldet moved them to its own quarantine.",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
