// ##############################################################################
// Script Name: internal/mail/dkim.go
// Description: Removes the DKIM keys of a deleted domain.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 24.12.2026
// Last Modified: 29.12.2026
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

package mail

import (
	"os"
	"path/filepath"
	"strings"

	"opencli/internal/conf"
)

var dkimDir = "/usr/local/mail/openmail/docker-data/dms/config/opendkim"

// HasDKIM is false for anything that isn't a plain folder name, the caller deletes that folder
func HasDKIM(domain string) bool {
	return domain != "" && domain != "." && domain != ".." && domain == filepath.Base(domain) && conf.IsDir(dkimDir+"/keys/"+domain)
}

// RemoveDKIM drops a domain's keys and its lines in the opendkim tables
func RemoveDKIM(domain string) {
	if !HasDKIM(domain) {
		return
	}
	os.RemoveAll(dkimDir + "/keys/" + domain)
	for _, table := range []string{"KeyTable", "SigningTable"} {
		p := dkimDir + "/" + table
		unlock := conf.Lock(p)
		b, err := os.ReadFile(p)
		if err != nil {
			unlock()
			continue
		}
		var out strings.Builder
		for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
			first := ""
			if f := strings.Fields(l); len(f) > 0 {
				first = f[0]
			}
			_, d, key := strings.Cut(first, "._domainkey.")
			if first == "*@"+domain || key && d == domain {
				continue
			}
			out.WriteString(l + "\n")
		}
		conf.WriteInPlace(p, out.String())
		unlock()
	}
}
