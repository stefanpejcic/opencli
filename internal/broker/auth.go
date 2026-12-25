package broker

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"opencli/internal/db"
	"opencli/internal/grant"
	"opencli/internal/passkey"
	"opencli/internal/rx"
	"opencli/internal/totp"
	"opencli/internal/werkzeug"
)

// frame types for grants: the panel asks with fAuth and the broker answers with fAuth
const fAuth byte = 'G'

// AuthRequest is what the panel asks for: a login (password, twofa, token, mcp), a fresh grant (renew) or that a grant
// it holds counts for commands (register) or no longer counts (revoke)
type AuthRequest struct {
	Op     string `json:"op"`
	User   string `json:"user,omitempty"`
	Secret string `json:"secret,omitempty"`
	Code   string `json:"code,omitempty"`
	Grant  string `json:"grant,omitempty"`
	// passkey: the account id from the user handle, the credential and the assertion, base64url
	UserID     int    `json:"user_id,omitempty"`
	CredID     string `json:"cred_id,omitempty"`
	ClientData string `json:"client_data,omitempty"`
	AuthData   string `json:"auth_data,omitempty"`
	Sig        string `json:"sig,omitempty"`
	// changes to an account's login and emailed resets, see creds.go
	Email      string            `json:"email,omitempty"`
	Domain     string            `json:"domain,omitempty"`
	Texts      map[string]string `json:"texts,omitempty"`
	NewToken   *MCPToken         `json:"new_token,omitempty"`
	NewPasskey *NewPasskey       `json:"new_passkey,omitempty"`
}

// AuthReply carries the grant, or why there isn't one
type AuthReply struct {
	Grant  string `json:"grant,omitempty"`
	User   string `json:"user,omitempty"`
	ID     int    `json:"id,omitempty"`
	Twofa  bool   `json:"twofa,omitempty"`
	Legacy bool   `json:"legacy,omitempty"`
	// Challenge is passkey-begin's, base64url, the login must sign it
	Challenge string `json:"challenge,omitempty"`
	// Secret is a new 2FA key, until it's confirmed
	Secret string `json:"secret,omitempty"`
	Err    string `json:"err,omitempty"`
}

// account is a users row as the broker needs it
type account struct {
	ID       int
	Username string
	Ctx      string
	Hash     string
	Twofa    bool
	OTP      string
}

// suspendedName is what user-suspend renames an account to
func suspendedName(username string) bool { return strings.HasPrefix(username, "SUSPENDED_") }

var (
	// lookupAccount and the others read the panel database, tests replace them
	lookupAccount = func(username string) (account, bool) {
		rows := db.Rows("SELECT id, username, password, COALESCE(twofa_enabled,0), COALESCE(otp_secret,''), COALESCE(server,'') FROM users WHERE username = '" + db.Escape(username) + "'")
		if len(rows) != 1 || len(rows[0]) < 6 {
			return account{}, false
		}
		r := rows[0]
		// no login of any kind while the account is suspended, a passkey or token finds it by id
		if suspendedName(r[1]) {
			return account{}, false
		}
		id, _ := strconv.Atoi(r[0])
		return account{ID: id, Username: r[1], Hash: r[2], Twofa: r[3] == "1", OTP: r[4], Ctx: r[5]}, true
	}
	lookupMCP = func(hash string) (string, int, bool) {
		rows := db.Rows("SELECT u.username, u.id FROM mcp_tokens t JOIN users u ON u.id = t.user_id WHERE t.token_hash = '" + db.Escape(hash) + "' AND (t.expires_at IS NULL OR t.expires_at > NOW())")
		if len(rows) != 1 || len(rows[0]) < 2 {
			return "", 0, false
		}
		id, _ := strconv.Atoi(rows[0][1])
		return rows[0][0], id, true
	}
	lookupPasskey = func(userID int, credID string) (string, []byte, bool) {
		rows := db.Rows("SELECT u.username, p.public_key FROM user_passkeys p JOIN users u ON u.id = p.user_id WHERE p.user_id = " + strconv.Itoa(userID) + " AND p.credential_id = '" + db.Escape(credID) + "'")
		if len(rows) != 1 || len(rows[0]) < 2 {
			return "", nil, false
		}
		k, err := base64.RawURLEncoding.DecodeString(rows[0][1])
		return rows[0][0], k, err == nil
	}
	lookupContext = func(ctx string) (account, bool) {
		rows := db.Rows("SELECT username FROM users WHERE server = '" + db.Escape(ctx) + "' AND username NOT LIKE 'SUSPENDED\\_%'")
		if len(rows) != 1 || len(rows[0]) < 1 {
			return account{}, false
		}
		return lookupAccount(rows[0][0])
	}
	homeDir        = "/home"
	loginTokenFile = func(user string) string {
		return "/etc/openpanel/openpanel/core/users/" + user + "/logintoken.txt"
	}
	now = time.Now
)

