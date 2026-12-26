// ##############################################################################
// Script Name: internal/commands/user/block_ip.go
// Description: View, add, or remove blocked IP addresses for a user's domains.
// Usage: opencli user-block_ip <username> [--list='ip_here another_ip' | --delete-all]
// Author: Stefan Pejcic
// Created: 13.03.2026
// Last Modified: 20.11.2026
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

package user

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "user-block_ip",
		Desc:  "View, add, or remove blocked IP addresses for a user's domains.",
		Usage: "opencli user-block_ip <username> [--list='ip_here another_ip' | --delete-all]",
		Run:   blockIP,
	})
}

var (
	blockListRe = rx.New(`(?:remote|client)_ip\s+([0-9A-Fa-f./:]+)`)
)

// blockAddr is an IPv4 or IPv6 address or range as Caddy reads it, one it can't read would stop its reload for all websites
func blockAddr(ip string) (string, bool) {
	if strings.Contains(ip, "/") {
		p, err := netip.ParsePrefix(ip)
		// a /0 is everyone
		if err != nil || p.Bits() == 0 {
			return "", false
		}
		return p.Masked().String(), true
	}
	a, err := netip.ParseAddr(ip)
	if err != nil || a.Zone() != "" {
		return "", false
	}
	return a.Unmap().String(), true
}

// blockRules is the file Caddy imports, client_ip is the visitor behind Cloudflare too
func blockRules(ips []string) string {
	var b strings.Builder
	b.WriteString("@blocked {\n")
	for _, ip := range ips {
		b.WriteString("    client_ip " + ip + "\n")
	}
	b.WriteString("}\n\nrespond @blocked \"Access Denied\" 403\n")
	return b.String()
}

// blockedIn are the addresses in such a file, older ones have remote_ip
func blockedIn(rules string) []string {
	var out []string
	for _, m := range blockListRe.FindAllStringSubmatch(rules, -1) {
		out = append(out, m[1])
	}
	return out
}

func blockIP(args []string) int {
	if len(args) == 0 || len(args) > 2 {
		fmt.Println("Usage: opencli user-block_ip <username> [--list='IP_ADDRESS ANOTHER_IP' | --delete-all]")
		fmt.Println("")
		fmt.Println("Examples:")
		fmt.Println("opencli user-block_ip <username>")
		fmt.Println("opencli user-block_ip <username> --list='11.22.33.44 124.64.23.0/24'")
		fmt.Println("opencli user-block_ip <username> --delete-all")
		return 1
	}
	db.Require()
	username := args[0]
	deleteAll, showIPs, list := false, false, ""
	second := cli.Arg(args, 1)
	if second == "" {
		showIPs = true
	} else if v, ok := strings.CutPrefix(second, "--list="); ok {
		list = v
	} else if second == "--delete-all" {
		deleteAll = true
	} else {
		fmt.Println("Unknown argument: " + second)
	}

	id, ctx := userIDCtx(username)
	if id == "" {
		cli.Fail("FATAL ERROR: user %s does not exist.", username)
	}
	if ctx == "" {
		cli.Fail("FATAL ERROR: docker context for user %s does not exist.", username)
	}
	denyFile := "/etc/openpanel/caddy/deny/" + ctx + ".ips"

	if deleteAll {
		os.WriteFile(denyFile, nil, 0o644)
		reloadCaddyBg()
		return 0
	}
	if showIPs {
		if conf.IsFile(denyFile) {
			for _, ip := range blockedIn(conf.Read(denyFile)) {
				fmt.Println(ip)
			}
		}
		return 0
	}
	if list == "" {
		return 0
	}

	var valid []string
	for _, ip := range strings.FieldsFunc(strings.ReplaceAll(list, "\n", " "), func(r rune) bool { return r == ' ' }) {
		if addr, ok := blockAddr(ip); ok {
			fmt.Printf("Blocking IP %s for user %s...\n", addr, username)
			valid = append(valid, addr)
		} else {
			fmt.Println("Warning: Invalid IP or CIDR skipped: " + ip)
		}
	}
	// a rule without addresses blocks everyone
	if len(valid) == 0 {
		cli.Fail("ERROR: No valid IP addresses in the list, nothing changed.")
	}
	os.MkdirAll(filepath.Dir(denyFile), 0o755) // <1.7.47
	os.WriteFile(denyFile, []byte(blockRules(valid)), 0o644)

	domains, _ := sh.Opencli("domains-user", username).Out()
	hasDomains := false
	imp, impErr := regexp.Compile("import " + denyFile)
	for _, d := range strings.Split(domains, "\n") {
		if !strings.Contains(d, ".") {
			continue
		}
		domainFile := caddyVhostDir + "/" + d + ".conf"
		if !fileExists(domainFile) {
			fmt.Println("Warning: No caddy file for domain " + d)
			continue
		}
		hasDomains = true
		content := conf.Read(domainFile)
		applied := strings.Contains(content, "import "+denyFile)
		if impErr == nil {
			applied = false
			for _, l := range strings.Split(content, "\n") {
				if imp.MatchString(l) {
					applied = true
					break
				}
			}
		}
		if applied {
			fmt.Printf("Blocklist already applied to domain '%s' - skipping.\n", d)
			continue
		}
		lines := strings.Split(content, "\n")
		var out []string
		for i, l := range lines {
			out = append(out, l)
			if strings.Contains(l, "route {") && !(i == len(lines)-1 && l == "") {
				out = append(out, "    # ip-blocker", "    import "+denyFile)
			}
		}
		conf.WriteFileKeep(domainFile, strings.Join(out, "\n"), false)
		fmt.Printf("Blocklist applied for domain '%s'\n", d)
	}
	if hasDomains {
		reloadCaddyBg()
	}
	return 0
}
