// ##############################################################################
// Script Name: internal/commands/realtime/retry_test.go
// Description: Real-time malware scanning: tests for the failed-scan retries.
// Usage: opencli malware-realtime <status [--json]|enable [--scanner=<name>] [--action=<name>]|disable|scanner <auto|imunify|clamav|maldet>|action <quarantine|notify>|exclude <list|add <folder>|remove <folder>>>
// Author: Stefan Pejcic
// Created: 04.12.2026
// Last Modified: 04.12.2026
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
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRetryDelay(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute}
	for i, w := range want {
		if got := retryDelay(i + 1); got != w {
			t.Errorf("try %d: got %v, want %v", i+1, got, w)
		}
	}
}

func TestRetryBackoff(t *testing.T) {
	r := newRetries()
	f := target{"/home/c/docker-data/volumes/c_html_data/_data/s/a.php", false}
	now := time.Now()
	r.failed([]target{f}, now)
	if len(r.due(now.Add(29*time.Second))) != 0 {
		t.Fatal("due before the first delay")
	}
	got := r.due(now.Add(30 * time.Second))
	if len(got) != 1 || got[0] != f {
		t.Fatalf("not due after the first delay: %v", got)
	}
	// handed out once, the next tick while it's being scanned doesn't send it again
	if len(r.due(now.Add(31*time.Second))) != 0 {
		t.Fatal("handed out twice")
	}
	// the second failure keeps the first failure time and waits longer
	r.failed(got, now.Add(30*time.Second))
	if len(r.due(now.Add(89*time.Second))) != 0 || len(r.due(now.Add(90*time.Second))) != 1 {
		t.Fatal("second delay isn't a minute")
	}
	r.done(got)
	if r.size() != 0 {
		t.Fatal("done didn't forget it")
	}
}

func TestRetryGivesUp(t *testing.T) {
	r := newRetries()
	f := target{"/home/c/docker-data/volumes/c_html_data/_data/s/a.php", false}
	now := time.Now()
	r.failed([]target{f}, now)
	if gave := r.failed([]target{f}, now.Add(retryFor-time.Second)); len(gave) != 0 {
		t.Fatal("gave up too early")
	}
	gave := r.failed([]target{f}, now.Add(retryFor))
	if len(gave) != 1 || gave[0] != f.path || r.size() != 0 {
		t.Fatalf("didn't give up after %v: %v", retryFor, gave)
	}
}

func TestRetryGone(t *testing.T) {
	a := target{"/a.php", false}
	b := target{"/b.php", false}
	if g := gone([]target{a, b}, []target{b}); len(g) != 1 || g[0] != a {
		t.Fatalf("got %v", g)
	}
}

func TestRetrySurvivesRestart(t *testing.T) {
	file := t.TempDir() + "/retry.json"
	vol := "/home/c/docker-data/volumes/c_html_data/_data"
	now := time.Now()
	r := newRetries()
	r.failed([]target{{vol + "/s/a.php", false}, {vol + "/s/inc", true}}, now.Add(-time.Hour))
	r.save(file)
	q := newRetries()
	if n := q.load(file, now); n != 2 {
		t.Fatalf("loaded %d", n)
	}
	// one try right after the restart, the 24 hours still count from the first failure
	if len(q.due(now)) != 2 {
		t.Fatal("not due right after the restart")
	}
	if gave := q.failed([]target{{vol + "/s/a.php", false}}, now.Add(retryFor-time.Hour)); len(gave) != 1 {
		t.Fatal("first failure time was lost")
	}
}

func TestRetryDropGone(t *testing.T) {
	there := filepath.Join(t.TempDir(), "there.php")
	os.WriteFile(there, []byte("x"), 0o644)
	r := newRetries()
	r.failed([]target{{there, false}, {there + ".gone", false}}, time.Now())
	r.dropGone()
	if r.size() != 1 || r.items[there] == nil {
		t.Fatalf("got %d items, want only the file that is still there", r.size())
	}
}

// slowScanner is a scanner that is still starting
type slowScanner struct{ wait chan struct{} }

func (slowScanner) name() string { return "slow" }
func (slowScanner) ready() error { return nil }
func (s slowScanner) scan(t []target, _ extSet) ([]hit, int, error) {
	<-s.wait
	return []hit{{t[0].path, "Test"}}, len(t), nil
}

func TestStopDuringSlowStartKeepsFiles(t *testing.T) {
	file := t.TempDir() + "/pending.json"
	vol := "/home/c/docker-data/volumes/c_html_data/_data"
	now := time.Now()
	p := newPending(2 * time.Second)
	p.add(vol+"/s/a.php", false, now)
	batch := p.due(now.Add(3 * time.Second))
	s := slowScanner{make(chan struct{})}
	sig := make(chan os.Signal, 1)
	sig <- syscall.SIGTERM
	_, _, stopped, err := scanUnlessStopped(s, batch, extSet{}, sig)
	if !stopped || err != nil {
		t.Fatalf("stopped %v, err %v", stopped, err)
	}
	p.putBack(batch, now)
	p.save(file)
	q := newPending(2 * time.Second)
	q.load(file, now)
	if got := q.due(now.Add(time.Hour)); len(got) != 1 || got[0].path != vol+"/s/a.php" {
		t.Fatalf("lost after the restart: %v", got)
	}

	close(s.wait)
	hits, n, stopped, err := scanUnlessStopped(s, batch, extSet{}, sig)
	if stopped || err != nil || n != 1 || len(hits) != 1 {
		t.Errorf("a finished scan has to give its result: %v %d %v %v", hits, n, stopped, err)
	}
}
