// Package passkey checks a WebAuthn login (an assertion) against a stored COSE public key, the broker issues a grant for a
// passkey login only when the authenticator's signature checks out
package passkey

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
)

var errBad = errors.New("passkey: assertion does not verify")

// Verify checks that sig is the key's signature of authData and the hash of clientData, that clientData is a login for
// challenge, and that the user was present
func Verify(coseKey, authData, clientData, sig, challenge []byte) error {
	var cd struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
	}
	if json.Unmarshal(clientData, &cd) != nil || cd.Type != "webauthn.get" {
		return errBad
	}
	got, err := base64.RawURLEncoding.DecodeString(cd.Challenge)
	if err != nil || len(challenge) == 0 || string(got) != string(challenge) {
		return errBad
	}
	// rpIdHash (32), flags, counter (4); flags bit 0 is user present
	if len(authData) < 37 || authData[32]&0x01 == 0 {
		return errBad
	}
	h := sha256.Sum256(clientData)
	msg := append(append([]byte{}, authData...), h[:]...)
	k, err := parseCOSE(coseKey)
	if err != nil {
		return err
	}
	switch pk := k.(type) {
	case *ecdsa.PublicKey:
		d := sha256.Sum256(msg)
		if ecdsa.VerifyASN1(pk, d[:], sig) {
			return nil
		}
	case ed25519.PublicKey:
		if ed25519.Verify(pk, msg, sig) {
			return nil
		}
	case *rsa.PublicKey:
		d := sha256.Sum256(msg)
		if rsa.VerifyPKCS1v15(pk, crypto.SHA256, d[:], sig) == nil {
			return nil
		}
	}
	return errBad
}

// parseCOSE reads an EC2 P-256 (ES256), OKP Ed25519 (EdDSA) or RSA (RS256) COSE key
func parseCOSE(b []byte) (any, error) {
	d := &dec{b: b}
	m, err := d.intMap()
	if err != nil || d.i != len(d.b) {
		return nil, errors.New("passkey: bad public key")
	}
	kty, _ := m[1].(int64)
	alg, _ := m[3].(int64)
	switch {
	case kty == 2 && alg == -7:
		crv, _ := m[-1].(int64)
		x, _ := m[-2].([]byte)
		y, _ := m[-3].([]byte)
		if crv != 1 || len(x) != 32 || len(y) != 32 {
			return nil, errors.New("passkey: bad EC2 key")
		}
		pk := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
		if !pk.Curve.IsOnCurve(pk.X, pk.Y) { //nolint:staticcheck // the point check is what's wanted here
			return nil, errors.New("passkey: EC2 point not on the curve")
		}
		return pk, nil
	case kty == 1 && alg == -8:
		crv, _ := m[-1].(int64)
		x, _ := m[-2].([]byte)
		if crv != 6 || len(x) != ed25519.PublicKeySize {
			return nil, errors.New("passkey: bad OKP key")
		}
		return ed25519.PublicKey(x), nil
	case kty == 3 && alg == -257:
		n, _ := m[-1].([]byte)
		e, _ := m[-2].([]byte)
		if len(n) < 256 || len(e) == 0 || len(e) > 4 {
			return nil, errors.New("passkey: bad RSA key")
		}
		ev := 0
		for _, c := range e {
			ev = ev<<8 | int(c)
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: ev}, nil
	}
	return nil, errors.New("passkey: key type not supported")
}

// dec is the bit of CBOR a COSE key needs: a map with int keys and int or byte string values
type dec struct {
	b []byte
	i int
}

func (d *dec) head() (major byte, arg uint64, err error) {
	if d.i >= len(d.b) {
		return 0, 0, errBad
	}
	c := d.b[d.i]
	d.i++
	major, info := c>>5, c&0x1f
	switch {
	case info < 24:
		return major, uint64(info), nil
	case info <= 27:
		n := 1 << (info - 24)
		if d.i+n > len(d.b) {
			return 0, 0, errBad
		}
		for _, x := range d.b[d.i : d.i+n] {
			arg = arg<<8 | uint64(x)
		}
		d.i += n
		return major, arg, nil
	}
	return 0, 0, errBad
}

func (d *dec) value() (any, error) {
	major, arg, err := d.head()
	if err != nil {
		return nil, err
	}
	switch major {
	case 0:
		if arg > 1<<62 {
			return nil, errBad
		}
		return int64(arg), nil
	case 1:
		if arg > 1<<62 {
			return nil, errBad
		}
		return -1 - int64(arg), nil
	case 2, 3:
		if arg > uint64(len(d.b)-d.i) {
			return nil, errBad
		}
		v := d.b[d.i : d.i+int(arg)]
		d.i += int(arg)
		if major == 3 {
			return string(v), nil
		}
		return v, nil
	}
	return nil, errBad
}

func (d *dec) intMap() (map[int64]any, error) {
	major, n, err := d.head()
	if err != nil || major != 5 || n > 32 {
		return nil, errBad
	}
	m := map[int64]any{}
	for range n {
		k, err := d.value()
		if err != nil {
			return nil, err
		}
		ki, ok := k.(int64)
		if !ok {
			return nil, errBad
		}
		v, err := d.value()
		if err != nil {
			return nil, err
		}
		m[ki] = v
	}
	return m, nil
}
