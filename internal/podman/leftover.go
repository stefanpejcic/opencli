// ##############################################################################
// Script Name: internal/podman/leftover.go
// Description: Remove what is left of a container that podman could not delete completely.
// Usage: imported by opencli update, docker-update and sentinel
// Author: Stefan Pejcic
// Created: 28.12.2026
// Last Modified: 28.12.2026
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
	"errors"
	"os"
	"regexp"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

var leftoverMount = regexp.MustCompile(`mount point "(/var/lib/containers/storage/overlay/[0-9a-f]{64}/merged)": directory not empty`)

// leftoverID finds the storage-only row of name in podman ps --external output, --filter name is ignored for those so the name is matched here
func leftoverID(ps, name string) string {
	for _, l := range strings.Split(ps, "\n") {
		if f := strings.Fields(l); len(f) > 2 && f[1] == name && f[2] == "Storage" {
			return f[0]
		}
	}
	return ""
}

// RemoveLeftover removes a storage-only leftover of a root container, it keeps the name taken and compose can't create the container again
// id is empty when there was none
func RemoveLeftover(name string) (id string, err error) {
	id = leftoverID(sh.C("podman", "ps", "-a", "--external", "--format", "{{.ID}} {{.Names}} {{.Status}}").Timeout(20*time.Second).NoErr().Str(), name)
	if id == "" {
		return "", nil
	}
	rm := func() (string, error) {
		return sh.C("podman", "rm", "--storage", "--force", id).Timeout(30 * time.Second).Combined()
	}
	out, err := rm()
	if err == nil {
		return id, nil
	}
	if m := leftoverMount.FindStringSubmatch(out); m != nil && clearStubs(m[1], conf.Read("/proc/mounts")) {
		if out, err = rm(); err == nil {
			return id, nil
		}
	}
	l := strings.Split(strings.TrimSpace(out), "\n")
	return id, errors.New(l[len(l)-1])
}

// clearStubs deletes the 0-byte bind stubs and empty dirs podman refuses to remove, never real files or a mounted dir
func clearStubs(merged, mounts string) bool {
	if st, err := os.Stat(merged); err != nil || !st.IsDir() || strings.Contains(mounts, " "+merged+" ") {
		return false
	}
	sh.C("find", merged, "-mindepth", "1", "-xdev", "-type", "f", "-empty", "-delete").Quiet().Run()
	sh.C("find", merged, "-mindepth", "1", "-depth", "-xdev", "-type", "d", "-empty", "-delete").Quiet().Run()
	return true
}
