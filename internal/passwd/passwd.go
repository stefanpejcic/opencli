// ##############################################################################
// Script Name: internal/passwd/passwd.go
// Description: Password strength scoring and the password_breach_check lookup in Have I Been Pwned.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 20.11.2026
// Last Modified: 21.12.2026
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package passwd

import (
	"bufio"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/sh"
)

// Score is the 0-100 six check rubric, keep in sync with the panel's validators and password-strength.js
func Score(p string) int {
	if p == "" {
		return 0
	}
	score := 0
	n := utf8.RuneCountInString(p)
	if n >= 8 {
		score++
	}
	if n >= 12 {
		score++
	}
	if strings.ContainsFunc(p, func(r rune) bool { return r >= 'a' && r <= 'z' }) {
		score++
	}
	if strings.ContainsFunc(p, func(r rune) bool { return r >= 'A' && r <= 'Z' }) {
		score++
	}
	if strings.ContainsFunc(p, func(r rune) bool { return r >= '0' && r <= '9' }) {
		score++
	}
	// glibc C.UTF-8 counts every unicode punctuation and symbol as [[:punct:]], e.g. €
	if strings.ContainsFunc(p, func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }) {
		score++
	}
	return (score*100 + 3) / 6
}

// Threshold is password_strength from openpanel.config clamped to 1..100, default 50
func Threshold() int {
	raw, _ := conf.Raw(conf.Panel, "password_strength")
	raw = conf.StripQuotes(raw)
	v, err := strconv.Atoi(raw)
	if err != nil || strings.TrimLeft(raw, "0123456789") != "" || raw == "" {
		v = 50
	}
	if v < 1 {
		v = 1
	}
	if v > 100 {
		v = 100
	}
	return v
}

// RequireStrength exits with an error when the password scores below the threshold
func RequireStrength(p string) {
	s, t := Score(p), Threshold()
	if s < t {
		fmt.Printf("ERROR: Password is too weak (strength %d/100, minimum required is %d/100).\n", s, t)
		cli.Exit(1)
	}
}

// pwnedURL is a var so tests can point it at a local server
var pwnedURL = "https://api.pwnedpasswords.com/range/"

// the old downloaded list, removed on the next check
const oldWeakDict = "/tmp/weakpass_top1m.txt"

// WeakEnabled is on unless the admin set password_breach_check=no, weakpass is the name before 2.0.39
func WeakEnabled() bool {
	v, ok := conf.Raw(conf.Panel, "password_breach_check")
	if !ok {
		v, _ = conf.Raw(conf.Panel, "weakpass")
	}
	return conf.StripQuotes(v) != "no"
}

// IsCommon is true when the check is on and the password shows up in Have I Been Pwned, only the first 5 hex of its sha1 leave the server
func IsCommon(p string) bool {
	if !WeakEnabled() {
		return false
	}
	os.Remove(oldWeakDict)
	n, err := pwnedCount(p)
	if err != nil {
		// an unreachable API lets the password through, like a missing list did before
		fmt.Fprintln(os.Stderr, "[!] Warning: Could not check the password against Have I Been Pwned:", err)
		return false
	}
	return n > 0
}

// pwnedCount is how many breaches the password was seen in, padding rows come back with a count of 0
func pwnedCount(p string) (int, error) {
	sum := sha1.Sum([]byte(p))
	h := strings.ToUpper(hex.EncodeToString(sum[:]))
	req, err := http.NewRequest("GET", pwnedURL+h[:5], nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "OpenPanel")
	req.Header.Set("Add-Padding", "true")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		suffix, count, ok := strings.Cut(strings.TrimSpace(sc.Text()), ":")
		if ok && strings.EqualFold(suffix, h[5:]) {
			return strconv.Atoi(count)
		}
	}
	return 0, sc.Err()
}

// RequireNotCommon exits with an error for a breached password
func RequireNotCommon(p string) {
	if IsCommon(p) {
		fmt.Println("ERROR: Password has appeared in a data breach (Have I Been Pwned), use a different one or disable the check with: opencli config update password_breach_check no")
		cli.Exit(1)
	}
}

// Hash makes the sha512 crypt hash with openssl, over stdin so the password isn't in the process list and may start with -
func Hash(password, salt string) string {
	args := []string{"passwd", "-6", "-salt", salt}
	// -stdin hashes line by line
	if strings.Contains(password, "\n") {
		out, _ := sh.C("openssl", append(args, password)...).Out()
		return out
	}
	out, _ := sh.C("openssl", append(args, "-stdin")...).Stdin(password + "\n").Out()
	return out
}
