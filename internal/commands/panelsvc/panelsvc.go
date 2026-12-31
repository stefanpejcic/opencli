// ##############################################################################
// Script Name: internal/commands/panelsvc/panelsvc.go
// Description: Fixed actions on the shared containers (caddy, dns, mailserver, webmail, clamav) for the OpenPanel container.
// Usage: opencli panel-svc <action> [args]
// Author: Stefan Pejcic
// Created: 21.12.2026
// Last Modified: 31.12.2026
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
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"opencli/internal/broker"
	"opencli/internal/caddy"
	"opencli/internal/clamav"
	"opencli/internal/cli"
	"opencli/internal/commands/email"
	"opencli/internal/dnssec"
)

func init() {
	cli.Register(&cli.Command{
		Name:   "caddy-reload",
		Desc:   "Reload Caddy, commands that wait for it share one reload.",
		Usage:  "opencli caddy-reload",
		Hidden: true,
		Run: func([]string) int {
			if _, err := caddy.Reload(10 * time.Minute); err != nil {
				return 1
			}
			return 0
		},
	})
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
	masterUser  = "openpanel"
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
		// it starts with the scan, being stopped is no reason to refuse one
		if args[1] == clamav.Container && clamav.OnDemand() {
			fmt.Println(clamav.Available() == nil)
			return 0
		}
		return podman(nil, "container", "inspect", "-f", "{{.State.Running}}", args[1])
	case "dns-check":
		return podman(os.Stdin, "exec", "-i", "openpanel_dns", "sh", "-c", checkZone, "sh", args[1])
	case "dns-reload":
		if dnssec.Enabled(args[1]) {
			if _, err := dnssec.Refresh(args[1]); err != nil {
				fmt.Fprintln(os.Stderr, "panel-svc: the zone could not be signed again: "+err.Error())
			}
		}
		return podman(nil, "exec", "openpanel_dns", "rndc", "reload", args[1])
	case "mail-dkim":
		// cat exits 1 for a missing file, podman's own failures are 125-127
		return podman(nil, "exec", mailserver, "cat", dkimDir+"/"+args[1]+"/mail.txt")
	case "mail-master":
		// ensure: the dovecot master user for webmail autologin exists with the key only root reads, the panel never sees it
		return ensureMaster()
	case "doveconf":
		return podman(nil, "exec", mailserver, "doveconf", "-h", args[1])
	case "webmail-token":
		// the payload with the master password is made here, the panel only names the token and the address it checked is the user's
		pass, err := email.KeyFile(email.DovecotKey())
		if err != nil || pass == "" {
			fmt.Fprintln(os.Stderr, "panel-svc: no dovecot master key")
			return 1
		}
		payload, _ := json.Marshal(map[string]string{
			"email":     args[2],
			"imap_user": args[2] + "*" + masterUser,
			"imap_pass": pass,
			"expires":   time.Now().UTC().Add(30 * time.Second).Format("2006-01-02T15:04:05.000000"),
		})
		return podman(bytes.NewReader(payload), "exec", "-i", "openadmin_roundcube", "sh", "-c", tokenScript, "sh", args[1])
	case "golub-sso":
		// golub's SSO token for the address, signed here so the panel never holds the key
		key, err := email.KeyFile(email.GolubSSOKey())
		if err != nil {
			fmt.Fprintln(os.Stderr, "panel-svc: no golub SSO key")
			return 1
		}
		token, err := golubToken(key, args[1], time.Now())
		if err != nil {
			fmt.Fprintln(os.Stderr, "panel-svc:", err)
			return 1
		}
		fmt.Println(token)
		return 0
	case "clamav-ready":
		// starts ClamAV and prints what it's waiting for, one word a line, so the panel can show it before the scan
		release, err := clamav.Acquire(func(s string) { fmt.Println(s) })
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		release()
		return 0
	case "clamav-scan":
		release, err := clamav.Acquire(nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		defer release()
		// the first line is clamdscan's pid in the container, the panel kills that one when a scan is cancelled
		return podman(os.Stdin, "exec", "-i", "clamav", "sh", "-c", `echo "$$"; exec clamdscan --fdpass --no-summary --file-list=/dev/stdin`)
	case "clamav-kill":
		return podman(nil, "exec", "clamav", "kill", args[1])
	}
	return 2
}

// ensureMaster adds or updates the dovecot master user when its stored hash doesn't match the key, every update writes a new
// salt and the mailserver then chowns every mailbox, so a matching one is left alone
func ensureMaster() int {
	pass, err := email.KeyFile(email.DovecotKey())
	if err != nil || pass == "" {
		fmt.Fprintln(os.Stderr, "panel-svc: no dovecot master key")
		return 1
	}
	out, _ := exec.Command("podman", "exec", mailserver, "setup", "dovecot-master", "list").Output()
	action := "add"
	if strings.Contains(string(out), masterUser) {
		if exec.Command("podman", "exec", mailserver, "sh", "-c", masterCheck, "sh", masterUser, pass).Run() == nil {
			return 0
		}
		action = "update"
	}
	return podman(nil, "exec", mailserver, "setup", "dovecot-master", action, masterUser, pass)
}

// golubToken signs email|expires|nonce|lang|theme the way golub verifies it, golub then logs in as email*openpanel
func golubToken(secret, address string, now time.Time) (string, error) {
	if len(secret) < 32 {
		return "", errors.New("golub SSO key is missing or too short")
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	payload := strings.Join([]string{address, strconv.FormatInt(now.Add(30*time.Second).Unix(), 10), hex.EncodeToString(nonce), "", ""}, "|")
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(payload))
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(payload)) + "." + enc.EncodeToString(m.Sum(nil)), nil
}
