// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_dnssec.go
// Description: Signs DNSSEC zones again after an edit and before their signatures expire.
// Author: Stefan Pejcic
// Created: 26.12.2026
// Last Modified: 26.12.2026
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

package sentinel

import (
	"strings"

	"opencli/internal/dnssec"
)

const dnssecTitle = "DNSSEC zones could not be signed"

func (r *run) checkDNSSEC() {
	zones := dnssec.Zones()
	if len(zones) == 0 {
		return
	}
	if !containerRunning("openpanel_dns") {
		r.pass++
		r.printf("%s DNS server is not running, skipping DNSSEC check.\n", cOK)
		return
	}
	var done, failed []string
	for _, z := range zones {
		signed, err := dnssec.Refresh(z)
		switch {
		case err != nil:
			failed = append(failed, "- "+z+": "+err.Error())
		case signed:
			tmo(30, "podman", "exec", "openpanel_dns", "rndc", "reload", z).Quiet().Run()
			done = append(done, z)
		}
	}
	if len(done) > 0 {
		r.printf("%s DNSSEC zones signed again: %s\n", cOK, strings.Join(done, ", "))
	}
	if len(failed) > 0 {
		r.fail++
		r.status = 2
		list := strings.Join(failed, "\n")
		r.printf("%s DNSSEC zones that could not be signed:\n%s\n", cFail, list)
		r.writeNotification("warning", "dns", dnssecTitle, "DNS changes of these domains are not published, and the domains stop working when their signatures expire, 30 days after the last signing:\n"+list+"\nFix the zone, sentinel tries again every 5 minutes.", "")
		return
	}
	r.pass++
	r.printf("%s Signatures of %d DNSSEC zone(s) are up to date.\n", cOK, len(zones))
	r.resolveNotification(dnssecTitle, false)
}
