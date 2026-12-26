// ##############################################################################
// Script Name: internal/commands/useracct/transfer_speed.go
// Description: Splits a transfer into parts and follows the load of both servers while they copy.
// Usage: imported by user-transfer
// Author: Stefan Pejcic
// Created: 25.12.2026
// Last Modified: 25.12.2026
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

package useracct

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"opencli/internal/sh"
	"opencli/internal/tenantfs"
)

const (
	paceEvery    = 4 * time.Second
	fileCost     = 16 << 10  // what one more file costs next to its bytes
	unitMin      = 128 << 20 // smaller parts only add rsync start time
	parallelFrom = 512 << 20
	fastLink     = 40 << 20 // bytes a second, from here compressing is slower than sending
)

// trNode is a folder with what's directly in it, only folders are kept so millions of files fit
type trNode struct {
	bytes, files int64
	kids         map[string]*trNode
}

func (n *trNode) total() (bytes, files int64) {
	bytes, files = n.bytes, n.files
	for _, k := range n.kids {
		b, f := k.total()
		bytes, files = bytes+b, files+f
	}
	return
}

// drop takes a folder out, it isn't copied as files
func (n *trNode) drop(path ...string) {
	for n != nil && len(path) > 1 {
		n, path = n.kids[path[0]], path[1:]
	}
	if n != nil {
		delete(n.kids, path[0])
	}
}

func (n *trNode) weight() int64 {
	b, f := n.total()
	return b + f*fileCost
}

// readTree reads find's "type links inode blocks path" records, a hard linked file counts once
func readTree(r io.Reader) *trNode {
	root := &trNode{}
	seen := map[string]bool{}
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		rec, err := br.ReadString(0)
		if err != nil {
			return root
		}
		f := strings.SplitN(strings.TrimSuffix(rec, "\x00"), " ", 5)
		if len(f) != 5 {
			continue
		}
		dir, name := "", f[4]
		if i := strings.LastIndexByte(name, '/'); i >= 0 {
			dir, name = name[:i], name[i+1:]
		}
		n := root
		walk := func(p string) {
			if n.kids == nil {
				n.kids = map[string]*trNode{}
			}
			if n.kids[p] == nil {
				n.kids[p] = &trNode{}
			}
			n = n.kids[p]
		}
		if dir != "" {
			for _, p := range strings.Split(dir, "/") {
				walk(p)
			}
		}
		if f[0] == "d" && name != "" {
			walk(name)
		}
		if f[0] != "d" && f[1] != "1" {
			if seen[f[2]] {
				continue
			}
			seen[f[2]] = true
		}
		blocks, _ := strconv.ParseInt(f[3], 10, 64)
		n.bytes += blocks * 512
		n.files++
	}
}

// scan lists dir once, both the disk check and the split into parts use it, nil when it can't be read
func (t *transferJob) scan(dir string, filter ...string) *trNode {
	args := append(append([]string{dir}, filter...), "-printf", `%y %n %i %b %P\0`)
	c := sh.LowPrio("find", args...)
	if t.noThrottle {
		c = sh.C("find", args...)
	}
	pr, pw := io.Pipe()
	res := make(chan *trNode)
	go func() { res <- readTree(pr) }()
	c.Stdout(pw).Stderr(nil).Run() // it also fails when a file disappears meanwhile, the rest is still good
	pw.Close()
	if n := <-res; n.files > 0 {
		return n
	}
	return nil
}

func (t *transferJob) scanHome() *trNode {
	d := "/home/" + t.context + "/docker-data"
	return t.scan("/home/"+t.context, "(", "-path", d+"/*", "!", "-path", d+"/volumes", "!", "-path", d+"/volumes/*", ")", "-prune", "-o")
}

// trUnit is one rsync: some subfolders of dir, or only the files directly in it when names is empty
type trUnit struct {
	dir    string
	names  []string
	weight int64
}

func splitTree(n *trNode, dir string, limit int64) []trUnit {
	var out []trUnit
	if n.files > 0 {
		out = append(out, trUnit{dir: dir, weight: n.bytes + n.files*fileCost})
	}
	names := make([]string, 0, len(n.kids))
	for k := range n.kids {
		names = append(names, k)
	}
	sort.Strings(names)
	group := trUnit{dir: dir}
	flush := func() {
		if len(group.names) > 0 {
			out = append(out, group)
		}
		group = trUnit{dir: dir}
	}
	for _, k := range names {
		kid := n.kids[k]
		w := kid.weight()
		if w > limit {
			sub := k
			if dir != "" {
				sub = dir + "/" + k
			}
			out = append(out, splitTree(kid, sub, limit)...)
			continue
		}
		if group.weight+w > limit || len(group.names) >= 200 {
			flush()
		}
		group.names, group.weight = append(group.names, k), group.weight+w
	}
	flush()
	return out
}

