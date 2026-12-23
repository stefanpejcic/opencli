// ##############################################################################
// Script Name: internal/broker/creds.go
// Description: Changes to an account's own login (password, email, 2FA, passkeys, tokens) and emailed password resets.
// Usage: broker.Auth(AuthRequest{Op: "set-password", ...})
// Author: Stefan Pejcic
// Created: 22.12.2026
// Last Modified: 22.12.2026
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

package broker

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"log"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/grant"
	"opencli/internal/owner"
	"opencli/internal/sh"
	"opencli/internal/totp"
	"opencli/internal/werkzeug"
)

// MCPToken is a new API/MCP token, the panel keeps only its hash
type MCPToken struct {
	Name     string `json:"name"`
	Prefix   string `json:"prefix"`
	Hash     string `json:"hash"`
	Mode     string `json:"mode"`
	Features string `json:"features"`
	Days     int    `json:"days"`
}

// NewPasskey is a passkey the panel checked the registration of
type NewPasskey struct {
	Name           string `json:"name"`
	CredID         string `json:"cred_id"`
	PublicKey      string `json:"public_key"`
	SignCount      uint32 `json:"sign_count"`
	BackupEligible bool   `json:"backup_eligible"`
}

// exec1 writes to the panel database, over stdin so hashes and 2FA keys don't show up in ps; tests replace it
var exec1 = func(sql string) error {
	return sh.C("mariadb", "--defaults-extra-file="+db.ConfigFile, "-D", db.Database).Stdin(sql).Quiet().Run()
}

