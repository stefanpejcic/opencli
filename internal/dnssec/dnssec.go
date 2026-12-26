// Package dnssec signs zones that have DNSSEC enabled again, after an edit and before their signatures expire.
package dnssec

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"opencli/internal/conf"
	"opencli/internal/dnszone"
	"opencli/internal/rx"
	"opencli/internal/sh"
)

// signatures last 30 days
const maxAge = 7 * 24 * time.Hour

var (
	named = "/etc/bind/named.conf.local"
	dir   = "/etc/bind/zones/"
	run   = func(script string) (string, error) {
		return sh.C("podman", "exec", "openpanel_dns", "bash", "-c", script).Timeout(2 * time.Minute).Combined()
	}
	signedRe = rx.New(`"/etc/bind/zones/([A-Za-z0-9._-]+)\.zone\.signed"`)
)

// Zones are the ones the DNS server loads from a signed file
func Zones() []string {
	var out []string
	for _, m := range signedRe.FindAllStringSubmatch(conf.Read(named), -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

func Enabled(zone string) bool { return slices.Contains(Zones(), zone) }

// Sign writes the .signed file, the old one stays when it fails
func Sign(zone string) error {
	salt := make([]byte, 8)
	rand.Read(salt)
	out, err := run("cd " + dir + " && dnssec-signzone -A -3 " + hex.EncodeToString(salt) + " -N INCREMENT -P -o " + zone + " -t " + dir + zone + ".zone")
	if err != nil {
		lines := strings.Split(strings.TrimSpace(out), "\n")
		return errors.New(strings.TrimSpace(lines[len(lines)-1]))
	}
	return nil
}

// Refresh signs a zone that was edited or whose signatures are getting old, and tells if it did. The caller reloads it
func Refresh(zone string) (bool, error) {
	path := dir + zone + ".zone"
	defer conf.Lock(path + ".signed")()
	src, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	signed, err := os.Stat(path + ".signed")
	edited := err != nil || !signed.ModTime().After(src.ModTime())
	if !edited && time.Since(signed.ModTime()) < maxAge {
		return false, nil
	}
	if !edited {
		// secondary servers only take the new signatures with a higher serial
		b, err := os.ReadFile(path)
		if err != nil {
			return false, err
		}
		if err := conf.WriteInPlace(path, dnszone.BumpSerial(string(b), time.Now().UTC())); err != nil {
			return false, err
		}
	}
	return true, Sign(zone)
}
