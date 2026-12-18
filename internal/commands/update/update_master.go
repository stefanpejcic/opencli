// ##############################################################################
// Script Name: internal/commands/update/update_master.go
// Description: On a multi-server slave, opencli update downloads from the master first and from GitHub and Docker Hub when that fails.
// Usage: opencli update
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

package update

import (
	"os"
	"strings"
	"time"

	"opencli/internal/cluster"
	"opencli/internal/sh"
)

// masterDownload gets url through the master into dest, ok is false when this isn't a slave or the master can't help,
// and the caller downloads it directly. code is wget's: 0 done, 8 the file doesn't exist
func masterDownload(url, dest string) (code int, ok bool) {
	bin := cluster.SlaveBin()
	if bin == "" {
		return 0, false
	}
	switch sh.Code(sh.C(bin, "cluster-image", "file", url, dest).Timeout(time.Hour).Quiet().Run()) {
	case 0:
		return 0, true
	case 4:
		return 8, true
	}
	os.Remove(dest)
	return 0, false
}

// masterHas is wgetSpider through the master, ok is false when the master can't tell
func masterHas(url string) (exists, ok bool) {
	bin := cluster.SlaveBin()
	if bin == "" {
		return false, false
	}
	switch sh.Code(sh.C(bin, "cluster-image", "file", url).Timeout(10 * time.Minute).Quiet().Run()) {
	case 0:
		return true, true
	case 4:
		return false, true
	}
	return false, false
}

// masterPull copies an image from the master into root's store, false sends the caller to the registry
func masterPull(img string) bool {
	bin := cluster.SlaveBin()
	if bin == "" {
		return false
	}
	q := qualifyImage(img)
	return sh.C(bin, "cluster-image", "pull", q, "containers-storage:"+q).Timeout(2*time.Hour).Quiet().Run() == nil
}

// qualifyImage is the full name podman stores, docker.io/library/<name> for official images
func qualifyImage(image string) string {
	first, _, hasSlash := strings.Cut(image, "/")
	switch {
	case !hasSlash:
		return "docker.io/library/" + image
	case !strings.Contains(first, ".") && !strings.Contains(first, ":") && first != "localhost":
		return "docker.io/" + image
	}
	return image
}
