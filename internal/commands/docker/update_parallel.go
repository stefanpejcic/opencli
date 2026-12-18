// ##############################################################################
// Script Name: internal/commands/docker/update_parallel.go
// Description: Replace php-fpm of several accounts at a time without overloading the server.
// Usage: opencli docker-update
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
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/podman"
)

const (
	updMaxParallel = 32
	// a new image that fails for this many accounts and worked for none isn't tried on the others, one alone can have a problem of its own
	updMaxBadAccounts = 2
	// what stays free for everything else on the server
	updFreeRAM = 0.15
	// load per core and percent of the last 10 seconds something waited for CPU or disk, above these no other account is started
	updBusyLoad = 0.8
	updBusyCPU  = 40.0
	updBusyIO   = 25.0
	// how long a busy server is given to calm down before the next account is updated anyway, alone
	updBusyWait     = 3 * time.Minute
	updBusyWaitNext = 15 * time.Second
)

// updParallel is half of the cores, 1 to 4
func updParallel(cores int) int {
	return max(1, min(4, cores/2))
}

// hostLoad is how busy the whole server is
type hostLoad struct {
	cores             int
	load, cpu, io     float64
	totalRAM, freeRAM int64
}

func readHostLoad() hostLoad {
	mem := conf.Read("/proc/meminfo")
	h := hostLoad{cores: runtime.NumCPU(), cpu: pressure(conf.Read("/proc/pressure/cpu")), io: pressure(conf.Read("/proc/pressure/io")),
		totalRAM: statValue(mem, "MemTotal:") << 10, freeRAM: statValue(mem, "MemAvailable:") << 10}
	if f := strings.Fields(conf.Read("/proc/loadavg")); len(f) > 0 {
		h.load, _ = strconv.ParseFloat(f[0], 64)
	}
	return h
}

// pressure is avg10 of the some line in /proc/pressure/*, 0 on kernels without it
func pressure(text string) float64 {
	for _, f := range strings.Fields(text) {
		if v, ok := strings.CutPrefix(f, "avg10="); ok {
			n, _ := strconv.ParseFloat(v, 64)
			return n
		}
	}
	return 0
}

// busy names what there's too little of for a container that needs this much RAM, "" when it can start. reserved is for the ones starting now
func (h hostLoad) busy(need, reserved int64) string {
	switch {
	case h.freeRAM-reserved-need < int64(float64(h.totalRAM)*updFreeRAM):
		return fmt.Sprintf("only %d MB of RAM is free", (h.freeRAM-reserved)>>20)
	case h.load > float64(h.cores)*updBusyLoad:
		return fmt.Sprintf("load is %.1f on %d cores", h.load, h.cores)
	case h.cpu > updBusyCPU:
		return fmt.Sprintf("processes wait for CPU %.0f%% of the time", h.cpu)
	case h.io > updBusyIO:
		return fmt.Sprintf("processes wait for the disk %.0f%% of the time", h.io)
	}
	return ""
}

// updGate lets the next container start when the server has room for it. Busy servers fall back to one at a time
type updGate struct {
	mu       sync.Mutex
	running  int
	reserved int64
	slow     bool
	told     bool
	last     time.Time
	load     func() hostLoad
	sleep    func(time.Duration)
	log      func(string)
	stopped  func() bool
}

// enter is false when the run was stopped meanwhile
func (g *updGate) enter(need int64) bool {
	waited := time.Duration(0)
	for {
		if g.stopped != nil && g.stopped() {
			return false
		}
		g.mu.Lock()
		why := g.load().busy(need, g.reserved)
		limit := updBusyWait
		if g.slow {
			limit = updBusyWaitNext
		}
		// a second between two starts, so the last one shows in the numbers
		calm := why == "" && time.Since(g.last) >= time.Second
		alone := why != "" && g.running == 0 && waited >= limit
		if calm || alone {
			if alone && !g.slow {
				g.log("the server stays busy, " + why + " - continuing with one account at a time")
			} else if calm && g.slow && g.running == 0 {
				g.log("the server is not busy anymore")
			}
			g.slow = alone || (g.slow && why != "")
			g.running++
			g.reserved += need
			g.last = time.Now()
			g.told = false
			g.mu.Unlock()
			return true
		}
		if why != "" && !g.slow && !g.told && waited >= 5*time.Second {
			g.told = true
			g.log("waiting for the server to calm down, " + why)
		}
		g.mu.Unlock()
		g.sleep(time.Second)
		waited += time.Second
	}
}