// Grants is what the panel registered, the commands that name an account are checked against it
var Grants grant.Set

// failures limits password and 2FA guesses per account, the panel has its own limits but this one holds when the panel doesn't
var failures = struct {
	sync.Mutex
	m map[string][]time.Time
}{m: map[string][]time.Time{}}

const (
	maxFailures   = 20
	failureWindow = 10 * time.Minute
	// revokeLater is how long a logged out login still counts, revokeSelf the one that changed the password
	revokeLater = 10 * time.Minute
	revokeSelf  = time.Minute
)

// tooMany and failed count per account: MySQL finds Ana for ana, so the case can't make it another one
func tooMany(user string) bool {
	user = strings.ToLower(user)
	failures.Lock()
	defer failures.Unlock()
	cut := now().Add(-failureWindow)
	keep := failures.m[user][:0]
	for _, t := range failures.m[user] {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	failures.m[user] = keep
	return len(keep) >= maxFailures
}

func failed(user string) {
	user = strings.ToLower(user)
	failures.Lock()
	defer failures.Unlock()
	failures.m[user] = append(failures.m[user], now())
}

// usedCodes keeps 2FA codes for their 90 s window so one can't log in twice
var usedCodes = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

func claimCode(user, code string) bool {
	usedCodes.Lock()
	defer usedCodes.Unlock()
	n := now()
	for k, t := range usedCodes.m {
		if n.Sub(t) > 2*time.Minute {
			delete(usedCodes.m, k)
		}
	}
	// the check trims the code too, " 123456" is the same one
	k := strings.ToLower(user) + "|" + strings.TrimSpace(code)
	if _, ok := usedCodes.m[k]; ok {
		return false
	}
	usedCodes.m[k] = n
	return true
}

// login is a grant's claims for a, kind and how
func login(a account, kind, by string, t time.Time) grant.Claims {
	c := grant.New(a.Username, a.ID, kind, by, t)
	c.Ctx = a.Ctx
	return grant.After(c)
}

func sign(c grant.Claims) AuthReply {
	g, err := grant.Sign(c)
	if err != nil {
		return AuthReply{Err: "broker could not sign"}
	}
	return AuthReply{Grant: g, User: c.User, ID: c.ID}
}

// Auth answers one request
func Auth(r AuthRequest) AuthReply {
	bad := AuthReply{Err: "invalid"}
	t := now()
	switch r.Op {
	case "password":
		if !userRe.MatchString(r.User) || r.Secret == "" || len(r.Secret) > 4096 {
			return bad
		}
		if tooMany(r.User) {
			return AuthReply{Err: "too many attempts"}
		}
		a, ok := lookupAccount(r.User)
		if !ok || !werkzeug.CheckAny(a.Hash, r.Secret) {
			failed(r.User)
			return bad
		}
		if a.Twofa {
			rep := sign(login(a, grant.Half, "password", t))
			rep.Twofa = true
			upgradeHash(a, r.Secret)
			return rep
		}
		rep := sign(login(a, grant.Full, "password", t))
		upgradeHash(a, r.Secret)
		return rep
	case "twofa":
		c, err := grant.Parse(r.Grant, t)
		if err != nil || c.Kind != grant.Half {
			return bad
		}
		if tooMany(c.User) {
			return AuthReply{Err: "too many attempts"}
		}
		a, ok := lookupAccount(c.User)
		if !ok || a.ID != c.ID || !totp.Validate(r.Code, a.OTP, t) || !claimCode(c.User, r.Code) {
			failed(c.User)
			return bad
		}
		return sign(login(a, grant.Full, c.By, t))
	case "token":
		// OpenAdmin's login-as and autologin links: the token it wrote for the account
		if !userRe.MatchString(r.User) || r.Secret == "" {
			return bad
		}
		if suspendedName(r.User) {
			return bad
		}
		b, err := os.ReadFile(loginTokenFile(r.User))
		want := strings.TrimSpace(string(b))
		if err != nil || want == "" || !hmac.Equal([]byte(want), []byte(strings.TrimSpace(r.Secret))) {
			failed(r.User)
			return bad
		}
		a, ok := lookupAccount(r.User)
		if !ok {
			return bad
		}
		// one login per token, the panel can't delete it. Two at once: only the one that removed it gets in
		if err := os.Remove(loginTokenFile(r.User)); err != nil {
			return bad
		}
		return sign(login(a, grant.Full, "token", t))
	case "mcp":
		if r.Secret == "" || len(r.Secret) > 512 {
			return bad
		}
		sum := sha256.Sum256([]byte(r.Secret))
		user, id, ok := lookupMCP(hex.EncodeToString(sum[:]))
		if !ok {
			return bad
		}
		a, ok := lookupAccount(user)
		if !ok || a.ID != id {
			return bad
		}
		c := login(a, grant.Full, "mcp", t)
		c.Exp = t.Add(time.Hour).Unix()
		return sign(c)
	case "renew":
		c, err := grant.ParseFull(r.Grant, t)
		// a token's and the auto-update's are short on purpose, a login that is ending gets no more time
		if err != nil || c.By == "mcp" || c.By == "autoupdate" || grant.Ending(c) {
			return bad
		}
		// an account that was renamed or deleted gets no new grant
		if a, ok := lookupAccount(c.User); !ok || a.ID != c.ID {
			return bad
		}
		n, ok := grant.Renewed(c, t)
		if !ok {
			return AuthReply{Err: "expired"}
		}
		return sign(n)
	case "passkey-begin":
		ch, err := newChallenge()
		if err != nil {
			return AuthReply{Err: "broker error"}
		}
		return AuthReply{Challenge: ch}
	case "passkey":
		enc := base64.RawURLEncoding
		cd, e1 := enc.DecodeString(r.ClientData)
		ad, e2 := enc.DecodeString(r.AuthData)
		sig, e3 := enc.DecodeString(r.Sig)
		if e1 != nil || e2 != nil || e3 != nil || r.UserID <= 0 || r.CredID == "" || len(cd) > 4096 || len(ad) > 4096 {
			return bad
		}
		var c struct {
			Challenge string `json:"challenge"`
		}
		_ = json.Unmarshal(cd, &c)
		ch, err := enc.DecodeString(c.Challenge)
		if err != nil || !takeChallenge(c.Challenge) {
			return bad
		}
		user, key, ok := lookupPasskey(r.UserID, r.CredID)
		if !ok || passkey.Verify(key, ad, cd, sig, ch) != nil {
			return bad
		}
		a, ok := lookupAccount(user)
		if !ok || a.ID != r.UserID {
			return bad
		}
		return sign(login(a, grant.Full, "passkey", t))
	case "autoupdate":
		// the daily WordPress auto-update: a short grant for an account that turned it on for the site itself, once a day
		if !userRe.MatchString(r.User) || !siteRe.MatchString(r.Code) || strings.Contains(r.Code, "..") {
			return bad
		}
		if !autoUpdateOn(r.User, r.Code) || !takeAutoUpdate(r.User) {
			return bad
		}
		a, ok := lookupContext(r.User)
		if !ok {
			return bad
		}
		c := login(a, grant.Full, "autoupdate", t)
		c.Exp = t.Add(2 * time.Hour).Unix()
		return sign(c)
	case "revoke":
		// whoever holds a grant may end its login. "later" lets what a logged out page started finish
		c, err := grant.ParseSigned(r.Grant, t)
		if err != nil {
			return bad
		}
		at := t
		if r.Code == "later" {
			at = t.Add(revokeLater)
		}
		if err := grant.RevokeSID(c.SID, at, t); err != nil {
			log.Printf("revoke a login of %s: %v", c.User, err)
			return AuthReply{Err: "broker could not save"}
		}
		return AuthReply{User: c.User, ID: c.ID}
	case "register":
		c, err := Grants.Add(r.Grant, t)
		if err != nil {
			return bad
		}
		return AuthReply{User: c.User, ID: c.ID}
	case "reset-request", "reset-check", "reset-use":
		return resetLogin(r, t)
	}
	return changeLogin(r, t)
}

// upgradeHash turns an imported cPanel or CyberPanel hash into ours once the password is known
func upgradeHash(a account, password string) {
	if !werkzeug.Legacy(a.Hash) {
		return
	}
	if h, err := werkzeug.Generate(password); err == nil {
		_ = exec1("UPDATE users SET password = " + q(h) + " WHERE id = " + strconv.Itoa(a.ID) + ";\n")
	}
}

func authReply(r AuthReply) []byte {
	b, _ := json.Marshal(r)
	return b
}

// challenges are passkey-begin's, each signs one login within 5 minutes
var challenges = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

func newChallenge() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	ch := base64.RawURLEncoding.EncodeToString(b)
	challenges.Lock()
	defer challenges.Unlock()
	n := now()
	for k, at := range challenges.m {
		if n.Sub(at) > 5*time.Minute {
			delete(challenges.m, k)
		}
	}
	if len(challenges.m) > 10000 {
		return "", errors.New("too many open passkey logins")
	}
	challenges.m[ch] = n
	return ch, nil
}

