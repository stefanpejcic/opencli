// ##############################################################################
// Script Name: internal/commands/docker/update_php_swap.go
// Description: Replace a php-fpm container with one on a newer image while websites keep working.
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
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/phplisten"
	"opencli/internal/podman"
	"opencli/internal/sh"
)

// images with this label give every start its own socket and move www.sock to it once php-fpm answers
const phpHandoverLabel = "com.openpanel.php.handover"

// how long running requests get before the old container is killed, same as process_control_timeout in the image
const phpDrain = 60 * time.Second

// what the account has left while two php-fpm containers of one version run
type phpRoom struct {
	ram, needRAM   int64 // bytes, -1 is unlimited
	cpu            float64
	pids, needPids int64
	disk           int64
}

const (
	phpMinRAM  = 128 << 20
	phpMinCPU  = 0.25
	phpMinPids = 20
	phpMinDisk = 100 << 20
)

// lacks names the first thing there's not enough of, "" when the second container fits
func (r phpRoom) lacks() string {
	mb := func(n int64) string { return strconv.FormatInt(n>>20, 10) + " MB" }
	switch {
	case r.ram >= 0 && r.ram < r.needRAM:
		return fmt.Sprintf("RAM (%s free, %s needed)", mb(r.ram), mb(r.needRAM))
	case r.cpu >= 0 && r.cpu < phpMinCPU:
		return fmt.Sprintf("CPU (%.2f cores free, %.2f needed)", r.cpu, phpMinCPU)
	case r.pids >= 0 && r.pids < r.needPids:
		return fmt.Sprintf("processes (%d free, %d needed)", r.pids, r.needPids)
	case r.disk >= 0 && r.disk < phpMinDisk:
		return fmt.Sprintf("disk space (%s free, %s needed)", mb(r.disk), mb(phpMinDisk))
	}
	return ""
}

// cgroupInt reads a one number cgroup file, -1 for max or a missing file
func cgroupInt(path string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(conf.Read(path)), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// cgroupUsed is the RAM a cgroup uses, page cache is given back when something needs it so it doesn't count
func cgroupUsed(dir string) int64 {
	return cgroupInt(dir+"/memory.current") - statValue(conf.Read(dir+"/memory.stat"), "inactive_file")
}

// statValue is the number after key in a "key value" file like memory.stat or /proc/meminfo
func statValue(text, key string) int64 {
	for _, l := range strings.Split(text, "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[0] == key {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			return n
		}
	}
	return 0
}

func minFree(a, b int64) int64 {
	if a < 0 || (b >= 0 && b < a) {
		return b
	}
	return a
}

func phpFreeRoom(ctx, cname string) phpRoom {
	r := phpRoom{ram: -1, cpu: -1, pids: -1, disk: -1, needRAM: phpMinRAM, needPids: phpMinPids}
	st, err := os.Stat("/home/" + ctx)
	if err != nil {
		return r
	}
	slice := fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice", st.Sys().(*syscall.Stat_t).Uid)

	for _, f := range []string{"memory.max", "memory.high"} {
		if max := cgroupInt(slice + "/" + f); max >= 0 {
			r.ram = minFree(r.ram, maxInt(max-cgroupUsed(slice), 0))
		}
	}
	r.ram = minFree(r.ram, statValue(conf.Read("/proc/meminfo"), "MemAvailable:")<<10)

	// the new one gets the same traffic, so it needs about what the old one uses now
	if cg := podman.Ctx(ctx, "inspect", "-f", "{{.State.CgroupPath}}", cname).NoErr().Str(); cg != "" {
		r.needRAM = maxInt(cgroupUsed("/sys/fs/cgroup"+cg), phpMinRAM)
		r.needPids = maxInt(cgroupInt("/sys/fs/cgroup"+cg+"/pids.current"), phpMinPids)
	}
	if max := cgroupInt(slice + "/pids.max"); max >= 0 {
		r.pids = maxInt(max-cgroupInt(slice+"/pids.current"), 0)
	}

	if f := strings.Fields(conf.Read(slice + "/cpu.max")); len(f) == 2 && f[0] != "max" {
		quota, _ := strconv.ParseFloat(f[0], 64)
		period, _ := strconv.ParseFloat(f[1], 64)
		if period > 0 {
			usage := func() int64 { return statValue(conf.Read(slice+"/cpu.stat"), "usage_usec") }
			t, u := time.Now(), usage()
			time.Sleep(time.Second)
			r.cpu = quota/period - float64(usage()-u)/float64(time.Since(t).Microseconds())
			if r.cpu < 0 {
				r.cpu = 0
			}
		}
	}

	var fs syscall.Statfs_t
	if syscall.Statfs("/home/"+ctx, &fs) == nil {
		r.disk = int64(fs.Bavail) * int64(fs.Bsize)
	}
	r.disk = minFree(r.disk, quotaFree(sh.C("quota", "-u", "-w", "-p", ctx).NoErr().Str()))
	return r
}

