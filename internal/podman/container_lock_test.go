// ##############################################################################
// Script Name: internal/podman/container_lock_test.go
// Description: Tests for the lock between docker-update and sentinel.
// Usage: go test ./internal/podman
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
	"path/filepath"
	"testing"
	"time"
)

func TestContainerLock(t *testing.T) {
	defer func(p string) { ContainerLock = p }(ContainerLock)
	ContainerLock = filepath.Join(t.TempDir(), "lock")

	release := ReplaceContainers(func() { t.Error("nothing to wait for") })
	if _, ok := TouchContainers(); ok {
		t.Fatal("sentinel may touch containers during an update")
	}
	release()

	a, ok := TouchContainers()
	if !ok {
		t.Fatal("no update is running")
	}
	b, ok := TouchContainers()
	if !ok {
		t.Fatal("two sentinel checks should not block each other")
	}
	waited, got := make(chan bool, 1), make(chan func(), 1)
	go func() { got <- ReplaceContainers(func() { waited <- true }) }()
	<-waited
	a()
	select {
	case <-got:
		t.Fatal("the update didn't wait for the second check")
	case <-time.After(50 * time.Millisecond):
	}
	b()
	release = <-got
	start := time.Now()
	told := 0
	WaitForSentinel(300*time.Millisecond, func() { told++ })
	if d := time.Since(start); told != 1 || d < 300*time.Millisecond || d > 5*time.Second {
		t.Errorf("gave up after %v, told %d times", d, told)
	}
	release()
	WaitForSentinel(time.Minute, func() { t.Error("nothing to wait for") })
}
