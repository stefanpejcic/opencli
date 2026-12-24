// ##############################################################################
// Script Name: internal/commands/domaincmd/pmaport.go
// Description: Closes phpMyAdmin's plain http port in csf once the panel domain serves it over SSL, and opens it again without a domain.
// Usage: opencli domain-bg <cert-wait|mail-restart> ARGS...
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

package domaincmd

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/hostcert"
	"opencli/internal/redis"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

const (
	pmaPort    = 8888 // http://IP:8888, what the panel links to without a domain
	pmaSSLPort = 2053 // https://<domain>:2053, caddy in front of the same container
)

var (
	csfConf     = "/etc/csf/csf.conf"
	csfTCPIn    = rx.New(`^(TCP6?_IN = ")([^"]*)(".*)$`)
	pmaCertWait = 10 * time.Minute
)

// portInList is true for the port itself and for ranges like 8000:9000
func portInList(list string, port int) bool {
	for _, p := range strings.Split(list, ",") {
		lo, hi, ok := strings.Cut(strings.TrimSpace(p), ":")
		if !ok {
			hi = lo
		}
		a, err1 := strconv.Atoi(lo)
		b, err2 := strconv.Atoi(hi)
		if err1 == nil && err2 == nil && a <= port && port <= b {
			return true
		}
	}
	return false
}

// editTCPIn opens or closes the port in the text of csf.conf, a range that has it stays as the admin wrote it
func editTCPIn(lines []string, port int, open bool) ([]string, bool) {
	changed := false
	out := append([]string(nil), lines...)
	for i, l := range out {
		m := csfTCPIn.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		list := m[2]
		if open {
			if strings.HasPrefix(l, "TCP6") || portInList(list, port) {
				continue
			}
			list = strings.TrimPrefix(list+","+strconv.Itoa(port), ",")
		} else {
			var keep []string
			for _, p := range strings.Split(list, ",") {
				if strings.TrimSpace(p) != strconv.Itoa(port) {
					keep = append(keep, p)
				}
			}
			list = strings.Join(keep, ",")
		}
		if list != m[2] {
			out[i] = m[1] + list + m[3]
			changed = true
		}
	}
	return out, changed
}

func setCSFPort(port int, open bool) bool {
	// phpMyAdmin's and the webmail port can change at the same moment
	if f, err := os.OpenFile("/run/opencli-csf-port.lock", os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		defer f.Close()
		syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	lines, changed := editTCPIn(conf.Lines(csfConf), port, open)
	if !changed {
		return false
	}
	conf.SedFile(csfConf, func([]string) []string { return lines })
	sh.C("csf", "-r").Timeout(2 * time.Minute).Quiet().Run()
	return true
}

func tcpIn() string {
	for _, l := range conf.Lines(csfConf) {
		if m := csfTCPIn.FindStringSubmatch(l); m != nil && strings.HasPrefix(l, "TCP_IN") {
			return m[2]
		}
	}
	return ""
}

// servesCertFor is true when 127.0.0.1:port answers with a certificate for the host, who signed it doesn't matter (Cloudflare origin certificates)
func servesCertFor(host string, port int) bool {
	d := &net.Dialer{Timeout: 5 * time.Second}
	c, err := tls.DialWithDialer(d, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: true,
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) == 0 {
				return x509.HostnameError{Host: host}
			}
			return s.PeerCertificates[0].VerifyHostname(host)
		},
	})
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// syncPMAPort runs in the background after the domain changed, the certificate can take a few minutes
func syncPMAPort() int {
	if !conf.IsFile(csfConf) || !sh.Has("csf") {
		return 0
	}
	host, ok := getCurrentDomain()
	if !ok || host == "" {
		return 1
	}
	if host == defaultDomain || isValidIPv4(host) {
		if setCSFPort(pmaPort, true) {
			fmt.Printf("Port %d opened in csf, phpMyAdmin is used on http://IP:%d without a domain\n", pmaPort, pmaPort)
		}
		return 0
	}
	if !portInList(tcpIn(), pmaSSLPort) {
		fmt.Printf("Port %d is closed in csf, so phpMyAdmin stays on port %d\n", pmaSSLPort, pmaPort)
		return 0
	}
	for end := time.Now().Add(pmaCertWait); !hostcert.Has(host) || !servesCertFor(host, pmaSSLPort); time.Sleep(10 * time.Second) {
		if time.Now().After(end) {
			fmt.Printf("https://%s:%d doesn't work yet, so phpMyAdmin stays on port %d\n", host, pmaSSLPort, pmaPort)
			return 0
		}
		// someone set another domain meanwhile, that run takes over
		if now, _ := getCurrentDomain(); now != host {
			return 0
		}
	}
	// the panel remembers for 6 minutes that the domain had no certificate and would still link to the port closed here
	redis.DropKey("openpanel_cache_app.has_ssl:"+host, "openpanel_cache_app.get_openpanel_domain")
	if setCSFPort(pmaPort, false) {
		fmt.Printf("Port %d closed in csf, phpMyAdmin is used on https://%s:%d\n", pmaPort, host, pmaSSLPort)
	}
	return 0
}
