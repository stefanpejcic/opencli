// ##############################################################################
// Script Name: internal/webmail/webmail.go
// Description: Which webmail client (roundcube or golub) the server runs for its users.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 27.11.2026
// Last Modified: 27.11.2026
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

package webmail

import (
	"strings"

	"opencli/internal/conf"
)

// EnvFile holds WEBMAIL_CLIENT next to the mailserver settings.
var EnvFile = "/usr/local/mail/openmail/mailserver.env"

// Service is the compose service users get, roundcube unless the admin switched to golub.
func Service() string {
	if v, _ := conf.Raw(EnvFile, "WEBMAIL_CLIENT"); strings.TrimSpace(v) == "golub" {
		return "golub"
	}
	return "roundcube"
}

// Container is the container name of Service.
func Container() string { return "openadmin_" + Service() }

// Name is how the client shows up on the OpenAdmin services page.
func Name(service string) string {
	if service == "golub" {
		return "Golub (Webmail)"
	}
	return "Roundcube (Webmail)"
}

const pinMark = "extra_hosts: # opencli domain"

// PinHost makes the webmail containers reach the mail hostname on the server's IP: podman copies the host's /etc/hosts into
// them, and with "127.0.0.1 <hostname>" there they look for the mail server in themselves; an empty host only drops the pin
func PinHost(compose, host, ip string) {
	conf.SedFile(compose, func(lines []string) []string {
		var out []string
		for i := 0; i < len(lines); i++ {
			if strings.HasSuffix(lines[i], pinMark) {
				i++
				continue
			}
			out = append(out, lines[i])
		}
		if host == "" || ip == "" {
			return out
		}
		lines, out = out, nil
		for i, l := range lines {
			out = append(out, l)
			if (strings.Contains(l, "container_name: openadmin_roundcube") || strings.Contains(l, "container_name: openadmin_golub")) && !ownHosts(lines, i) {
				ind := l[:len(l)-len(strings.TrimLeft(l, " "))]
				out = append(out, ind+pinMark, ind+`  - "`+host+":"+ip+`"`)
			}
		}
		return out
	})
}

// ownHosts tells if the service line i is in already has extra_hosts the admin added, a second key would break the file
func ownHosts(lines []string, i int) bool {
	indent := func(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }
	key := indent(lines[i])
	in := func(l string) bool { return strings.TrimSpace(l) == "" || indent(l) >= key }
	is := func(l string) bool {
		return indent(l) == key && strings.HasPrefix(strings.TrimSpace(l), "extra_hosts:")
	}
	for j := i; j >= 0 && in(lines[j]); j-- {
		if is(lines[j]) {
			return true
		}
	}
	for j := i; j < len(lines) && in(lines[j]); j++ {
		if is(lines[j]) {
			return true
		}
	}
	return false
}

// roundcubeDBMount keeps roundcube's sqlite database (contacts, identities, settings) on the host, in the container it's gone with the container
const roundcubeDBMount = "./docker-data/roundcube/db:/var/roundcube/db"

// HasRoundcubeDB tells if the database is on the host
func HasRoundcubeDB(compose string) bool {
	return strings.Contains(conf.Read(compose), ":/var/roundcube/db")
}

// AddRoundcubeDB adds the database mount under roundcube's autologin.php one, false when there's nothing to add or no such line to go by
func AddRoundcubeDB(compose string) bool {
	if HasRoundcubeDB(compose) {
		return false
	}
	added := false
	conf.SedFile(compose, func(lines []string) []string {
		var out []string
		for _, l := range lines {
			out = append(out, l)
			item := strings.TrimLeft(l, " ")
			if !added && strings.HasPrefix(item, "- ") && strings.Contains(item, "autologin.php:/var/www/html/public_html/autologin.php") {
				out = append(out, l[:len(l)-len(item)]+"- "+roundcubeDBMount)
				added = true
			}
		}
		return out
	})
	return added
}
