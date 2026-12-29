// ##############################################################################
// Script Name: internal/caddy/caddy.go
// Description: Caddy reloads shared by commands that run at the same time.
// Author: Stefan Pejcic
// Created: 29.12.2026
// Last Modified: 29.12.2026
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

package caddy

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

// Config is the Caddyfile as the container sees it
const Config = "/etc/caddy/Caddyfile"

const lockName = "caddy_reload"

// a var for tests, caddy checks the new config itself and keeps the old one when it's bad
var run = func(timeout time.Duration) (string, error) {
	return sh.C("podman", "exec", "caddy", "caddy", "reload", "--config", Config).Timeout(timeout).Combined()
}

// uptime doesn't jump when the clock is changed, and the lock dir is emptied on boot too
var uptime = func() int64 {
	var ts syscall.Timespec
	const clockBoottime = 7
	if _, _, e := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockBoottime, uintptr(unsafe.Pointer(&ts)), 0); e != 0 {
		return 0
	}
	return ts.Nano()
}

func stampFile() string { return conf.LockDir + "/" + lockName + ".last" }

// Reload loads the config files as they are now. Commands that wait for each other share one reload, it only has to start after their change
func Reload(timeout time.Duration) (string, error) {
	asked := uptime()
	end := time.Now().Add(timeout)
	unlock, ok := conf.TryLock(lockName)
	for !ok {
		if time.Now().After(end) {
			return "", sh.ErrTimeout
		}
		time.Sleep(25 * time.Millisecond)
		unlock, ok = conf.TryLock(lockName)
	}
	defer unlock()
	if asked > 0 {
		b, _ := os.ReadFile(stampFile())
		if last, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil && last > asked {
			return "", nil
		}
	}
	started := uptime()
	out, err := run(max(time.Until(end), 5*time.Second))
	// a failed one is never shared, it could be about someone else's file
	if err == nil {
		conf.WriteTmp(stampFile(), []byte(strconv.FormatInt(started, 10)), 0o600)
	}
	return out, err
}

// ReloadBackground is Reload in its own process, for commands that don't wait
func ReloadBackground() { sh.Opencli("caddy-reload").Quiet().Background() }
