// ##############################################################################
// Script Name: internal/commands/docker/php_replace.go
// Description: Recreate a running php-fpm container from its compose file without downtime, for changes such as new mounts.
// Usage: imported by opencli php-snuffleupagus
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
	"os"

	"opencli/internal/phplisten"
	"opencli/internal/podman"
)

// ReplacePHP recreates an account's running php-fpm service from its compose file the way docker-update replaces it on a new image:
// the new container starts next to the old one, takes over once it answers and the old one finishes its requests.
// replaced is false when nothing changed, why says the reason and the caller recreates it as before; with replaced true why is a warning
func ReplacePHP(ctx, svc string) (replaced bool, why string) {
	cname := svc
	if phplisten.Mode(ctx) == "port" {
		return false, "the webserver reaches it on port 9000, not the socket"
	}
	if podman.Ctx(ctx, "inspect", "-f", `{{index .Config.Labels "`+phpHandoverLabel+`"}}`, cname).NoErr().Str() != "1" {
		return false, "its image doesn't support it"
	}
	if _, err := os.Lstat(phplisten.HostSocket(ctx, svc[len("php-fpm-"):])); err != nil {
		return false, "it has no socket"
	}
	if what := phpFreeRoom(ctx, cname).lacks(); what != "" {
		return false, "the account has not enough " + what
	}
	u := &updState{logFile: os.DevNull, label: map[string]string{ctx: ctx}}
	if !u.swapPHP(ctx, svc, cname, ctx) {
		return false, "the new container did not take over"
	}
	if u.failed > 0 {
		return true, "the old container could not be removed, check it with: podman ps -a"
	}
	return true, ""
}
