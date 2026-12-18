// ##############################################################################
// Script Name: internal/commands/update/update_version_test.go
// Description: Check if update is available, install updates.
// Usage: opencli update [--check | --force [--no-restart] | --admin | --panel | --cli | --translations | --system | --modules | --compose | --env | --php | --wp | --ols | --litespeed | --apache | --clamav | --phpmyadmin | --postgres | --skeleton | --ssh | --varnish | --cron | --caddy]
// Author: Stefan Pejcic
// Created: 10.10.2023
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

package update

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAutoVersion(t *testing.T) {
	tags := func() []string {
		return []string{"latest", "3.0.0", "2.1.0-beta", "2.0.40", "2.0.9", "2.0.39", "1.9.9"}
	}
	for _, c := range []struct {
		local, remote string
		patch, major  bool
		want          string
	}{
		{"2.0.38", "2.0.39", true, true, "2.0.39"},
		{"2.0.38", "2.0.39", true, false, "2.0.39"},
		{"2.0.38", "2.1.0", true, false, "2.1.0"},
		{"2.0.38", "2.0.39", false, true, ""},
		{"2.0.38", "2.1.0", false, true, ""},
		{"2.0.38", "3.0.0", false, true, "3.0.0"},
		{"2.0.38", "3.0.0", true, true, "3.0.0"},
		{"2.0.38", "3.0.0", true, false, "2.0.40"},
		{"2.0.40", "3.0.0", true, false, ""},
		{"2.0.38", "3.0.0", false, false, ""},
	} {
		if got := autoVersion(c.local, c.remote, c.patch, c.major, tags); got != c.want {
			t.Errorf("%s -> %s autopatch=%v autoupdate=%v: got %q, want %q", c.local, c.remote, c.patch, c.major, got, c.want)
		}
	}
}

func TestIsVersionSkipped(t *testing.T) {
	orig := skipVersionsFile
	defer func() { skipVersionsFile = orig }()
	skipVersionsFile = filepath.Join(t.TempDir(), "skip_versions")
	if isVersionSkipped("2.0.2") {
		t.Fatal("nothing is skipped without the file")
	}
	os.WriteFile(skipVersionsFile, []byte("2.0.22\r\n 2.1.0 \n12.0.3"), 0o644)
	for v, want := range map[string]bool{"2.0.22": true, "2.1.0": true, "12.0.3": true, "2.0.2": false, "2.0.3": false, "2.1": false, "": false} {
		if got := isVersionSkipped(v); got != want {
			t.Errorf("%q: got %v", v, got)
		}
	}
}
