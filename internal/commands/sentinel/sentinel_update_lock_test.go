// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_update_lock_test.go
// Description: Sentinel leaves containers alone while an update replaces them.
// Usage: go test ./internal/commands/sentinel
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
package sentinel

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"opencli/internal/podman"
)

func TestSentinelSkipsDuringUpdate(t *testing.T) {
	defer func(p string) { podman.ContainerLock = p }(podman.ContainerLock)
	podman.ContainerLock = filepath.Join(t.TempDir(), "lock")
	release := podman.ReplaceContainers(func() {})
	defer release()

	var out bytes.Buffer
	r := &run{out: &out}
	r.skipForUpdate("Services not checked")
	if r.warn != 1 || r.fail != 0 || !strings.Contains(out.String(), "an update is replacing containers") {
		t.Errorf("got %q, warn %d fail %d", out.String(), r.warn, r.fail)
	}
	if _, ok := touchContainers(); ok {
		t.Error("sentinel may touch containers during an update")
	}
	c := &cleanup{}
	c.podman()
	if c.imgErr == "" || c.imgRemoved != nil {
		t.Error("the disk cleanup pruned during an update")
	}
}

func TestReplacedPHP(t *testing.T) {
	for name, want := range map[string]bool{"php-fpm-8.5-old": true, "php-fpm-8.5": false, "nginx-old": false, "cron": false} {
		if replacedPHP(name) != want {
			t.Errorf("%s: got %v", name, !want)
		}
	}
}

// after a reboot every container is stopped until --startup gets to it, a prune of anything but images would delete them
func TestDiskCleanupPrunesOnlyImages(t *testing.T) {
	defer func(p string) { podman.ContainerLock = p }(podman.ContainerLock)
	dir := t.TempDir()
	podman.ContainerLock = filepath.Join(dir, "lock")
	calls := filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	(&cleanup{}).podman()
	out, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	pruned := false
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.Contains(l, "prune") {
			pruned = true
			if !strings.Contains(l, "image prune") {
				t.Errorf("the disk cleanup ran podman %s", l)
			}
		}
	}
	if !pruned {
		t.Error("images weren't pruned")
	}
}