func takeChallenge(ch string) bool {
	challenges.Lock()
	defer challenges.Unlock()
	at, ok := challenges.m[ch]
	delete(challenges.m, ch)
	return ok && now().Sub(at) <= 5*time.Minute
}

var siteRe = rx.New(`^[A-Za-z0-9_][A-Za-z0-9_./-]{0,254}$`)

// autoUpdateOn reads the site's auto-update.json in the account's own home, through a root that can't be left
func autoUpdateOn(ctx, site string) bool {
	rt, err := os.OpenRoot(filepath.Join(homeDir, ctx))
	if err != nil {
		return false
	}
	defer rt.Close()
	f, err := rt.Open(filepath.Join("docker-data/volumes", ctx+"_html_data", "_data/backups", site, "auto-update.json"))
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	var st struct {
		Enabled bool  `json:"enabled"`
		LastRun int64 `json:"last_run"`
	}
	if json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&st) != nil {
		return false
	}
	return st.Enabled && now().Sub(time.Unix(st.LastRun, 0)) >= 20*time.Hour
}

var autoUpdates = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

func takeAutoUpdate(ctx string) bool {
	autoUpdates.Lock()
	defer autoUpdates.Unlock()
	if at, ok := autoUpdates.m[ctx]; ok && now().Sub(at) < 20*time.Hour {
		return false
	}
	autoUpdates.m[ctx] = now()
	return true
}
