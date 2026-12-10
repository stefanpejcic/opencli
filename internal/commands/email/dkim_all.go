// ##############################################################################
// Script Name: internal/commands/email/dkim_all.go
// Description: Generates a DKIM key for every domain that has none.
// Usage: opencli email-server dkim
// Author: Stefan Pejcic
// Created: 08.12.2026
// Last Modified: 08.12.2026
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

package email

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"opencli/internal/conf"
	"opencli/internal/podman"
	"opencli/internal/sh"
)

// dkimMissing lists the domains with a Caddy file and no DKIM key, symlinks are skipped like in srvStart
func dkimMissing(domainsDir, keysDir string) []string {
	entries, _ := os.ReadDir(domainsDir)
	var out []string
	for _, e := range entries {
		d, ok := strings.CutSuffix(e.Name(), ".conf")
		if !ok || e.Type()&os.ModeSymlink != 0 || !sniDomainRe.MatchString(d) {
			continue
		}
		if !conf.IsFile(keysDir + d + "/mail.txt") {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

// dkimLoad copies the keys into /etc/opendkim, dms does that only when the container starts
func dkimLoad() bool {
	script := `
        [[ -d /tmp/docker-mailserver/opendkim/keys ]] || exit 0
        cp -a /tmp/docker-mailserver/opendkim/* /etc/opendkim/ \
            && chown -R opendkim:opendkim /etc/opendkim/ \
            && chmod -R 0700 /etc/opendkim/keys/ \
            && { ! supervisorctl status opendkim 2>/dev/null | grep -q RUNNING || supervisorctl restart opendkim; }`
	return sh.C("podman", "exec", container, "bash", "-c", script).Quiet().Run() == nil
}

// srvDKIMAll makes the missing keys one by one and restarts opendkim once at the end, mail sent while it restarts goes out unsigned
func srvDKIMAll() int {
	missing := dkimMissing(sniDomainsDir, suDKIMDir)
	if len(missing) == 0 {
		fmt.Println("Every domain already has a DKIM key.")
		return 0
	}
	made, failed := 0, 0
	for _, d := range missing {
		if !podman.CanExec(container) {
			fmt.Printf("Error: Container '%s' stopped, %d domains left without a key.\n", container, len(missing)-made-failed)
			break
		}
		sh.C("podman", "exec", container, "setup", "config", "dkim", "domain", d).Stdout(io.Discard).Stderr(io.Discard).Run()
		if !conf.IsFile(suDKIMDir + d + "/mail.txt") {
			fmt.Println("Failed to generate a DKIM key for " + d)
			failed++
			continue
		}
		made++
		fmt.Println("DKIM key generated for " + d)
		suAddDKIMToZone(d)
	}
	if made > 0 && !dkimLoad() {
		suEprintf("Warning: the DKIM keys were saved, but the running mailserver did not load them. Restart the mailserver to start signing with them.\n")
	}
	fmt.Printf("Done: %d generated, %d failed.\n", made, failed)
	if failed > 0 {
		return 1
	}
	return 0
}
