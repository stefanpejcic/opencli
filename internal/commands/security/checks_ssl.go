// ##############################################################################
// Script Name: internal/commands/security/checks_ssl.go
// Description: Certificates of every domain, expiring and self-signed ones and certificate errors from Caddy, for opencli security status.
// Usage: opencli security status [--json]
// Author: Stefan Pejcic
// Created: 07.12.2026
// Last Modified: 07.12.2026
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

package security

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/sh"
)

var (
	sslDir    = "/etc/openpanel/caddy/ssl"
	caddyLogs = func() string {
		out, _ := sh.C("podman", "logs", "--since", "24h", "caddy").Timeout(30 * time.Second).Combined()
		return out
	}
)

// Caddy renews 30 days before the end, so a certificate this close to it means renewal keeps failing
const sslSoonDays = 14

// certEnd reads the first certificate in a PEM file, self is true when it was issued by Caddy's own CA
func certEnd(path string) (end time.Time, self bool, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return
	}
	c, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return
	}
	self = strings.Contains(c.Issuer.CommonName, "Caddy Local Authority") || c.Issuer.String() == c.Subject.String()
	return c.NotAfter, self, true
}

type acmeErr struct {
	Level      string `json:"level"`
	Logger     string `json:"logger"`
	Identifier string `json:"identifier"`
	ServerName string `json:"server_name"`
	Error      string `json:"error"`
	Msg        string `json:"msg"`
}

// acmeErrors is the domains caddy failed to get a certificate for in the last day, and whether Let's Encrypt rate limited any
func acmeErrors(domains map[string]bool) (failed []string, rateLimited bool) {
	seen := map[string]bool{}
	for _, l := range strings.Split(caddyLogs(), "\n") {
		if !strings.Contains(l, `"error"`) || !strings.HasPrefix(strings.TrimSpace(l), "{") {
			continue
		}
		var e acmeErr
		if json.Unmarshal([]byte(l), &e) != nil || e.Level != "error" || !(strings.Contains(e.Logger, "tls") || strings.Contains(e.Logger, "acme")) {
			continue
		}
		msg := strings.ToLower(e.Error + " " + e.Msg)
		if strings.Contains(msg, "ratelimited") || strings.Contains(msg, "rate limit") || strings.Contains(msg, "too many certificates") {
			rateLimited = true
		}
		id := e.Identifier
		if id == "" {
			id = e.ServerName
		}
		if domains[id] && !seen[id] {
			seen[id] = true
			failed = append(failed, id)
		}
	}
	sort.Strings(failed)
	return
}

func sslLayer() Layer {
	l := Layer{ID: "ssl", Facts: map[string]any{}}
	files, _ := filepath.Glob(caddyDomains + "/*.conf")
	if len(files) == 0 {
		l.State = stMissing
		return l
	}
	acme := filepath.Join(sslDir, "acme-v02.api.letsencrypt.org-directory")
	var none, self, soon, expired []string
	auto, custom := 0, 0
	domains := map[string]bool{}
	for _, f := range files {
		d := strings.TrimSuffix(filepath.Base(f), ".conf")
		domains[d] = true
		s := conf.Read(f)
		var cert string
		switch {
		case strings.Contains(s, "fullchain.pem"):
			custom++
			cert = filepath.Join(sslDir, "custom", d, "fullchain.pem")
		default:
			auto++
			cert = filepath.Join(acme, d, d+".crt")
			if !conf.IsFile(cert) {
				// no Let's Encrypt one yet, caddy serves its self-signed fallback
				cert = filepath.Join(sslDir, "local", d, d+".crt")
			}
		}
		end, isSelf, ok := certEnd(cert)
		switch {
		case !ok:
			none = append(none, d)
		case isSelf:
			self = append(self, d)
		case end.Before(now()):
			expired = append(expired, d)
		case end.Sub(now()) < sslSoonDays*24*time.Hour:
			soon = append(soon, d)
		}
	}
	failed, limited := acmeErrors(domains)
	for _, s := range []*[]string{&none, &self, &soon, &expired, &failed} {
		sort.Strings(*s)
		if *s == nil {
			*s = []string{}
		}
	}
	l.Facts["domains"] = len(files)
	l.Facts["auto"] = auto
	l.Facts["custom"] = custom
	l.Facts["valid"] = len(files) - len(none) - len(self) - len(expired)
	l.Facts["no_cert"] = none
	l.Facts["self_signed"] = self
	l.Facts["expiring"] = soon
	l.Facts["expired"] = expired
	l.Facts["acme_failed_24h"] = failed
	l.Facts["rate_limited"] = limited
	switch {
	case len(expired) > 0 || len(soon) > 0 || limited:
		l.State = stWarn
	case len(none) > 0 || len(self) > 0:
		// usually domains that don't point here yet, so Let's Encrypt can't check them
		l.State = stPartial
	default:
		l.State = stOn
	}
	return l
}
