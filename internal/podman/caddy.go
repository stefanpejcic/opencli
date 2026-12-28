// ##############################################################################
// Script Name: internal/podman/caddy.go
// Description: Check a new caddy image before it serves the websites and go back to the old one when it does not.
// Usage: imported by opencli update and docker-update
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
	"net/http"
	"time"

	"opencli/internal/sh"
)

// CaddyStartWait is how long a new caddy gets to answer, it loads the waf rules first
var CaddyStartWait = time.Minute

// CaddyValidate runs caddy validate of the new image on the server's Caddyfile, with the mounts of the caddy service so imports and waf rules resolve
func CaddyValidate(image string) (string, error) {
	return sh.C("podman", "run", "--rm", "--network", "none",
		"-v", "/etc/openpanel/caddy/Caddyfile:/etc/caddy/Caddyfile:ro",
		"-v", "/etc/openpanel/caddy/:/etc/openpanel/caddy:ro",
		// custom SSL certificates the Caddyfile loads, without them validate fails on every server that has one
		"-v", "/etc/openpanel/caddy/ssl:/data/caddy/certificates:ro",
		"-v", "/var/log/caddy/:/var/log/caddy/",
		image, "caddy", "validate", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile").Timeout(120 * time.Second).Combined()
}

// CaddyResponds is true once caddy answers on port 80, false after wait or right away when the container stops
func CaddyResponds(wait time.Duration) bool {
	c := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for end := time.Now().Add(wait); ; time.Sleep(time.Second) {
		// while a second caddy serves the websites the answer could be from that one
		if IsRunning("caddy") && (State(caddyStandby) != "running" || caddyListens("caddy")) {
			if resp, err := c.Get("http://127.0.0.1/check"); err == nil {
				resp.Body.Close()
				return true
			}
		}
		if st := State("caddy"); time.Now().After(end) || st == "exited" || st == "stopped" || st == "dead" {
			return false
		}
	}
}

// CaddyBack starts caddy again on oldID after the new image didn't answer
func CaddyBack(oldID, image string) bool {
	if oldID == "" || !sh.C("podman", "tag", oldID, image).Quiet().OK() {
		return false
	}
	sh.C("podman", "rm", "-f", "-t", "10", "caddy").Quiet().Run()
	RemoveLeftover("caddy")
	if !sh.C("podman-compose", "up", "-d", "--no-deps", "caddy").Dir("/root").Timeout(120 * time.Second).Quiet().OK() {
		return false
	}
	return CaddyResponds(CaddyStartWait)
}