// loadScript prints how long each account waited for cpu and disk so far, and the cpu counters
const loadScript = `awk '/^some/ {sub("total=","",$5); print FILENAME, $5}' /sys/fs/cgroup/user.slice/user-[1-9]*.slice/cpu.pressure /sys/fs/cgroup/user.slice/user-[1-9]*.slice/io.pressure 2>/dev/null
awk '/^cpu / {print "idle", $3+$5+$6; print "all", $2+$3+$4+$5+$6+$7+$8+$9}' /proc/stat`

type loadSample struct {
	at        time.Time
	cpu, io   map[string]int64
	idle, all int64
}

func parseLoad(out string, at time.Time) loadSample {
	s := loadSample{at: at, cpu: map[string]int64{}, io: map[string]int64{}}
	for _, l := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), " ")
		n, err := strconv.ParseInt(v, 10, 64)
		switch {
		case !ok || err != nil:
		case k == "idle":
			s.idle = n
		case k == "all":
			s.all = n
		case strings.HasSuffix(k, "/cpu.pressure"):
			s.cpu[k] = n
		case strings.HasSuffix(k, "/io.pressure"):
			s.io[k] = n
		}
	}
	return s
}

// loadRate is how many accounts on average were waiting for cpu and for disk, idle is the share of the cpu that's free or only used by nice processes
type loadRate struct {
	ok, psi       bool
	cpu, io, idle float64
}

func rateBetween(a, b loadSample) loadRate {
	secs := b.at.Sub(a.at).Seconds()
	if secs <= 0 || b.all <= a.all {
		return loadRate{}
	}
	wait := func(x, y map[string]int64) float64 {
		var us float64
		for k, v := range y {
			// an account that just started has no earlier value to compare with
			if old, there := x[k]; there && v > old {
				us += min(float64(v-old), secs*1e6)
			}
		}
		return us / 1e6 / secs
	}
	return loadRate{true, len(b.cpu) > 0, wait(a.cpu, b.cpu), wait(a.io, b.io), float64(b.idle-a.idle) / float64(b.all-a.all)}
}

// mood compares a server with how it was before the copy, accounts that waited already then aren't our doing
func mood(base, now loadRate) (busy, calm bool) {
	if !now.ok {
		return false, true
	}
	cpu, io := now.cpu-base.cpu, now.io-base.io
	// without pressure numbers, like on el9 by default, a full cpu is all there is to go by
	if !now.psi {
		return now.idle < 0.05, now.idle > 0.2
	}
	return cpu > 0.3 || io > 0.3, cpu < 0.1 && io < 0.1
}

// trPace decides how many rsyncs run at once and at what priority
type trPace struct {
	streams, max int
	low          bool
	hold         int
	trying       bool
	lastRate     float64
}

// next backs off right away when accounts start waiting, and adds a stream only while that makes the copy faster
func (p trPace) next(busy, calm bool, rate float64) trPace {
	switch {
	case busy:
		p.streams, p.low, p.hold, p.trying = max(1, p.streams/2), true, 5, false
	case p.hold > 0:
		p.hold--
	case p.trying:
		p.trying = false
		if rate < p.lastRate*1.1 {
			p.streams, p.hold = p.streams-1, 15
		}
	case calm && p.low:
		p.low = false
	case calm && p.streams < p.max:
		p.streams, p.trying, p.lastRate = p.streams+1, true, rate
	}
	return p
}

// trSpeed watches both servers while the transfer runs and changes its rsyncs on the way
type trSpeed struct {
	t                   *transferJob
	mu                  sync.Mutex
	wake                *sync.Cond
	pace                trPace
	full                bool // no backing off, --no-throttle or the account is down for the final copy
	pids                map[int]int64
	sent                int64
	active              int
	link                float64
	srcIdle             float64
	srcBase, dstBase    loadRate
	srcFirst, dstFirst  loadSample
	doneWeight, allWork int64
	stop                chan struct{}
}

