package werkzeug

import "testing"

func TestCheck(t *testing.T) {
	for _, c := range []struct{ hash, pw string }{
		{"scrypt:32768:8:1$ntoZMstmnoK5Rh9T$dcdf075ba8ea835df38cf94c7db80ba983d84e31ac39c56fc5414c69e7b13fb5fbb6819d029c5191d17c16d6329125a3192e25191611bb0070fde66c110fd1f6", "mysecret123"},
		{"pbkdf2:sha256:50000$bP9gjtsvApwP6ht2$1a3f65e3042f59a9096f14f8ec2eb7e32bbb0de788d40167218795a4e91cb0ee", "mysecret123"},
	} {
		if !Check(c.hash, c.pw) {
			t.Errorf("%.20s: right password refused", c.hash)
		}
		if Check(c.hash, "wrong-password") {
			t.Errorf("%.20s: wrong password accepted", c.hash)
		}
	}
	for _, bad := range []string{"", "scrypt$x", "scrypt:99999999:8:1$s$00", "md5$s$00", "pbkdf2:sha256:0$s$00"} {
		if Check(bad, "x") {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestImported(t *testing.T) {
	// the SHA-crypt specification's own vectors
	for setting, want := range map[string]string{
		"$6$saltstring":                        "$6$saltstring$svn8UoSVapNtMuq1ukKS4tPQd8iKwSMHWjl/O817G3uBnIFNjnQJuesI68u4OTLiBFdcbYEdFCoEOfaS35inz1",
		"$6$rounds=10000$saltstringsaltstring": "$6$rounds=10000$saltstringsaltst$OW1/O6BYHV6BcXZu8QVeXbDWra3Oeqh0sbHbbMCVNSnCM/UrjmM0Dp8vOuZeHBy/YTBmSK6H9qs/y3RnOaw5v.",
	} {
		if got := sha512Crypt("Hello world!", setting); got != want {
			t.Errorf("%s: %s", setting, got)
		}
		if !CheckAny(want, "Hello world!") || CheckAny(want, "Hello world") {
			t.Errorf("CheckAny %s", want)
		}
	}
	cp := "8b2e7d3c56e1b2fe4a5c7ff9e0f25a0d6a1c7d8f6b0b7ce5bf0c6a8e2a2a7c11:0123456789abcdef0123456789abcdef"
	if CheckAny(cp, "x") || !Legacy(cp) || Legacy("scrypt:1:1:1$a$b") {
		t.Error("cyberpanel")
	}
}
