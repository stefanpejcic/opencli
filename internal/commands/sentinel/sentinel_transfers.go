// ##############################################################################
// Script Name: internal/commands/sentinel/sentinel_transfers.go
// Description: Check system services, traffic and resource usage, and log/send custom notifications on request.
// Usage: opencli sentinel [--startup] [--report] [--action=<name> --title=<title> --message=<msg> [--severity=<level>] [--details=<json> [--merge-key=<key>]] [--no-send]] [--relay=<server> [--relay-ip=<ip>]]
// Author: Archil Gogia
// Created: 28.12.2026
// Last Modified: 28.12.2026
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
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"opencli/internal/sh"
)

// domains-transfer leaves a file there until it's done
var domainTransfers = "/etc/openpanel/openpanel/domain-transfers/*.json.running"

// checkDomainTransfers sorts out domain transfers that were killed or cut off by a restart of the server, their websites can be down until then.
// One that still runs is left alone
func (r *run) checkDomainTransfers() {
	if files, _ := filepath.Glob(domainTransfers); len(files) == 0 {
		return
	}
	out, err := sh.Opencli("domains-transfer", "--recover").Timeout(9 * time.Minute).Combined()
	out = strings.TrimSpace(out)
	if out == "" && err == nil {
		return
	}
	hr(r.out)
	r.println("Checking interrupted domain transfers...")
	if err != nil {
		r.fail++
		r.status = 2
		r.printf("%s %s\n", cFail, out)
		r.writeNotification("critical", "system", "A domain transfer was interrupted", fmt.Sprintf("Not everything could be put back, the websites can be down. Open Domains > Transfer to another user for the domain.\n%s", out), "")
		return
	}
	r.warn++
	r.status = max(r.status, 1)
	r.printf("%s %s\n", cWarn, out)
	r.resolveNotification("A domain transfer was interrupted", false)
}
