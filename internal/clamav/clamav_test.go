// ##############################################################################
// Script Name: internal/clamav/clamav_test.go
// Description: Tests for starting ClamAV on demand and stopping it when idle
// Usage: go test ./internal/clamav/
// Author: Stefan Pejcic
// Created: 31.12.2026
// Last Modified: 31.12.2026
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

package clamav

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tmp(t *testing.T) {
	t.Helper()
	d := t.TempDir()
	old := []string{useLock, startLock, sigStamp, envFile, composeFile}
	oldInspect, oldAnswers := inspect, answers
	useLock, startLock, sigStamp, envFile, composeFile = d+"/use", d+"/start", d+"/sig", d+"/.env", d+"/docker-compose.yml"
	t.Cleanup(func() {
		useLock, startLock, sigStamp, envFile, composeFile = old[0], old[1], old[2], old[3], old[4]
		inspect, answers = oldInspect, oldAnswers
	})
}

func TestIdleMinutes(t *testing.T) {
	for v, want := range map[string]int{"": 0, `""`: 0, "10": 10, "0": 0, `"30"`: 30, "-5": 10, "x": 10} {
		if got := idleMinutes(v); got != want {
			t.Errorf("%q: %d, want %d", v, got, want)
		}
	}
}

func TestAvailable(t *testing.T) {
	for _, c := range []struct {
		b      box
		module bool
		ok     bool
	}{
		{box{}, false, false},
		{box{}, true, true},
		{box{exists: true, policy: "unless-stopped"}, false, true},
		{box{exists: true, policy: "no"}, true, false},
		{box{exists: true, running: true, policy: "no"}, false, true},
	} {
		if err := available(c.b, c.module); (err == nil) != c.ok {
			t.Errorf("%+v module %v: %v", c.b, c.module, err)
		}
	}
}

func TestUseLockIsShared(t *testing.T) {
	tmp(t)
	if inUse() {
		t.Fatal("in use with no scan")
	}
	a, _ := open(useLock)
	b, _ := open(useLock)
	if flock(a, 1) != nil || flock(b, 1) != nil {
		t.Fatal("two scans can't run at once")
	}
	a.Close()
	if !inUse() {
		t.Error("one scan still runs")
	}
	b.Close()
	if inUse() {
		t.Error("still in use after the last scan")
	}
}

func TestStopIdleLeavesAScanAlone(t *testing.T) {
	tmp(t)
	os.WriteFile(envFile, []byte("CLAMAV_IDLE_STOP=10\n"), 0o600)
	inspect = func() box { return box{exists: true, running: true} }
	scan, _ := open(useLock)
	defer scan.Close()
	if err := flock(scan, 1); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	os.Chtimes(useLock, past, past)
	if StopIdle() {
		t.Fatal("stopped during a scan longer than the idle time")
	}
	// a killed scan leaves the time of the last check behind
	if time.Since(modTime(useLock)) > time.Minute {
		t.Error("last use wasn't moved while the scan runs")
	}
}

func TestIdleFor(t *testing.T) {
	now := time.Now()
	if d := idleFor(box{started: now.Add(-time.Minute)}, now.Add(-time.Hour), now); d != time.Minute {
		t.Errorf("a start by hand should count as use, got %v", d)
	}
	if d := idleFor(box{started: now.Add(-time.Hour)}, now.Add(-2*time.Minute), now); d != 2*time.Minute {
		t.Errorf("got %v", d)
	}
}

func TestEnsureDoesntStartARunningOne(t *testing.T) {
	tmp(t)
	inspect = func() box { return box{exists: true, running: true, started: time.Now()} }
	n := 0
	answers = func() bool { n++; return n > 3 }
	var steps []string
	if err := ensure(func(s string) { steps = append(steps, s) }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(steps, ",") != StepLoad {
		t.Errorf("steps %v", steps)
	}
}

func TestParseBox(t *testing.T) {
	b := parseBox("true|unless-stopped|abc|1700000000|1700000100\n")
	if !b.exists || !b.running || b.policy != "unless-stopped" || b.image != "abc" || b.started.Unix() != 1700000100 {
		t.Errorf("%+v", b)
	}
	if parseBox("").exists {
		t.Error("no output means no container")
	}
}

func TestImageAndDependency(t *testing.T) {
	tmp(t)
	os.WriteFile(envFile, []byte("CLAMAV_VERSION=\"1.4\"\nCLAMAV_IDLE_STOP=10\n"), 0o600)
	os.WriteFile(composeFile, []byte("services:\n  clamav:\n    image: clamav/clamav:${CLAMAV_VERSION}\n  openpanel:\n    depends_on:\n      - openpanel_mysql\n      - clamav\n      - clamav-other\n"), 0o600)
	if got := image(); got != "docker.io/clamav/clamav:1.4" {
		t.Error(got)
	}
	dropDependency()
	b, _ := os.ReadFile(composeFile)
	if !strings.Contains(string(b), "      #- clamav\n      - clamav-other") {
		t.Errorf("%s", b)
	}
	os.WriteFile(envFile, []byte("CLAMAV_IDLE_STOP=0\n"), 0o600)
	os.WriteFile(composeFile, []byte("      - clamav\n"), 0o600)
	dropDependency()
	if b, _ := os.ReadFile(composeFile); string(b) != "      - clamav\n" {
		t.Error("changed with CLAMAV_IDLE_STOP=0")
	}
}

func TestSignatures(t *testing.T) {
	tmp(t)
	if !signatures().IsZero() {
		t.Error("no database yet")
	}
	os.MkdirAll(dbDir(), 0o755)
	os.WriteFile(filepath.Join(dbDir(), "daily.cld"), nil, 0o600)
	if signatures().IsZero() {
		t.Error("daily.cld not seen")
	}
}
