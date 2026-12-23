// ##############################################################################
// Script Name: internal/podman/caddy_standby.go
// Description: Serve the websites from a second caddy while the caddy container is replaced, so nobody waits.
// Usage: imported by opencli update and docker-update
// Author: Stefan Pejcic
// Created: 23.12.2026
// Last Modified: 23.12.2026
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

package podman

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"opencli/internal/sh"
)

const caddyStandby = "caddy_standby"

// CaddyStandby starts a second caddy on image next to the running one. Caddy opens its ports with SO_REUSEPORT, so both take connections
// and the caddy container can be replaced meanwhile. done waits until the replaced caddy listens and then stops the second one.
func CaddyStandby(image string) (done func(), err error) {
	if out := sh.C("podman", "inspect", "-f", "{{.HostConfig.NetworkMode}}", "caddy").NoErr().Str(); out != "host" {
		return nil, errors.New("caddy doesn't use the host network")
	}
	if !caddyListens("caddy") {
		return nil, errors.New("caddy doesn't listen on port 80")
	}
	// the second one needs about as much memory as the first, with the waf rules loaded for every domain that's a lot
	used, free := procKB("/proc/"+caddyPid("caddy")+"/status", "VmRSS:"), procKB("/proc/meminfo", "MemAvailable:")
	if used == 0 || free < used*3/2+256*1024 {
		return nil, fmt.Errorf("not enough free memory for a second caddy, %d MB available and caddy uses %d MB", free/1024, used/1024)
	}
	sh.C("podman", "rm", "-f", "-t", "0", caddyStandby).Quiet().Run()
	// connections one caddy has not accepted yet when it stops go to the other one, without this the kernel resets them
	const migrate = "/proc/sys/net/ipv4/tcp_migrate_req"
	before, _ := os.ReadFile(migrate)
	if len(before) > 0 {
		os.WriteFile(migrate, []byte("1"), 0o644)
	}
	stop := func() {
		sh.C("podman", "rm", "-f", "-t", "20", caddyStandby).Quiet().Run()
		if len(before) > 0 {
			os.WriteFile(migrate, before, 0o644)
		}
	}
	args := []string{"run", "-d", "--name", caddyStandby, "--network", "host", "--cap-add", "NET_ADMIN", "-w", "/etc/caddy/",
		// its own admin address, opencli and the panel reload the caddy container through the default one
		"-e", "CADDY_ADMIN=unix//tmp/standby-admin.sock"}
	for _, m := range strings.Split(sh.C("podman", "inspect", "-f", `{{range .HostConfig.Binds}}{{println .}}{{end}}`, "caddy").NoErr().Str(), "\n") {
		if m = strings.TrimSpace(m); m != "" {
			args = append(args, "-v", m)
		}
	}
	if out, err := sh.C("podman", append(args, image)...).Timeout(60 * time.Second).Combined(); err != nil {
		stop()
		return nil, errors.New("a second caddy did not start: " + strings.TrimSpace(out))
	}
	if !waitCaddyListens(caddyStandby, CaddyStartWait) {
		stop()
		return nil, errors.New("a second caddy did not open its ports")
	}
	return func() {
		waitCaddyListens("caddy", CaddyStartWait)
		stop()
	}, nil
}

func waitCaddyListens(name string, wait time.Duration) bool {
	for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		if caddyListens(name) {
			// ports open one after another, let the last ones open too
			time.Sleep(2 * time.Second)
			return caddyListens(name)
		}
		if st := State(name); st == "exited" || st == "stopped" || st == "dead" {
			return false
		}
	}
	return false
}

func caddyPid(name string) string {
	return sh.C("podman", "inspect", "-f", "{{.State.Pid}}", name).NoErr().Str()
}

// caddyListens looks at the container's own sockets, a request to port 80 could be answered by the other caddy
func caddyListens(name string) bool {
	pid := caddyPid(name)
	if pid == "" || pid == "0" {
		return false
	}
	own := map[string]bool{}
	fds, _ := filepath.Glob("/proc/" + pid + "/fd/*")
	for _, fd := range fds {
		if l, err := os.Readlink(fd); err == nil && strings.HasPrefix(l, "socket:[") {
			own[strings.TrimSuffix(strings.TrimPrefix(l, "socket:["), "]")] = true
		}
	}
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, _ := os.ReadFile(f)
		for _, inode := range listenInodes(string(b), 80) {
			if own[inode] {
				return true
			}
		}
	}
	return false
}

// listenInodes returns the socket inodes that listen on port in the text of /proc/net/tcp
func listenInodes(table string, port int) []string {
	var out []string
	suffix := fmt.Sprintf(":%04X", port)
	for _, l := range strings.Split(table, "\n") {
		if f := strings.Fields(l); len(f) > 9 && strings.HasSuffix(f[1], suffix) && f[3] == "0A" {
			out = append(out, f[9])
		}
	}
	return out
}

// procKB reads one "Name:  123 kB" line
func procKB(file, key string) int {
	f, err := os.Open(file)
	if err != nil {
		return 0
	}
	defer f.Close()
	for s := bufio.NewScanner(f); s.Scan(); {
		if p := strings.Fields(s.Text()); len(p) > 1 && p[0] == key {
			n, _ := strconv.Atoi(p[1])
			return n
		}
	}
	return 0
}
