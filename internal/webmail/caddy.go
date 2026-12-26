package webmail

import (
	"net"
	"strings"
)

const (
	caddyStart = "# START WEBMAIL DOMAIN #"
	caddyEnd   = "# END WEBMAIL DOMAIN #"
)

// caddy 2.10+ gives a name covered by another site's wildcard no certificate of its own, and a suspended domain is served as *.domain
const caddyTLS = "    tls {\n        on_demand\n    }\n"

// CaddyBlock is the webmail site for the Caddyfile, markers included
func CaddyBlock(domain string) string {
	tls := caddyTLS
	if net.ParseIP(domain) != nil {
		tls = ""
	}
	return caddyStart + "\n" + domain + " {\n" + tls + "    reverse_proxy localhost:8080\n}\n" + caddyEnd + "\n"
}

// AddCaddyTLS adds on_demand to a webmail site written before CaddyBlock had it, domain is "" when there's nothing to change
func AddCaddyTLS(cf string) (out, domain string) {
	lines := strings.SplitAfter(cf, "\n")
	in, site := false, -1
	for i, l := range lines {
		t := strings.TrimSpace(l)
		switch {
		case t == caddyStart:
			in = true
		case t == caddyEnd:
			if site == -1 {
				return cf, ""
			}
			return strings.Join(lines[:site+1], "") + caddyTLS + strings.Join(lines[site+1:], ""), domain
		case !in || t == "" || strings.HasPrefix(t, "#"):
		case t == "tls" || strings.HasPrefix(t, "tls "):
			return cf, ""
		case site == -1:
			f := strings.Fields(t)
			// still the placeholder, there's no webmail domain yet
			if f[0] == "webmail.example.net" {
				return cf, ""
			}
			// anything but a plain "host {" was edited by hand
			if len(f) != 2 || f[1] != "{" || strings.ContainsAny(f[0], ":/,*") || net.ParseIP(f[0]) != nil {
				return cf, ""
			}
			site, domain = i, f[0]
		}
	}
	return cf, ""
}
