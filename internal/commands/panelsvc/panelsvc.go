// ##############################################################################
// Script Name: internal/commands/panelsvc/panelsvc.go
// Description: Fixed actions on the shared containers (caddy, dns, mailserver, webmail, clamav) for the OpenPanel container.
// Usage: opencli panel-svc <action> [args]
// Author: Stefan Pejcic
// Created: 21.12.2026
// Last Modified: 21.12.2026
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

package panelsvc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"opencli/internal/broker"
	"opencli/internal/cli"
)

func init() {
	cli.Register(&cli.Command{
		Name:   "panel-svc",
		Desc:   "Actions on the shared containers for the OpenPanel container, run through the broker.",
		Usage:  "opencli panel-svc <action> [args]",
		Hidden: true,
		Run:    run,
	})
}

const (
	mailserver = "openadmin_mailserver"
	dkimDir    = "/tmp/docker-mailserver/opendkim/keys"
	// named-checkzone reads a temp copy so the live zone is only touched once it passes
	checkZone = `f=$(mktemp); cat > "$f"; named-checkzone "$1" "$f"; rc=$?; rm -f "$f"; exit $rc`
	// sweep unused tokens since autologin.php only reads, the payload holds the master password so it comes on stdin
	tokenScript = `find /tmp -maxdepth 1 -name 'wmt_*' -mmin +2 -delete 2>/dev/null; umask 077 && cat > "/tmp/$1" && chown www-data:www-data "/tmp/$1"`
	masterCheck = `h=$(grep "^$1|" /tmp/docker-mailserver/dovecot-masters.cf | cut -d"|" -f2-); [ -n "$h" ] && doveadm pw -t "$h" -p "$2" >/dev/null 2>&1`
)

// podman runs root podman with our stdio, its exit code is ours
func podman(stdin io.Reader, args ...string) int {
	c := exec.Command("podman", args...)
	c.Stdin, c.Stdout, c.Stderr = stdin, os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		fmt.Fprintln(os.Stderr, err)
		return 125
	}
	return 0
}

// secret reads a password the panel sent on stdin, one line
func secret() (string, bool) {
	b, err := io.ReadAll(io.LimitReader(os.Stdin, 4097))
	s := strings.TrimRight(string(b), "\n")
	return s, err == nil && s != "" && len(s) <= 4096 && !strings.ContainsAny(s, "\x00\n")
}

func run(args []string) int {
	// same checks as the broker, so a direct call can't do more than one through it
	if err := broker.Check(append([]string{"panel-svc"}, args...)); err != nil {
		fmt.Fprintln(os.Stderr, "panel-svc:", err)
		return 2
	}
	switch args[0] {
	case "git-dir":
		if err := gitDir(args[1]); err != nil {
			fmt.Fprintln(os.Stderr, "panel-svc git-dir:", err)
			return 1
		}
		return 0
	case "caddy-reload":
		return podman(nil, "exec", "caddy", "caddy", "reload", "--config", "/etc/caddy/Caddyfile")
	case "containers":
		a := []string{"ps", "--format", "{{.Names}}"}
		if cli.HasFlag(args, "-a") {
			a = []string{"ps", "-a", "--format", "{{.Names}}"}
		}
		return podman(nil, a...)
	case "running":
		return podman(nil, "container", "inspect", "-f", "{{.State.Running}}", args[1])
	case "dns-check":
		return podman(os.Stdin, "exec", "-i", "openpanel_dns", "sh", "-c", checkZone, "sh", args[1])
	case "dns-reload":
		return podman(nil, "exec", "openpanel_dns", "rndc", "reload", args[1])
	case "mail-dkim":
		// cat exits 1 for a missing file, podman's own failures are 125-127
		return podman(nil, "exec", mailserver, "cat", dkimDir+"/"+args[1]+"/mail.txt")
	case "mail-master":
		if args[1] == "list" {
			return podman(nil, "exec", mailserver, "setup", "dovecot-master", "list")
		}
		pass, ok := secret()
		if !ok {
			fmt.Fprintln(os.Stderr, "panel-svc: password expected on stdin")
			return 2
		}
		if args[1] == "check" {
			return podman(nil, "exec", mailserver, "sh", "-c", masterCheck, "sh", args[2], pass)
		}
		return podman(nil, "exec", mailserver, "setup", "dovecot-master", args[1], args[2], pass)
	case "doveconf":
		return podman(nil, "exec", mailserver, "doveconf", "-h", args[1])
	case "webmail-token":
		return podman(os.Stdin, "exec", "-i", "openadmin_roundcube", "sh", "-c", tokenScript, "sh", args[1])
	case "clamav-scan":
		// the first line is clamdscan's pid in the container, the panel kills that one when a scan is cancelled
		return podman(os.Stdin, "exec", "-i", "clamav", "sh", "-c", `echo "$$"; exec clamdscan --fdpass --no-summary --file-list=/dev/stdin`)
	case "clamav-kill":
		return podman(nil, "exec", "clamav", "kill", args[1])
	}
	return 2
}