func (t *transferJob) loadHere() loadSample {
	return parseLoad(sh.Bash(loadScript).NoErr().Timeout(3*time.Second).Str(), time.Now())
}

func (t *transferJob) loadThere() loadSample {
	return parseLoad(t.ssh(loadScript).Stdin("").NoErr().Timeout(3*time.Second).Str(), time.Now())
}

// quietSpeed is one stream that doesn't watch anything, for small copies
func (t *transferJob) quietSpeed() *trSpeed {
	s := &trSpeed{t: t, pids: map[int]int64{}, full: t.noThrottle, srcIdle: 1, stop: make(chan struct{})}
	s.wake = sync.NewCond(&s.mu)
	s.pace = trPace{streams: 1, max: 1, low: !t.noThrottle}
	return s
}

func (t *transferJob) newSpeed() *trSpeed {
	s := t.quietSpeed()
	s.pace.max = min(4, max(2, runtime.NumCPU()))
	if t.noThrottle {
		s.pace.streams = s.pace.max
	}
	s.srcFirst, s.dstFirst = t.loadHere(), t.loadThere()
	s.link = t.linkSpeed()
	return s
}

// zeros is an endless reader that ends at a deadline
type zeros struct {
	until time.Time
	n     int64
}

func (z *zeros) Read(p []byte) (int, error) {
	if time.Now().After(z.until) {
		return 0, io.EOF
	}
	clear(p)
	z.n += int64(len(p))
	return len(p), nil
}

// linkSpeed sends zeros for a second and a half, 0 when it doesn't work
func (t *transferJob) linkSpeed() float64 {
	z := &zeros{until: time.Now().Add(1500 * time.Millisecond)}
	start := time.Now()
	c := sh.C(t.bulkSSH[0], append(append([]string{}, t.bulkSSH[1:]...), "cat >/dev/null")...)
	if c.StdinReader(z).Quiet().Timeout(20*time.Second).Run() != nil {
		return 0
	}
	return float64(z.n) / time.Since(start).Seconds()
}

// start takes the load before the copy as normal and watches from there
func (s *trSpeed) start() {
	if wait := 2*time.Second - time.Since(s.dstFirst.at); wait > 0 {
		time.Sleep(wait)
	}
	src, dst := s.t.loadHere(), s.t.loadThere()
	s.srcBase, s.dstBase = rateBetween(s.srcFirst, src), rateBetween(s.dstFirst, dst)
	if s.link > 0 {
		how := "compressed"
		if !s.compress() {
			how = "without compression"
		}
		s.t.log(fmt.Sprintf("Connection to the destination: about %s/s, files are sent %s.", checkGB(int64(s.link)), how))
	}
	go s.watch(src, dst)
}

func (s *trSpeed) close() {
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
}

func (s *trSpeed) watch(src, dst loadSample) {
	last := time.Now()
	lastSent, at := int64(0), time.Now()
	for {
		select {
		case <-s.stop:
			return
		case <-time.After(paceEvery):
		}
		newSrc, newDst := s.t.loadHere(), s.t.loadThere()
		here, there := rateBetween(src, newSrc), rateBetween(dst, newDst)
		src, dst = newSrc, newDst
		busyHere, calmHere := mood(s.srcBase, here)
		busyThere, calmThere := mood(s.dstBase, there)

		s.mu.Lock()
		sent := s.countSent()
		rate := float64(sent-lastSent) / time.Since(at).Seconds()
		lastSent, at = sent, time.Now()
		if here.ok {
			s.srcIdle = here.idle
		}
		before := s.pace
		if s.active > 0 && !s.full {
			s.pace = s.pace.next(busyHere || busyThere, calmHere && calmThere, rate)
		}
		now, active := s.pace, s.active
		s.applyPriority()
		pct := int64(0)
		if s.allWork > 0 {
			pct = s.doneWeight * 100 / s.allWork
		}
		s.wake.Broadcast()
		s.mu.Unlock()

		slowed := now.streams < before.streams && !before.trying || now.low && !before.low
		switch {
		case slowed:
			who := "This server"
			if busyThere {
				who = "The destination"
			}
			s.t.log(fmt.Sprintf("%s is busy, slowing down to %d stream(s) at low priority.", who, now.streams))
			last = time.Now()
		case active > 0 && time.Since(last) >= time.Minute:
			prio := "normal"
			if now.low {
				prio = "low"
			}
			s.t.log(fmt.Sprintf("Copied about %d%%, %s/s in %d stream(s) at %s priority.", pct, checkGB(int64(rate)), active, prio))
			last = time.Now()
		}
	}
}

