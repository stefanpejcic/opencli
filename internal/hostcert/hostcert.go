// Package hostcert finds the certificate Caddy serves for a hostname, so every
// command that needs the panel hostname's cert (mailserver, login links, emails)
// looks in the same places in the same order.
package hostcert

import (
	"os"
	"path/filepath"
)

// Dir is where Caddy keeps certificates, a var so tests can point it elsewhere
var Dir = "/etc/openpanel/caddy/ssl"

// Cert is a cert/key pair on disk
type Cert struct {
	CertFile string
	KeyFile  string
	Kind     string // "custom" or "letsencrypt"
}

// Candidates lists the cert/key pairs for host in lookup order: a custom cert
// (opencli domains-ssl custom and OpenAdmin write fullchain.pem/key.pem, older
// guides used <host>.crt/<host>.key) wins over the one Let's Encrypt issued
func Candidates(host string) []Cert {
	custom := filepath.Join(Dir, "custom", host)
	return []Cert{
		{filepath.Join(custom, "fullchain.pem"), filepath.Join(custom, "key.pem"), "custom"},
		{filepath.Join(custom, host+".crt"), filepath.Join(custom, host+".key"), "custom"},
		LetsEncrypt(host),
	}
}

// LetsEncrypt is where Caddy stores the cert it issues for host, whether or not it exists yet
func LetsEncrypt(host string) Cert {
	le := filepath.Join(Dir, "acme-v02.api.letsencrypt.org-directory", host)
	return Cert{filepath.Join(le, host+".crt"), filepath.Join(le, host+".key"), "letsencrypt"}
}

// Find returns the first pair for host where both files exist
func Find(host string) (Cert, bool) {
	if host == "" {
		return Cert{}, false
	}
	for _, c := range Candidates(host) {
		if isFile(c.CertFile) && isFile(c.KeyFile) {
			return c, true
		}
	}
	return Cert{}, false
}

// Has reports whether host has a cert/key pair
func Has(host string) bool {
	_, ok := Find(host)
	return ok
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}
