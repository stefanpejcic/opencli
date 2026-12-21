package passkey

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

// cbor helpers for the tests' COSE keys
func cInt(v int64) []byte {
	if v >= 0 {
		return []byte{byte(v)}
	}
	return []byte{0x20 | byte(-1-v)}
}
func cBytes(b []byte) []byte { return append([]byte{0x58, byte(len(b))}, b...) }
func cNegInt2(v int64) []byte { // -257
	n := uint16(-1 - v)
	return []byte{0x39, byte(n >> 8), byte(n)}
}

func assertion(t *testing.T, challenge []byte, sign func([]byte) []byte) (authData, clientData, sig []byte) {
	authData = make([]byte, 37)
	authData[32] = 0x05
	clientData = []byte(`{"type":"webauthn.get","challenge":"` + base64.RawURLEncoding.EncodeToString(challenge) + `","origin":"https://panel.example.com:2083"}`)
	h := sha256.Sum256(clientData)
	return authData, clientData, sign(append(append([]byte{}, authData...), h[:]...))
}

func TestES256(t *testing.T) {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	x, y := make([]byte, 32), make([]byte, 32)
	k.X.FillBytes(x)
	k.Y.FillBytes(y)
	cose := append([]byte{0xa5}, cInt(1)...)
	cose = append(append(cose, cInt(2)...), cInt(3)...)
	cose = append(append(cose, cInt(-7)...), cInt(-1)...)
	cose = append(append(cose, cInt(1)...), cInt(-2)...)
	cose = append(append(cose, cBytes(x)...), cInt(-3)...)
	cose = append(cose, cBytes(y)...)
	ch := []byte("challenge-0123456789abcdef012345")
	ad, cd, sig := assertion(t, ch, func(m []byte) []byte {
		d := sha256.Sum256(m)
		s, _ := ecdsa.SignASN1(rand.Reader, k, d[:])
		return s
	})
	if err := Verify(cose, ad, cd, sig, ch); err != nil {
		t.Fatal(err)
	}
	if Verify(cose, ad, cd, sig, []byte("another challenge")) == nil {
		t.Error("another challenge accepted")
	}
	ad[33] ^= 1
	if Verify(cose, ad, cd, sig, ch) == nil {
		t.Error("changed authData accepted")
	}
	_ = cNegInt2
}

func TestEdDSA(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	cose := append([]byte{0xa4}, cInt(1)...)
	cose = append(append(cose, cInt(1)...), cInt(3)...)
	cose = append(append(cose, cInt(-8)...), cInt(-1)...)
	cose = append(append(cose, cInt(6)...), cInt(-2)...)
	cose = append(cose, cBytes(pub)...)
	ch := []byte("c2")
	ad, cd, sig := assertion(t, ch, func(m []byte) []byte { return ed25519.Sign(priv, m) })
	if err := Verify(cose, ad, cd, sig, ch); err != nil {
		t.Fatal(err)
	}
	ad[32] = 0 // user not present
	if Verify(cose, ad, cd, sig, ch) == nil {
		t.Error("no user presence accepted")
	}
}

func TestBadKeys(t *testing.T) {
	for _, b := range [][]byte{nil, {0xa1}, {0xbf}, {0xa1, 0x01, 0x58, 0xff}, append([]byte{0xa1, 0x01, 0x02}, 0x00)} {
		if _, err := parseCOSE(b); err == nil {
			t.Errorf("%x parsed", b)
		}
	}
}