func maxInt(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// quotaFree is bytes left under the hard limit in quota -w -p output, -1 without a limit
func quotaFree(out string) int64 {
	free := int64(-1)
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 4 || !strings.HasPrefix(f[0], "/") {
			continue
		}
		used, err1 := strconv.ParseInt(strings.TrimSuffix(f[1], "*"), 10, 64)
		limit, err2 := strconv.ParseInt(f[3], 10, 64)
		if err1 != nil || err2 != nil || limit == 0 {
			continue
		}
		free = minFree(free, maxInt(limit-used, 0)<<10)
	}
	return free
}

// phpHandoverBlocker says why a php-fpm service can't be replaced without a gap, "" when it can
func (u *updState) phpHandoverBlocker(ctx, svc, cname, store, image string) string {
	if phplisten.Mode(ctx) == "port" {
		return "the webserver reaches it on port 9000, not the socket (opencli php-listen " + ctx + " socket)"
	}
	if u.storePodman(store, "image", "inspect", "-f", `{{index .Labels "`+phpHandoverLabel+`"}}`, image).NoErr().Str() != "1" {
		return "the image doesn't support it"
	}
	sock := phplisten.HostSocket(ctx, strings.TrimPrefix(svc, "php-fpm-"))
	if _, err := os.Lstat(sock); err != nil {
		return "it has no socket at " + sock
	}
	if what := phpFreeRoom(ctx, cname).lacks(); what != "" {
		return "the account has not enough " + what
	}
	return ""
}

// oldConnections counts requests still on the old container's socket, the kernel lists them in the namespace of whoever connected
func oldConnections(unix, path string) int {
	n := 0
	for _, l := range strings.Split(unix, "\n") {
		if f := strings.Fields(l); len(f) == 8 && f[5] == "03" && f[7] == path {
			n++
		}
	}
	return n
}

// swapPHP starts the new container next to the old one, which stays until it has finished its requests. The new one has the service's
// name from the start, the old one is renamed to <name>-old. False means nothing changed and the old one still serves
func (u *updState) swapPHP(ctx, svc, cname, label string) bool {
	old := cname + "-old"
	sock := phplisten.HostSocket(ctx, strings.TrimPrefix(svc, "php-fpm-"))
	before, _ := os.Readlink(sock)
	inspect := func(c, f string) string { return podman.Ctx(ctx, "inspect", "-f", f, c).NoErr().Str() }
	oldID := inspect(cname, "{{.Id}}")
	dependents := updDependents(ctx, oldID)

	// left by a run that got killed
	podman.Ctx(ctx, "rm", "-f", "-t", "0", "--ignore", old).Quiet().Run()
	if !podman.Ctx(ctx, "rename", cname, old).Quiet().OK() {
		return false
	}
	back := func(why string) bool {
		u.log(fmt.Sprintf("  %s for %s %s, the old container stays", svc, label, why))
		podman.Ctx(ctx, "rm", "-f", "-t", "0", "--ignore", cname).Quiet().Run()
		if !podman.Ctx(ctx, "rename", old, cname).Quiet().OK() {
			u.log(fmt.Sprintf("  ERROR: could not rename %s back to %s for %s", old, cname, label))
		}
		return false
	}
	dir := filepath.Dir(podman.ComposeFile(ctx))
	up := podman.ComposeCtx(ctx, "up", "-d", "--no-deps", svc).Dir(dir).Quiet().OK()
	if id := inspect(cname, "{{.Id}}"); !up || id == "" || id == oldID {
		return back("did not start")
	}
	// the image moves www.sock only once php-fpm accepts connections
	moved := false
	for end := time.Now().Add(phpDrain); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if now, _ := os.Readlink(sock); now != "" && now != before {
			moved = true
			break
		}
		if n, _ := strconv.Atoi(inspect(cname, "{{.RestartCount}}")); n > 1 {
			return back("keeps exiting")
		}
	}
	if !moved {
		return back("did not answer on its socket")
	}
	u.log(fmt.Sprintf("  %s for %s now answers from the new container, the old one finishes its requests", svc, label))

	u.retirePHP(ctx, svc, old, label, before != "", dependents)
	return true
}