// countSent adds what the running rsyncs wrote to their connection since the last look
func (s *trSpeed) countSent() int64 {
	for pid, old := range s.pids {
		b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/io")
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(l, "wchar: "); ok {
				if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > old {
					s.sent += n - old
					s.pids[pid] = n
				}
			}
		}
	}
	return s.sent
}

func (s *trSpeed) low() bool { return s.pace.low && !s.full }

func (s *trSpeed) applyPriority() {
	for pid := range s.pids {
		sh.SetPrio(pid, s.low())
	}
}

// urgent is for the final copy, the account is down until it ends
func (s *trSpeed) urgent() {
	s.mu.Lock()
	s.full = true
	s.applyPriority()
	s.mu.Unlock()
}

func (s *trSpeed) compress() bool {
	return s.link <= 0 || s.link < fastLink && (s.link < fastLink/4 || s.srcIdle > 0.1)
}

// bulk is an rsync for much data, on its own connection and with the priority and compression that fit right now
func (t *transferJob) bulk(args ...string) *sh.Cmd {
	s := t.speed
	s.mu.Lock()
	low, z := s.low(), s.compress()
	s.mu.Unlock()
	all := append([]string{}, t.bulkCmd[1:]...)
	if z {
		all = append(all, "-z")
	}
	name := t.bulkCmd[0]
	if low {
		all = append(all, "--rsync-path=nice -n19 ionice -c3 rsync")
	}
	return sh.C(name, append(all, args...)...).StdinReader(nil).OnStart(func(pid int) func() {
		s.mu.Lock()
		s.pids[pid] = 0
		s.active++
		s.mu.Unlock()
		sh.SetPrio(pid, low)
		return func() {
			s.mu.Lock()
			delete(s.pids, pid)
			s.active--
			s.wake.Broadcast()
			s.mu.Unlock()
		}
	})
}

// prewarm copies src to dst in parts, several at once, the normal rsync after it picks up whatever this missed
func (t *transferJob) prewarm(tree *trNode, src, dst string, skip map[string]bool, dirsOnly []string) {
	if tree == nil || tree.weight() < parallelFrom {
		return
	}
	top := &trNode{kids: map[string]*trNode{}}
	for k, v := range tree.kids {
		if !skip[k] {
			top.kids[k] = v
		}
	}
	total := top.weight()
	units := splitTree(top, "", max(unitMin, total/32))
	sort.SliceStable(units, func(i, j int) bool { return units[i].weight > units[j].weight })
	// all folders first, a part can't be written into one that isn't there
	if err := t.bulk(append(append([]string{}, dirsOnly...), "--include=*/", "--exclude=*", src+"/", t.remote(dst+"/"))...).Quiet().Run(); err != nil {
		return
	}
	s := t.speed
	s.mu.Lock()
	s.doneWeight, s.allWork = 0, total
	s.mu.Unlock()
	t.log(fmt.Sprintf("Copying %s in %d parts, the number at once follows the load of both servers.", checkGB(total), len(units)))
	var wg sync.WaitGroup
	running := 0
	for _, u := range units {
		s.mu.Lock()
		for running >= s.pace.streams {
			s.wake.Wait()
		}
		running++
		s.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			t.copyUnit(u, src, dst)
			s.mu.Lock()
			running--
			s.doneWeight += u.weight
			s.wake.Broadcast()
			s.mu.Unlock()
		}()
	}
	wg.Wait()
	s.mu.Lock()
	s.allWork = 0
	s.mu.Unlock()
}

// copyUnit starts rsync inside the opened folder, one swapped for a symlink meanwhile can't send it elsewhere
func (t *transferJob) copyUnit(u trUnit, src, dst string) {
	root, err := tenantfs.OpenDir(src, src+"/"+u.dir)
	if err != nil {
		return
	}
	defer root.Close()
	f, err := root.Open(".")
	if err != nil {
		return
	}
	defer f.Close()
	args := []string{"-s"}
	if len(u.names) == 0 {
		args = append(args, "--exclude=*/", "./")
	}
	for _, n := range u.names {
		args = append(args, "./"+n)
	}
	to := dst + "/"
	if u.dir != "" {
		to += u.dir + "/"
	}
	t.bulk(append(args, t.remote(to))...).Dir(fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), f.Fd())).Quiet().Run()
}
