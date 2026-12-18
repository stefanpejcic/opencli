// ##############################################################################
// Script Name: internal/commands/docker/update_php_swap_test.go
// Description: Tests for the checks before a php-fpm container is replaced without downtime.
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
	"strings"
	"testing"
)

func TestPHPRoomLacks(t *testing.T) {
	ok := phpRoom{ram: 500 << 20, needRAM: 200 << 20, cpu: 1, pids: 100, needPids: 20, disk: 1 << 30}
	cases := map[string]func(*phpRoom){
		"":          func(r *phpRoom) {},
		"RAM":       func(r *phpRoom) { r.ram = 100 << 20 },
		"CPU":       func(r *phpRoom) { r.cpu = 0.1 },
		"processes": func(r *phpRoom) { r.pids = 5 },
		"disk":      func(r *phpRoom) { r.disk = 1 << 20 },
	}
	for want, change := range cases {
		r := ok
		change(&r)
		if got := r.lacks(); !strings.HasPrefix(got, want) || (want == "" && got != "") {
			t.Errorf("%+v: got %q, want %q", r, got, want)
		}
	}
	if got := (phpRoom{ram: -1, cpu: -1, pids: -1, disk: -1, needRAM: 1, needPids: 1}).lacks(); got != "" {
		t.Errorf("unlimited account lacks %q", got)
	}
}

func TestQuotaFree(t *testing.T) {
	head := "Disk quotas for user u (uid 1003): \n Filesystem blocks quota limit grace files quota limit grace\n"
	for out, want := range map[string]int64{
		"":     -1,
		"none": -1,
		head + " /dev/vda2 5076808  51200000 51200000 0 87979 5000000 5000000 0": (51200000 - 5076808) << 10,
		head + " /dev/vda2 600*  500 500 6days 1 0 0 0":                          0,
		head + " /dev/vda2 600  0 0 0 1 0 0 0":                                   -1,
	} {
		if got := quotaFree(out); got != want {
			t.Errorf("%q: got %d, want %d", out, got, want)
		}
	}
}

func TestOldConnections(t *testing.T) {
	unix := `Num       RefCount Protocol Flags    Type St Inode Path
0: 00000002 00000000 00010000 0001 01 1 /run/php/php-fpm-8.5/www.sock
0: 00000003 00000000 00000000 0001 03 2 /run/php/php-fpm-8.5/www.sock
0: 00000003 00000000 00000000 0001 03 3 /run/php/php-fpm-8.5/www.sock.1a2b3c4d
0: 00000003 00000000 00000000 0001 03 4`
	if n := oldConnections(unix, "/run/php/php-fpm-8.5/www.sock"); n != 1 {
		t.Errorf("got %d, want 1", n)
	}
}