// retirePHP removes the replaced container once its running requests are done
func (u *updState) retirePHP(ctx, svc, old, label string, handover bool, dependents string) {
	inspect := func(c, f string) string { return podman.Ctx(ctx, "inspect", "-f", f, c).NoErr().Str() }
	dir := filepath.Dir(podman.ComposeFile(ctx))
	// an image without handover removes www.sock when it stops, the new link included, so it's killed after its last request
	if !handover {
		ws := inspect(phplisten.EnvValue(ctx, "WEB_SERVER"), "{{.State.Pid}}")
		path := phplisten.SocketDir + "/" + svc + "/www.sock"
		for end := time.Now().Add(phpDrain); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			if oldConnections(conf.Read("/proc/self/net/unix")+"\n"+conf.Read("/proc/"+ws+"/net/unix"), path) == 0 {
				break
			}
		}
		podman.Ctx(ctx, "kill", "-s", "KILL", old).Quiet().Run()
	} else {
		podman.Ctx(ctx, "stop", "-t", strconv.Itoa(int(phpDrain.Seconds())+5), old).Quiet().Run()
	}

	// a webserver created with depends_on on the old container would start it again, it's created once more without it and caddy holds requests meanwhile
	if deps := strings.Fields(dependents); len(deps) > 0 {
		u.log(fmt.Sprintf("  recreating %s for %s once, created depending on the old %s", strings.Join(deps, " "), label, svc))
		podman.Ctx(ctx, "rm", "-f", "-t", "10", "--depend", old).Quiet().Run()
		if !podman.ComposeCtx(ctx, append([]string{"up", "-d", "--no-deps"}, deps...)...).Dir(dir).Quiet().OK() {
			u.log(fmt.Sprintf("  ERROR: failed to start %s for %s - check manually", strings.Join(deps, " "), label))
			u.fail()
		}
		podman.SyncVarnish(ctx)
	}
	podman.Ctx(ctx, "rm", "-f", "-t", "0", "--ignore", old).Quiet().Run()
	if inspect(old, "{{.Id}}") != "" {
		u.log(fmt.Sprintf("  ERROR: could not remove %s for %s", old, label))
		u.fail()
	}
}

// recoverPHP finishes a replacement that was cut off, a killed run leaves both containers or only the old one under <name>-old.
// The state of the account's containers is corrected so this run updates it if needed
func (u *updState) recoverPHP(ctx, old string) {
	cname := strings.TrimSuffix(old, "-old")
	svc, label := cname, u.label[ctx]
	inspect := func(c, f string) string { return podman.Ctx(ctx, "inspect", "-f", f, c).NoErr().Str() }
	sock := phplisten.HostSocket(ctx, strings.TrimPrefix(svc, "php-fpm-"))
	serves := false
	for i := 0; i < 50 && u.cState[ctx+"/"+cname] == "running" && !serves; i++ {
		if i > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		link, _ := os.Readlink(sock)
		serves = listensOn(conf.Read("/proc/"+inspect(cname, "{{.State.Pid}}")+"/net/unix"), phplisten.SocketDir+"/"+svc+"/"+link)
	}
	if serves {
		u.log(fmt.Sprintf("the last update of %s for %s was interrupted, removing its old container", svc, label))
		handover := inspect(old, `{{index .Config.Labels "`+phpHandoverLabel+`"}}`) == "1"
		u.retirePHP(ctx, svc, old, label, handover, updDependents(ctx, inspect(old, "{{.Id}}")))
	} else {
		u.log(fmt.Sprintf("the last update of %s for %s was interrupted, the old container gets its name back", svc, label))
		podman.Ctx(ctx, "rm", "-f", "-t", "0", "--ignore", cname).Quiet().Run()
		if !podman.Ctx(ctx, "rename", old, cname).Quiet().OK() {
			u.log(fmt.Sprintf("  ERROR: could not rename %s back to %s for %s", old, cname, label))
			u.fail()
			return
		}
		u.cState[ctx+"/"+cname], u.cImage[ctx+"/"+cname] = u.cState[ctx+"/"+old], u.cImage[ctx+"/"+old]
	}
	delete(u.cState, ctx+"/"+old)
	delete(u.cImage, ctx+"/"+old)
}

// listensOn is true when a /proc/net/unix list has a listening socket at path
func listensOn(unix, path string) bool {
	for _, l := range strings.Split(unix, "\n") {
		if f := strings.Fields(l); len(f) == 8 && f[3] == "00010000" && f[7] == path {
			return true
		}
	}
	return false
}
