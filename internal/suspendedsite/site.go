// Package suspendedsite writes the Caddy site a suspended domain is replaced with.
package suspendedsite

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"opencli/internal/conf"
)

var (
	DomainsDir = "/etc/openpanel/caddy/domains/"
	// OriginalsDir keeps the sites as they were before the suspension
	OriginalsDir = "/etc/openpanel/caddy/suspended_domains/"

	markerRe = regexp.MustCompile(`(?m)^# suspended_by:|suspended_(domain|user)\.html`)
)

// Names are the host names the suspended page answers on, the same ones the original site had.
// *.domain only when it was there before: caddy 2.10+ gives names under another site's wildcard no certificate, so the panel, webmail and mail.domain would lose theirs.
func Names(domain, original string) string {
	has := func(host string) bool {
		return regexp.MustCompile(`(?m)^[^#\n]*(^|[\s,/])` + regexp.QuoteMeta(host) + `(:\d+)?(\s*,|\s+\{)`).MatchString(original)
	}
	switch {
	case has("*." + domain):
		return domain + ", *." + domain
	case original == "" || has("www."+domain):
		return domain + ", www." + domain
	}
	return domain
}

// Render fills in the suspended template, original is the site it replaces
func Render(tpl, domain, original string) string {
	names := Names(domain, original)
	// templates from before 27.12.2026 have the wildcard
	for _, sub := range []string{"*", "www"} {
		tpl = strings.ReplaceAll(tpl, "<DOMAIN_NAME>, "+sub+".<DOMAIN_NAME>", names)
	}
	return strings.ReplaceAll(tpl, "<DOMAIN_NAME>", domain)
}

// DropWildcards rewrites the sites of domains suspended with the old template and returns those domains
func DropWildcards() []string {
	var changed []string
	files, _ := filepath.Glob(DomainsDir + "*.conf")
	for _, f := range files {
		domain := strings.TrimSuffix(filepath.Base(f), ".conf")
		old := domain + ", *." + domain + " {\n"
		site := conf.Read(f)
		if !markerRe.MatchString(site) || !strings.Contains(site, old) {
			continue
		}
		names := Names(domain, conf.Read(OriginalsDir+domain+".conf"))
		if names+" {\n" == old {
			continue
		}
		if st, err := os.Lstat(f); err != nil || !st.Mode().IsRegular() {
			continue
		}
		if conf.WriteInPlace(f, strings.Replace(site, old, names+" {\n", 1)) == nil {
			changed = append(changed, domain)
		}
	}
	return changed
}
