// ##############################################################################
// Script Name: internal/commands/domaincmd/webmailport.go
// Description: Opens or closes the webmail port in csf, depending on the webmail domain.
// Usage: opencli domain-bg <cert-wait|mail-restart> ARGS...
// Author: Stefan Pejcic
// Created: 24.12.2026
// Last Modified: 24.12.2026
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

package domaincmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/redis"
	"opencli/internal/sh"
)

const webmailPort = 8080 // http://IP:8080, what the panels link to without a working webmail domain

type portAction int

const (
	portKeep portAction = iota
	portOpen
	portClose
	portWait
)

// webmailHost is the domain /webmail goes to, "" when that is an IP address or nothing is set
func webmailHost() string {
	u, err := url.Parse(firstGroup(conf.Lines(redirectsConf), webmailCurRe.Get()))
	if err != nil || net.ParseIP(u.Hostname()) != nil || u.Hostname() == "example.net" {
		return ""
	}
	return u.Hostname()
}

// webmailPortAction follows the panels, they link to IP:8080 without a domain or while it has no DNS record
func webmailPortAction(host string, noDNS, served func(string) bool) portAction {
	switch {
	case host == "" || noDNS(host):
		return portOpen
	case served(host):
		return portClose
	}
	return portWait
}

// hostHasNoDNS is false when the resolver itself fails, the dot at the end keeps the search domain of resolv.conf out
func hostHasNoDNS(host string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := net.DefaultResolver.LookupHost(ctx, strings.TrimSuffix(host, ".")+".")
	var de *net.DNSError
	return errors.As(err, &de) && de.IsNotFound
}

// syncWebmailPort runs after the webmail domain changed, from cron and the update with closeOnly so a port the admin closed isn't opened again
func syncWebmailPort(closeOnly bool) int {
	if !conf.IsFile(csfConf) || !sh.Has("csf") || !conf.IsFile(mailserverCompose) {
		return 0
	}
	onHTTPS := func(h string) bool { return servesCertFor(h, 443) }
	for end := time.Now().Add(pmaCertWait); ; time.Sleep(10 * time.Second) {
		host := webmailHost()
		switch webmailPortAction(host, hostHasNoDNS, onHTTPS) {
		case portOpen:
			if !closeOnly && setCSFPort(webmailPort, true) {
				fmt.Printf("Port %d opened in csf, webmail is used on http://IP:%d until it has a working domain\n", webmailPort, webmailPort)
			}
			return 0
		case portClose:
			// links to the port closed here would stay in the panel for an hour
			redis.DropPattern("openpanel_cache_get_webmail_domain:*")
			if setCSFPort(webmailPort, false) {
				fmt.Printf("Port %d closed in csf, webmail is used on https://%s\n", webmailPort, host)
			}
			return 0
		}
		if closeOnly || time.Now().After(end) {
			return 0
		}
	}
}
