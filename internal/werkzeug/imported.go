package werkzeug

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"strconv"
	"strings"
)

// CheckAny is Check plus the formats imported accounts carry until their first login: cPanel's $6$ (SHA-512 crypt) and
// CyberPanel's sha256hex:salt
func CheckAny(pwhash, password string) bool {
	switch {
	case strings.HasPrefix(pwhash, "$6$"):
		return hmac.Equal([]byte(sha512Crypt(password, pwhash)), []byte(pwhash))
	case cyberPanel(pwhash):
		h, salt, _ := strings.Cut(pwhash, ":")
		sum := sha256.Sum256([]byte(password + salt))
		return hmac.Equal([]byte(hex.EncodeToString(sum[:])), []byte(h))
	}
	return Check(pwhash, password)
}

// Legacy reports whether the hash is one CheckAny accepts besides werkzeug's, the panel rewrites those after a login
func Legacy(pwhash string) bool { return strings.HasPrefix(pwhash, "$6$") || cyberPanel(pwhash) }

func cyberPanel(pwhash string) bool {
	h, salt, ok := strings.Cut(pwhash, ":")
	return ok && len(h) == 64 && len(salt) == 32
}

const b64 = "./0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// sha512Crypt is Ulrich Drepper's SHA-crypt with SHA-512, returns the full "$6$[rounds=N$]salt$hash" for the salt in setting
func sha512Crypt(password, setting string) string {
	rest := strings.TrimPrefix(setting, "$6$")
	rounds, custom := 5000, false
	if r, ok := strings.CutPrefix(rest, "rounds="); ok {
		n, after, found := strings.Cut(r, "$")
		v, err := strconv.Atoi(n)
		if !found || err != nil {
			return ""
		}
		rounds, custom, rest = min(max(v, 1000), 999999999), true, after
	}
	salt, _, _ := strings.Cut(rest, "$")
	if len(salt) > 16 {
		salt = salt[:16]
	}
	// a hash from the database decides the cost, keep it sane
	if rounds > 5_000_000 || len(password) > 4096 {
		return ""
	}
	p, s := []byte(password), []byte(salt)

	b := sha512.New()
	b.Write(p)
	b.Write(s)
	b.Write(p)
	bsum := b.Sum(nil)

	a := sha512.New()
	a.Write(p)
	a.Write(s)
	for i := len(p); i > 0; i -= 64 {
		a.Write(bsum[:min(i, 64)])
	}
	for i := len(p); i > 0; i >>= 1 {
		if i&1 != 0 {
			a.Write(bsum)
		} else {
			a.Write(p)
		}
	}
	asum := a.Sum(nil)

	dp := sha512.New()
	for range p {
		dp.Write(p)
	}
	dpsum := dp.Sum(nil)
	pseq := make([]byte, 0, len(p))
	for i := len(p); i > 0; i -= 64 {
		pseq = append(pseq, dpsum[:min(i, 64)]...)
	}

	ds := sha512.New()
	for i := 0; i < 16+int(asum[0]); i++ {
		ds.Write(s)
	}
	dssum := ds.Sum(nil)
	sseq := make([]byte, 0, len(s))
	for i := len(s); i > 0; i -= 64 {
		sseq = append(sseq, dssum[:min(i, 64)]...)
	}

	c := asum
	for i := 0; i < rounds; i++ {
		h := sha512.New()
		if i&1 != 0 {
			h.Write(pseq)
		} else {
			h.Write(c)
		}
		if i%3 != 0 {
			h.Write(sseq)
		}
		if i%7 != 0 {
			h.Write(pseq)
		}
		if i&1 != 0 {
			h.Write(c)
		} else {
			h.Write(pseq)
		}
		c = h.Sum(nil)
	}

	var out strings.Builder
	out.WriteString("$6$")
	if custom {
		out.WriteString("rounds=" + strconv.Itoa(rounds) + "$")
	}
	out.WriteString(salt + "$")
	enc := func(b2, b1, b0 byte, n int) {
		w := uint(b2)<<16 | uint(b1)<<8 | uint(b0)
		for ; n > 0; n-- {
			out.WriteByte(b64[w&0x3f])
			w >>= 6
		}
	}
	order := [][3]int{{0, 21, 42}, {22, 43, 1}, {44, 2, 23}, {3, 24, 45}, {25, 46, 4}, {47, 5, 26}, {6, 27, 48}, {28, 49, 7}, {50, 8, 29}, {9, 30, 51}, {31, 52, 10}, {53, 11, 32}, {12, 33, 54}, {34, 55, 13}, {56, 14, 35}, {15, 36, 57}, {37, 58, 16}, {59, 17, 38}, {18, 39, 60}, {40, 61, 19}, {62, 20, 41}}
	for _, o := range order {
		enc(c[o[0]], c[o[1]], c[o[2]], 4)
	}
	enc(0, 0, c[63], 2)
	return out.String()
}