func (g *updGate) leave(need int64) {
	g.mu.Lock()
	g.running--
	g.reserved -= need
	g.mu.Unlock()
}

// imageTrial lets one account try a new image before the others get it
type imageTrial struct {
	mu   sync.Mutex
	cond *sync.Cond
	st   map[string]*trialState
	// no account starts once the run was stopped
	stopped func() bool
}

type trialState struct {
	good, testing bool
	bad           map[string]bool
}

func newImageTrial() *imageTrial {
	t := &imageTrial{st: map[string]*trialState{}}
	t.cond = sync.NewCond(&t.mu)
	return t
}

// begin waits while another account tries the image, false when it doesn't work and should be skipped
func (t *imageTrial) begin(image string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.st[image]
	if s == nil {
		s = &trialState{bad: map[string]bool{}}
		t.st[image] = s
	}
	for s.testing && !s.good {
		t.cond.Wait()
	}
	if t.stopped != nil && t.stopped() {
		return false
	}
	if !s.good && len(s.bad) >= updMaxBadAccounts {
		return false
	}
	if !s.good {
		s.testing = true
	}
	return true
}

func (t *imageTrial) end(image, ctx string, ok bool) {
	t.mu.Lock()
	s := t.st[image]
	s.testing = false
	if ok {
		s.good = true
	} else {
		s.bad[ctx] = true
	}
	t.mu.Unlock()
	t.cond.Broadcast()
}

// byAccount groups the jobs, an account's php versions share its RAM and compose project so they go one after another
func byAccount(jobs []updJob) [][]updJob {
	var groups [][]updJob
	at := map[string]int{}
	for _, j := range jobs {
		i, ok := at[j.ctx]
		if !ok {
			i = len(groups)
			at[j.ctx] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], j)
	}
	return groups
}

// recreatePHP updates the php-fpm containers, up to u.parallel accounts at the same time
func (u *updState) recreatePHP(jobs []updJob) {
	groups := byAccount(jobs)
	n := min(u.parallel, len(groups))
	if n > 1 {
		u.log(fmt.Sprintf("replacing %d php-fpm container(s) of %d accounts, up to %d accounts at the same time", len(jobs), len(groups), n))
	}
	gate := &updGate{load: readHostLoad, sleep: time.Sleep, log: u.log, stopped: u.stopped.Load}
	trial := newImageTrial()
	trial.stopped = u.stopped.Load
	runAccounts(groups, n, trial, func(j updJob) bool {
		need := phpNeedRAM(j.ctx, j.cname)
		if !gate.enter(need) {
			return false
		}
		defer gate.leave(need)
		return u.recreate(j)
	}, func(j updJob) {
		if u.stopped.Load() {
			return
		}
		u.log(fmt.Sprintf("skipping %s for %s, the new %s did not work for other accounts", j.svc, u.label[j.ctx], j.image))
		u.fail()
	})
}

func runAccounts(groups [][]updJob, n int, trial *imageTrial, run func(updJob) bool, skip func(updJob)) {
	next := make(chan []updJob)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for g := range next {
				for _, j := range g {
					if !trial.begin(j.image) {
						skip(j)
						continue
					}
					trial.end(j.image, j.ctx, run(j))
				}
			}
		}()
	}
	for _, g := range groups {
		next <- g
	}
	close(next)
	wg.Wait()
}

// phpNeedRAM is about what a second container will use, it gets the same traffic as the current one
func phpNeedRAM(ctx, cname string) int64 {
	need := int64(phpMinRAM)
	if cg := podman.Ctx(ctx, "inspect", "-f", "{{.State.CgroupPath}}", cname).NoErr().Str(); cg != "" {
		need = maxInt(cgroupUsed("/sys/fs/cgroup"+cg), need)
	}
	return need
}

// catchSignals keeps ctrl+c, a closed terminal or a shutdown from leaving an account between two containers
func (u *updState) catchSignals() {
	c := make(chan os.Signal, 4)
	signal.Notify(c, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	go func() {
		for sig := range c {
			if sig != syscall.SIGPIPE && !u.stopped.Swap(true) {
				u.log("stopping, finishing the accounts already started")
			}
		}
	}()
}
