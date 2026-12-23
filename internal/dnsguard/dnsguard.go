// ##############################################################################
// Script Name: internal/dnsguard/dnsguard.go
// Description: Keeps accounts away from the DNS server of root's podman networks.
// Author: Stefan Pejcic
// Created: 23.12.2026
// Last Modified: 23.12.2026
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

// Package dnsguard keeps accounts away from the DNS server (aardvark-dns) of root's podman networks.
//
// It listens on the gateway of each network, an address of the host, so anything an account runs can reach it. aardvark-dns 1.16.0 to 1.17.0 loops forever on a TCP query that is cut off (CVE-2026-35406), and the containers of the panel, its database and mail find each other through it. Accounts have an aardvark-dns of their own, in their own network namespace, which this doesn't touch.
package dnsguard

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"opencli/internal/bandwidth"
	"opencli/internal/sh"
)

// Table is the nft table, on its own so a firewall that rebuilds its rules leaves it alone
const Table = "openpanel_dns_guard"

// netDir has one file per network with DNS, the first line starts with the addresses aardvark-dns listens on
var netDir = "/run/containers/networks/aardvark-dns"

// Apply blocks port 53 of the gateways for every account, and returns the gateways. It can run again at any time, networks added since the last run are picked up then.
func Apply() ([]string, error) {
	if !sh.Has("nft") {
		return nil, errors.New("nft is not installed")
	}
	v4, v6 := gateways(netDir)
	if len(v4)+len(v6) == 0 {
		// no container with DNS is running, rules from an earlier run stay
		return nil, nil
	}
	if out, err := sh.C("nft", "-f", "-").Stdin(ruleset(v4, v6)).Timeout(20 * time.Second).Combined(); err != nil {
		return nil, fmt.Errorf("nft: %s", strings.TrimSpace(out))
	}
	return append(v4, v6...), nil
}

func gateways(dir string) (v4, v6 []string) {
	files, _ := filepath.Glob(dir + "/*")
	seen := map[string]bool{}
	for _, f := range files {
		if filepath.Base(f) == "aardvark.pid" {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		// "10.89.0.1,fd00::1 8.8.8.8", the second field is optional
		line, _, _ := strings.Cut(string(b), "\n")
		listen, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		for _, s := range strings.Split(listen, ",") {
			ip, err := netip.ParseAddr(s)
			if err != nil || seen[ip.String()] {
				continue
			}
			seen[ip.String()] = true
			if ip.Is4() {
				v4 = append(v4, ip.String())
			} else {
				v6 = append(v6, ip.WithZone("").String())
			}
		}
	}
	return v4, v6
}

// ruleset replaces the whole table in one step, declaring it first makes the delete work when it doesn't exist
func ruleset(v4, v6 []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "table inet %s\ndelete table inet %s\ntable inet %s {\n\tchain output {\n\t\ttype filter hook output priority filter; policy accept;\n", Table, Table, Table)
	for _, f := range []struct {
		family string
		ips    []string
	}{{"ip", v4}, {"ip6", v6}} {
		if len(f.ips) > 0 {
			// from the first account uid up, which also has the subuids containers with host networking run as
			fmt.Fprintf(&b, "\t\tmeta skuid %d-4294967294 %s daddr { %s } meta l4proto { tcp, udp } th dport 53 reject\n", bandwidth.MinUID, f.family, strings.Join(f.ips, ", "))
		}
	}
	b.WriteString("\t}\n}\n")
	return b.String()
}
