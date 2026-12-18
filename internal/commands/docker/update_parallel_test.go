// ##############################################################################
// Script Name: internal/commands/docker/update_parallel_test.go
// Description: Tests for updating php-fpm of several accounts at a time.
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

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUpdParallel(t *testing.T) {
	for cores, want := range map[int]int{1: 1, 2: 1, 4: 2, 6: 3, 8: 4, 64: 4} {
		if got := updParallel(cores); got != want {
			t.Errorf("%d cores: got %d, want %d", cores, got, want)
		}
	}
}

func TestHostLoadBusy(t *testing.T) {
	ok := hostLoad{cores: 4, load: 1, totalRAM: 8 << 30, freeRAM: 4 << 30}
	for want, change := range map[string]func(*hostLoad){
		"":           func(h *hostLoad) {},
		"only":       func(h *hostLoad) { h.freeRAM = 1 << 30 },
		"load":       func(h *hostLoad) { h.load = 3.5 },
		"processes":  func(h *hostLoad) { h.cpu = 50 },
		"processes ": func(h *hostLoad) { h.io = 30 },
	} {
		h := ok
		change(&h)
		if got := h.busy(128<<20, 0); !strings.HasPrefix(got, want) || (want == "" && got != "") {
			t.Errorf("%+v: got %q, want %q", h, got, want)
		}
	}
	if ok.busy(128<<20, 3<<30) == "" {
		t.Error("RAM reserved for containers starting now should count")
	}
	if p := pressure("some avg10=12.50 avg60=1.00 avg300=0 total=1\nfull avg10=3.00"); p != 12.5 {
		t.Errorf("pressure %v", p)
	}
}

func TestRunAccounts(t *testing.T) {
	var jobs []updJob
	for i := 0; i < 12; i++ {
		for _, v := range []string{"8.4", "8.5"} {
			jobs = append(jobs, updJob{ctx: fmt.Sprintf("u%d", i), svc: "php-fpm-" + v, image: v})
		}
	}
	var mu sync.Mutex
	inAccount, proven := map[string]int{}, map[string]bool{}
	now, most, done := 0, 0, 0
	runAccounts(byAccount(jobs), 4, newImageTrial(), func(j updJob) bool {
		mu.Lock()
		now++
		most = max(most, now)
		inAccount[j.ctx]++
		if inAccount[j.ctx] > 1 {
			t.Errorf("%s had two versions at once", j.ctx)
		}
		if !proven[j.image] && done > 0 && j.ctx != "u0" {
			t.Errorf("%s started %s before the first account finished it", j.ctx, j.image)
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		now--
		done++
		proven[j.image] = true
		inAccount[j.ctx]--
		mu.Unlock()
		return true
	}, func(j updJob) { t.Errorf("%+v skipped", j) })
	if done != 24 || most < 2 || most > 4 {
		t.Errorf("done %d, at once %d", done, most)
	}
}

func TestRunAccountsBadImage(t *testing.T) {
	var jobs []updJob
	for i := 0; i < 10; i++ {
		jobs = append(jobs, updJob{ctx: fmt.Sprintf("u%d", i), image: "broken"}, updJob{ctx: fmt.Sprintf("u%d", i), image: "fine"})
	}
	var mu sync.Mutex
	ran, skipped := map[string]int{}, 0
	runAccounts(byAccount(jobs), 4, newImageTrial(), func(j updJob) bool {
		mu.Lock()
		defer mu.Unlock()
		ran[j.image]++
		return j.image == "fine"
	}, func(updJob) { mu.Lock(); skipped++; mu.Unlock() })
	if ran["broken"] != updMaxBadAccounts || ran["fine"] != 10 || skipped != 10-updMaxBadAccounts {
		t.Errorf("ran %v, skipped %d", ran, skipped)
	}
}

func TestUpdGateBusyServer(t *testing.T) {
	load := hostLoad{cores: 4, load: 9, totalRAM: 8 << 30, freeRAM: 6 << 30}
	slept := time.Duration(0)
	var logs []string
	g := &updGate{load: func() hostLoad { return load }, sleep: func(d time.Duration) { slept += d }, log: func(s string) { logs = append(logs, s) }}
	g.enter(1)
	if slept != updBusyWait || !g.slow || len(logs) != 2 {
		t.Errorf("first account waited %v, logs %v", slept, logs)
	}
	g.leave(1)
	slept = 0
	g.enter(1)
	if slept != updBusyWaitNext || len(logs) != 2 {
		t.Errorf("next account waited %v, logs %v", slept, logs)
	}
	g.leave(1)
	load.load, g.last = 1, time.Time{}
	slept = 0
	g.enter(1)
	if slept != 0 || g.slow || g.running != 1 {
		t.Errorf("calm server waited %v, slow %v", slept, g.slow)
	}
}

func TestStoppedRunStartsNothing(t *testing.T) {
	g := &updGate{load: func() hostLoad { return hostLoad{cores: 1, totalRAM: 8, freeRAM: 8 << 30} }, sleep: func(time.Duration) {}, log: func(string) {}, stopped: func() bool { return true }}
	if g.enter(1) || g.running != 0 {
		t.Error("the gate let an account in after the run was stopped")
	}
	trial := newImageTrial()
	trial.stopped = func() bool { return true }
	if trial.begin("a") {
		t.Error("an image was tried after the run was stopped")
	}
}

func TestListensOn(t *testing.T) {
	unix := "Num RefCount Protocol Flags Type St Inode Path\n0: 00000002 00000000 00010000 0001 01 1 /run/php/php-fpm-8.5/www.sock.ab\n0: 00000003 00000000 00000000 0001 03 2 /run/php/php-fpm-8.5/www.sock.cd"
	if !listensOn(unix, "/run/php/php-fpm-8.5/www.sock.ab") || listensOn(unix, "/run/php/php-fpm-8.5/www.sock.cd") || listensOn("", "/x") {
		t.Error("wrong listening socket")
	}
}
