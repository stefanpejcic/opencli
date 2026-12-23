// Package totp checks 2FA codes the way the panel's pquerna/otp does by default: SHA1, 6 digits, 30 s steps, one step of skew
package totp

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // RFC 6238's default, what authenticator apps use
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"strings"
	"time"
)

// Code is the code for secret at t
func Code(secret string, t time.Time) (string, error) {
	key, err := decode(secret)
	if err != nil {
		return "", err
	}
	return code(key, uint64(t.Unix()/30)), nil
}

func decode(secret string) ([]byte, error) {
	s := strings.ToUpper(strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""), "="))
	return base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
}

func code(key []byte, counter uint64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	m := hmac.New(sha1.New, key)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", v%1_000_000)
}

// Validate reports whether c is the code for secret now, or one step before or after
func Validate(c, secret string, now time.Time) bool {
	c = strings.TrimSpace(c)
	if len(c) != 6 || secret == "" {
		return false
	}
	key, err := decode(secret)
	if err != nil || len(key) == 0 {
		return false
	}
	step := now.Unix() / 30
	ok := false
	for _, d := range []int64{-1, 0, 1} {
		if hmac.Equal([]byte(code(key, uint64(step+d))), []byte(c)) {
			ok = true
		}
	}
	return ok
}
