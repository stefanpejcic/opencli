package totp

import (
	"encoding/base32"
	"testing"
	"time"
)

func TestRFC6238(t *testing.T) {
	// RFC 6238 appendix B, SHA1, last 6 digits
	secret := base32.StdEncoding.EncodeToString([]byte("12345678901234567890"))
	for ts, want := range map[int64]string{59: "287082", 1111111109: "081804", 1234567890: "005924", 2000000000: "279037"} {
		got, err := Code(secret, time.Unix(ts, 0))
		if err != nil || got != want {
			t.Errorf("%d: %s %v", ts, got, err)
		}
	}
	now := time.Unix(1234567890, 0)
	if !Validate("005924", secret, now) || !Validate("005924", secret, now.Add(30*time.Second)) || Validate("005924", secret, now.Add(90*time.Second)) || Validate("12345", secret, now) || Validate("005924", "", now) {
		t.Error("Validate")
	}
}
