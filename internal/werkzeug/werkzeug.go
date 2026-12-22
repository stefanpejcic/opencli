// Package werkzeug checks the panel's password hashes ("scrypt:N:r:p$salt$hex" or "pbkdf2:hash:iter$salt$hex", werkzeug's
// format), the broker checks logins with it
package werkzeug

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // only to verify old hashes
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"hash"
	"strconv"
	"strings"
)

// Check reports whether password matches the stored hash
func Check(pwhash, password string) bool {
	parts := strings.SplitN(pwhash, "$", 3)
	if len(parts) != 3 || len(password) > 4096 {
		return false
	}
	got, ok := derive(parts[0], parts[1], password)
	return ok && hmac.Equal([]byte(got), []byte(strings.ToLower(parts[2])))
}

// Generate hashes a password the way the panel does, scrypt with werkzeug's own cost
func Generate(password string) (string, error) {
	const chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	const method = "scrypt:32768:8:1"
	d, ok := derive(method, string(b), password)
	if !ok {
		return "", errors.New("could not hash the password")
	}
	return method + "$" + string(b) + "$" + d, nil
}

func derive(method, salt, password string) (string, bool) {
	args := strings.Split(method, ":")
	switch args[0] {
	case "scrypt":
		n, r, p := 1<<15, 8, 1
		if len(args) == 4 {
			var e1, e2, e3 error
			n, e1 = strconv.Atoi(args[1])
			r, e2 = strconv.Atoi(args[2])
			p, e3 = strconv.Atoi(args[3])
			if e1 != nil || e2 != nil || e3 != nil {
				return "", false
			}
		} else if len(args) != 1 {
			return "", false
		}
		// a hash from the database decides the cost, keep it to what werkzeug makes
		if n > 1<<20 || r > 32 || p > 16 || n < 2 || r < 1 || p < 1 {
			return "", false
		}
		k, err := scryptKey([]byte(password), []byte(salt), n, r, p, 64)
		if err != nil {
			return "", false
		}
		return hex.EncodeToString(k), true
	case "pbkdf2":
		name, iter := "sha256", 1_000_000
		switch len(args) {
		case 1:
		case 2:
			name = args[1]
		case 3:
			name = args[1]
			var err error
			if iter, err = strconv.Atoi(args[2]); err != nil {
				return "", false
			}
		default:
			return "", false
		}
		if iter < 1 || iter > 10_000_000 {
			return "", false
		}
		var h func() hash.Hash
		var size int
		switch name {
		case "sha1":
			h, size = sha1.New, sha1.Size
		case "sha256":
			h, size = sha256.New, sha256.Size
		case "sha384":
			h, size = sha512.New384, sha512.Size384
		case "sha512":
			h, size = sha512.New, sha512.Size
		default:
			return "", false
		}
		k, err := pbkdf2.Key(h, password, []byte(salt), iter, size)
		if err != nil {
			return "", false
		}
		return hex.EncodeToString(k), true
	}
	return "", false
}