var (
	hexRe     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	b64Re     = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	prefixRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,20}$`)
	featureRe = regexp.MustCompile(`^[A-Za-z0-9_, -]*$`)
)

func q(s string) string { return "'" + db.Escape(s) + "'" }

// caller is the account behind a login's grant. Not a token's or the auto-update's: those can't change how the account logs in
func caller(g string, t time.Time) (account, bool) {
	c, err := grant.ParseFull(g, t)
	if err != nil || c.By == "mcp" || c.By == "autoupdate" {
		return account{}, false
	}
	a, ok := lookupAccount(c.User)
	return a, ok && a.ID == c.ID && a.ID > 0
}

// setPassword saves a new password and drops the account's tokens, they aren't tied to it like API logins are
func setPassword(id int, password string, passkeysToo bool) bool {
	h, err := werkzeug.Generate(password)
	if err != nil {
		return false
	}
	sid := strconv.Itoa(id)
	sql := "UPDATE users SET password = " + q(h) + " WHERE id = " + sid + ";\n"
	if exec1(sql) != nil {
		return false
	}
	// these tables are missing on databases older than the features
	_ = exec1("DELETE FROM mcp_tokens WHERE user_id = " + sid + ";\n")
	if passkeysToo {
		_ = exec1("DELETE FROM user_passkeys WHERE user_id = " + sid + ";\n")
	}
	return true
}

// revokeUser ends an account's logins, the password is already changed so a failure is only logged
func revokeUser(user, keep string, t time.Time) {
	if err := grant.RevokeUser(user, keep, t.Add(revokeSelf), t); err != nil {
		log.Printf("revoke the logins of %s: %v", user, err)
	}
}

// ownsNow asks the database and not the cache, a domain can move between accounts
func ownsNow(user, domain string) bool {
	u, err := owner.Fresh(domain)
	return err == nil && u == user
}

func goodPassword(p string) bool { return p != "" && len(p) <= 4096 && !strings.ContainsRune(p, 0) }

func goodName(n string) bool {
	return n != "" && len(n) <= 100 && !strings.ContainsAny(n, "\x00\r\n")
}

var loginOps = map[string]bool{"set-password": true, "set-email": true, "2fa-setup": true, "2fa-pending": true, "2fa-confirm": true,
	"2fa-off": true, "passkey-add": true, "mcp-add": true, "php-version": true}

// changeLogin answers the requests that change how an account logs in
func changeLogin(r AuthRequest, t time.Time) AuthReply {
	bad, broken := AuthReply{Err: "invalid"}, AuthReply{Err: "broker could not save"}
	if !loginOps[r.Op] {
		return AuthReply{Err: "unknown op"}
	}
	a, ok := caller(r.Grant, t)
	if !ok {
		return bad
	}
	id := strconv.Itoa(a.ID)
	done := AuthReply{User: a.Username, ID: a.ID}
	switch r.Op {
	case "set-password":
		if !goodPassword(r.Secret) {
			return bad
		}
		if !setPassword(a.ID, r.Secret, false) {
			return broken
		}
		// every login made with the old password ends, the caller's own once the panel has logged and mailed the change
		own := ""
		if c, err := grant.ParseFull(r.Grant, t); err == nil {
			own = c.SID
		}
		revokeUser(a.Username, own, t)
	case "set-email":
		if m, err := mail.ParseAddress(r.Email); err != nil || m.Address != r.Email || len(r.Email) > 255 || !clean(r.Email) {
			return bad
		}
		if exec1("UPDATE users SET email = "+q(r.Email)+" WHERE id = "+id+";\n") != nil {
			return broken
		}
	case "2fa-setup":
		b := make([]byte, 20)
		if _, err := rand.Read(b); err != nil {
			return broken
		}
		done.Secret = base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
		if exec1("UPDATE users SET twofa_enabled = 0, otp_secret = "+q(done.Secret)+" WHERE id = "+id+";\n") != nil {
			return broken
		}
	case "2fa-pending":
		// the key is shown only until it's confirmed
		if !a.Twofa {
			done.Secret = a.OTP
		}
	case "2fa-confirm":
		if tooMany(a.Username) {
			return AuthReply{Err: "too many attempts"}
		}
		if a.OTP == "" || !totp.Validate(r.Code, a.OTP, t) {
			failed(a.Username)
			return bad
		}
		if exec1("UPDATE users SET twofa_enabled = 1 WHERE id = "+id+";\n") != nil {
			return broken
		}
	case "2fa-off":
		if exec1("UPDATE users SET twofa_enabled = 0, otp_secret = NULL WHERE id = "+id+";\n") != nil {
			return broken
		}
	case "passkey-add":
		p := r.NewPasskey
		if p == nil || !goodName(p.Name) || !b64Re.MatchString(p.CredID) || len(p.CredID) > 255 || !b64Re.MatchString(p.PublicKey) || len(p.PublicKey) > 4096 {
			return bad
		}
		be := "0"
		if p.BackupEligible {
			be = "1"
		}
		if exec1("INSERT INTO user_passkeys (user_id, credential_id, public_key, sign_count, name, backup_eligible) VALUES ("+
			strings.Join([]string{id, q(p.CredID), q(p.PublicKey), strconv.FormatUint(uint64(p.SignCount), 10), q(p.Name), be}, ", ")+");\n") != nil {
			return broken
		}
	case "mcp-add":
		m := r.NewToken
		if m == nil || !goodName(m.Name) || !prefixRe.MatchString(m.Prefix) || !hexRe.MatchString(m.Hash) || !featureRe.MatchString(m.Features) || len(m.Features) > 8192 ||
			(m.Mode != "readonly" && m.Mode != "modify" && m.Mode != "full") || m.Days < 0 || m.Days > 36500 {
			return bad
		}
		exp := "NULL"
		if m.Days > 0 {
			exp = "DATE_ADD(NOW(), INTERVAL " + strconv.Itoa(m.Days) + " DAY)"
		}
		ro := "0"
		if m.Mode == "readonly" {
			ro = "1"
		}
		if exec1("INSERT INTO mcp_tokens (user_id, name, token_prefix, token_hash, read_only, expires_at, mode, allowed_features) VALUES ("+
			strings.Join([]string{id, q(m.Name), q(m.Prefix), q(m.Hash), ro, exp, q(m.Mode), q(m.Features)}, ", ")+");\n") != nil {
			return broken
		}
	case "php-version":
		if !domain(r.Domain) || !phpRe.MatchString(r.Code) || !ownsNow(a.Username, r.Domain) {
			return bad
		}
		if exec1("UPDATE domains SET php_version = "+q(r.Code)+" WHERE domain_url = "+q(r.Domain)+" AND user_id = "+id+";\n") != nil {
			return broken
		}
	default:
		return AuthReply{Err: "unknown op"}
	}
	return done
}

const (
	resetTTL      = 15 * time.Minute
	resetCooldown = 5 * time.Minute
)

type pendingReset struct {
	id   int
	user string
	at   time.Time
}

// resets are the emailed links still open, by the token's hash. The panel sees a token only when its link is opened
var resets = struct {
	sync.Mutex
	m    map[string]pendingReset
	sent map[int]time.Time
}{m: map[string]pendingReset{}, sent: map[int]time.Time{}}

func tokenHash(tok string) string {
	s := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(s[:])
}

// findReset returns the reset behind tok, Err says expired or invalid
func findReset(tok string, t time.Time, take bool) (pendingReset, string) {
	resets.Lock()
	defer resets.Unlock()
	h := tokenHash(tok)
	p, ok := resets.m[h]
	if !ok {
		return p, "invalid"
	}
	if t.Sub(p.at) > resetTTL {
		return p, "expired"
	}
	if take {
		delete(resets.m, h)
	}
	return p, ""
}

var resetsOn = func() bool {
	v := conf.Get(conf.Panel, "password_reset")
	return v == "" || strings.EqualFold(v, "yes")
}

var lookupEmail = func(email string) (account, string, bool) {
	rows := db.Rows("SELECT username, email FROM users WHERE email = " + q(email) + " LIMIT 1")
	if len(rows) != 1 || len(rows[0]) < 2 {
		return account{}, "", false
	}
	a, ok := lookupAccount(rows[0][0])
	return a, rows[0][1], ok
}

// resetLogin answers an emailed password reset: request, check and use, nobody is logged in so there is no grant
func resetLogin(r AuthRequest, t time.Time) AuthReply {
	bad := AuthReply{Err: "invalid"}
	if !resetsOn() {
		return bad
	}
	switch r.Op {
	case "reset-request":
		if m, err := mail.ParseAddress(r.Email); err != nil || m.Address != r.Email || !clean(r.Email) {
			return bad
		}
		a, to, ok := lookupEmail(r.Email)
		if !ok {
			return AuthReply{Err: "unknown"}
		}
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return AuthReply{Err: "broker error"}
		}
		tok := base64.RawURLEncoding.EncodeToString(b)
		resets.Lock()
		for k, p := range resets.m {
			// kept past its end for a while, so the page can say expired and not invalid
			if t.Sub(p.at) > 4*resetTTL {
				delete(resets.m, k)
			}
		}
		if last, ok := resets.sent[a.ID]; ok && t.Sub(last) < resetCooldown {
			resets.Unlock()
			return AuthReply{User: a.Username, ID: a.ID, Err: "cooldown"}
		}
		resets.sent[a.ID] = t
		resets.m[tokenHash(tok)] = pendingReset{a.ID, a.Username, t}
		resets.Unlock()
		// in the background: the wait for the mail server would tell an address with an account from one without
		go sendReset(to, tok, texts(r.Texts))
		return AuthReply{User: a.Username, ID: a.ID}
	case "reset-check":
		p, why := findReset(r.Secret, t, false)
		return AuthReply{User: p.user, ID: p.id, Err: why}
	case "reset-use":
		if !goodPassword(r.Code) {
			return bad
		}
		p, why := findReset(r.Secret, t, true)
		if why != "" {
			return AuthReply{Err: why}
		}
		// renamed or deleted since
		if a, ok := lookupAccount(p.user); !ok || a.ID != p.id {
			return bad
		}
		if !setPassword(p.id, r.Code, true) {
			return AuthReply{Err: "broker could not save"}
		}
		revokeUser(p.user, "", t)
		return AuthReply{User: p.user, ID: p.id}
	}
	return AuthReply{Err: "unknown op"}
}
