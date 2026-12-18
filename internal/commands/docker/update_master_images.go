// ##############################################################################
// Script Name: internal/commands/docker/update_master_images.go
// Description: On a multi-server slave, docker-update takes images from the master, which pulls each one once.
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
	"strings"
	"sync"
	"time"

	"opencli/internal/cluster"
	"opencli/internal/sh"
)

// the master pulls an image from the registry once and every slave copies it from there, a slave
// that can't reach the master (or is paused) goes to the registry as before

// image -> id of the image the master has for its digest, the id stays the same however it's copied
var updMasterIDs sync.Map

// updMasterDigest is the registry digest as the master sees it, "" when this isn't a slave or the master can't tell
func updMasterDigest(image string) string {
	bin := cluster.SlaveBin()
	if bin == "" {
		return ""
	}
	img := updQualify(image)
	f := strings.Fields(sh.C(bin, "cluster-image", "info", img).Timeout(6 * time.Minute).NoErr().Str())
	if len(f) != 2 || !strings.HasPrefix(f[0], "sha256:") {
		return ""
	}
	updMasterIDs.Store(img, f[1])
	return f[0]
}

// hasMasterImage is true when the store has the image the master would send, its copy has no registry digest to compare
func (u *updState) hasMasterImage(store, image string) bool {
	v, ok := updMasterIDs.Load(updQualify(image))
	return ok && v.(string) != "" && u.imageID(store, image) == v.(string)
}

// pullFromMaster copies the image from the master into the store, false sends the caller to the registry
func (u *updState) pullFromMaster(store, image string) bool {
	bin := cluster.SlaveBin()
	if bin == "" {
		return false
	}
	img := updQualify(image)
	dest := "containers-storage:" + img
	if store == "shared" {
		dest = "containers-storage:[overlay@" + u.shared + "+" + updRunroot + "]" + img
	}
	out, err := sh.C(bin, "cluster-image", "pull", img, dest).Timeout(2 * time.Hour).Combined()
	if err != nil {
		if sh.Code(err) != 3 {
			u.log("  " + image + " not taken from the master (" + updLastLine(out) + "), pulling it from the registry")
		}
		return false
	}
	from := "the master"
	switch {
	case strings.Contains(out, "own images"):
		from = "the master's own images"
	case strings.Contains(out, "registry pull"):
		from = "the master, pulled from the registry"
	}
	u.log("  " + image + " taken from " + from)
	return true
}
