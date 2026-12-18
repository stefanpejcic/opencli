// ##############################################################################
// Script Name: internal/podman/container_lock.go
// Description: Keep sentinel from starting or stopping containers while docker-update replaces them.
// Usage: imported by command packages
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

package podman

import (
	"os"
	"syscall"
	"time"
)

// ContainerLock is held exclusively while docker-update replaces containers and shared by sentinel while it starts or stops them.
// The kernel releases it when the process ends, so a killed run never leaves it behind
var ContainerLock = "/run/opencli-containers.lock"

// ReplaceContainers takes the lock for an update, waiting is called when sentinel has to finish first. Call the result when done
func ReplaceContainers(waiting func()) func() {
	f, err := os.OpenFile(ContainerLock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		waiting()
		syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	return func() { f.Close() }
}

// WaitForSentinel returns when sentinel is done with containers, or after max. A running docker-update counts too
func WaitForSentinel(max time.Duration, waiting func()) {
	for end, told := time.Now().Add(max), false; ; time.Sleep(200 * time.Millisecond) {
		f, err := os.OpenFile(ContainerLock, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		f.Close()
		if err == nil || time.Now().After(end) {
			return
		}
		if !told {
			told = true
			waiting()
		}
	}
}

// TouchContainers is for automatic starts and stops, ok is false while an update replaces containers: leave everything alone then
func TouchContainers() (done func(), ok bool) {
	f, err := os.OpenFile(ContainerLock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}, true
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, false
	}
	return func() { f.Close() }, true
}
