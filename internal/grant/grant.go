// Package grant is the proof that an account's own user logged in: the broker signs it with a key only root reads, the
// OpenPanel container carries it and the broker and the file agents check it, so a container that was taken over can't
// act for an account nobody logged in to
package grant

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var (
	// KeyFile is the private key, root 0600; PubFile the public one the agents read
	KeyFile = "/etc/openpanel/openpanel/grant.key"
	PubFile = "/etc/openpanel/openpanel/grant.pub"
	// EnforceFile turns the checks on, the update creates it together with a panel that carries grants
	EnforceFile = "/etc/openpanel/openpanel/grant.enforce"
)

const (
	// Full is a login, Half a password that still needs its 2FA code
	Full = "full"
	Half = "half"
	// TTL is how long one grant lives, Renew gives a fresh one until MaxAge after the login
	TTL    = 12 * time.Hour
	HalfTT = 5 * time.Minute
	MaxAge = 30 * 24 * time.Hour
)

// Claims is what a grant says
type Claims struct {
	User string `json:"u"`
	// Ctx is the account's system user and home (users.server), what its file agent is named by
	Ctx  string `json:"c,omitempty"`
	ID   int    `json:"id"`
	Kind string `json:"k"`
	IAt  int64  `json:"iat"`
	Exp  int64  `json:"exp"`
	SID  string `json:"sid"`
	// By is how it was got: password, passkey, token, mcp, admin
	By string `json:"by,omitempty"`
}

var (
	ErrBad     = errors.New("grant: not valid")
	ErrExpired = errors.New("grant: expired")
	ErrRevoked = errors.New("grant: revoked")
)

var (
	mu   sync.Mutex
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
	pubT time.Time
)

// Enforced reports whether grants are checked on this server
func Enforced() bool {
	_, err := os.Stat(EnforceFile)
	return err == nil
}

// Ensure makes the key pair if it's missing, root runs it (broker start, update)
func Ensure() error {
	mu.Lock()
	defer mu.Unlock()
	// made before the agents start: Landlock only lets them read a dir that was there
	if err := os.MkdirAll(filepath.Dir(RevokedFile), 0o755); err != nil {
		return err
	}
	return ensureLocked()
}

func ensureLocked() error {
	if priv != nil {
		return nil
	}
	if b, err := os.ReadFile(KeyFile); err == nil {
		seed, err := hex.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return errors.New("grant: bad key file " + KeyFile)
		}
		priv = ed25519.NewKeyFromSeed(seed)
	} else if errors.Is(err, os.ErrNotExist) {
		_, p, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(KeyFile), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(KeyFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			return ensureLocked()
		}
		if err != nil {
			return err
		}
		_, werr := f.WriteString(hex.EncodeToString(p.Seed()) + "\n")
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			os.Remove(KeyFile)
			return werr
		}
		priv = p
	} else {
		return err
	}
	want := hex.EncodeToString(priv.Public().(ed25519.PublicKey)) + "\n"
	if b, err := os.ReadFile(PubFile); err != nil || string(b) != want {
		tmp := PubFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(want), 0o644); err != nil {
			return err
		}
		if err := os.Chmod(tmp, 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmp, PubFile); err != nil {
			return err
		}
	}
	return nil
}

// Sign makes a grant, only root can
func Sign(c Claims) (string, error) {
	mu.Lock()
	err := ensureLocked()
	k := priv
	mu.Unlock()
	if err != nil {
		return "", err
	}
	if c.SID == "" {
		b := make([]byte, 12)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		c.SID = base64.RawURLEncoding.EncodeToString(b)
	}
	p, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	return "g1." + enc.EncodeToString(p) + "." + enc.EncodeToString(ed25519.Sign(k, p)), nil
}

// publicKey reads the public key, again after a minute so a new key reaches long-running agents
func publicKey() (ed25519.PublicKey, error) {
	mu.Lock()
	defer mu.Unlock()
	if pub != nil && time.Since(pubT) < time.Minute {
		return pub, nil
	}
	b, err := os.ReadFile(PubFile)
	if err != nil {
		if pub != nil {
			return pub, nil
		}
		return nil, err
	}
	k, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(k) != ed25519.PublicKeySize {
		return nil, errors.New("grant: bad public key " + PubFile)
	}
	pub, pubT = k, time.Now()
	return pub, nil
}

// Parse checks a grant's signature, expiry and that it wasn't revoked, and returns what it says, any kind
func Parse(g string, now time.Time) (Claims, error) {
	c, err := ParseSigned(g, now)
	if err == nil && Revoked(c, now) {
		return Claims{}, ErrRevoked
	}
	return c, err
}

// ParseSigned is Parse without the revoked check, only for revoking a grant
func ParseSigned(g string, now time.Time) (Claims, error) {
	var c Claims
	if len(g) > 2048 {
		return c, ErrBad
	}
	rest, ok := strings.CutPrefix(g, "g1.")
	if !ok {
		return c, ErrBad
	}
	p64, s64, ok := strings.Cut(rest, ".")
	if !ok {
		return c, ErrBad
	}
	enc := base64.RawURLEncoding
	p, err1 := enc.DecodeString(p64)
	s, err2 := enc.DecodeString(s64)
	if err1 != nil || err2 != nil || len(s) != ed25519.SignatureSize {
		return c, ErrBad
	}
	k, err := publicKey()
	if err != nil {
		return c, err
	}
	if !ed25519.Verify(k, p, s) {
		return c, ErrBad
	}
	if err := json.Unmarshal(p, &c); err != nil || c.User == "" || (c.Kind != Full && c.Kind != Half) {
		return Claims{}, ErrBad
	}
	if now.Unix() >= c.Exp {
		return c, ErrExpired
	}
	return c, nil
}

// ParseFull is Parse for a login: a half grant (2FA still due) doesn't count
func ParseFull(g string, now time.Time) (Claims, error) {
	c, err := Parse(g, now)
	if err == nil && c.Kind != Full {
		return Claims{}, ErrBad
	}
	return c, err
}

// New returns the claims of a fresh login
func New(user string, id int, kind, by string, now time.Time) Claims {
	ttl := TTL
	if kind == Half {
		ttl = HalfTT
	}
	return Claims{User: user, ID: id, Kind: kind, IAt: now.Unix(), Exp: now.Add(ttl).Unix(), By: by}
}

// Renewed is c with a new expiry, never past MaxAge after the login; ok is false once that is reached
func Renewed(c Claims, now time.Time) (Claims, bool) {
	limit := time.Unix(c.IAt, 0).Add(MaxAge)
	if c.Kind != Full || !now.Before(limit) {
		return c, false
	}
	exp := now.Add(TTL)
	if exp.After(limit) {
		exp = limit
	}
	c.Exp = exp.Unix()
	return c, true
}

// Context is the account's system user, the username for grants made before it was carried
func (c Claims) Context() string {
	if c.Ctx != "" {
		return c.Ctx
	}
	return c.User
}

// login is one kept grant
type login struct {
	c   Claims
	raw string
}

// Set is the grants the panel has shown, every login of an account, what the broker and the agents check commands against
type Set struct {
	mu sync.Mutex
	// m is username, then SID
	m map[string]map[string]login
	// ctx maps an account's system user to its username
	ctx map[string]string
}

// Add checks g and keeps it, returns its claims
func (s *Set) Add(g string, now time.Time) (Claims, error) {
	c, err := ParseFull(g, now)
	if err != nil {
		return c, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m, s.ctx = map[string]map[string]login{}, map[string]string{}
	}
	if s.m[c.User] == nil {
		s.m[c.User] = map[string]login{}
	}
	for sid, l := range s.m[c.User] {
		if now.Unix() >= l.c.Exp {
			delete(s.m[c.User], sid)
		}
	}
	if old, ok := s.m[c.User][c.SID]; !ok || old.c.Exp < c.Exp {
		s.m[c.User][c.SID] = login{c, g}
		s.ctx[c.Context()] = c.User
	}
	return c, nil
}

// live reports whether user has a login that hasn't expired or been revoked, s.mu is held
func (s *Set) live(user string, now time.Time) bool {
	for sid, l := range s.m[user] {
		if now.Unix() >= l.c.Exp {
			delete(s.m[user], sid)
		} else if !Revoked(l.c, now) {
			return true
		}
	}
	if len(s.m[user]) == 0 {
		delete(s.m, user)
	}
	return false
}

// Save writes the live grants to path (0600), so a restart keeps them
func (s *Set) Save(path string, now time.Time) error {
	s.mu.Lock()
	var list []string
	for _, logins := range s.m {
		for _, l := range logins {
			if now.Unix() < l.c.Exp && !Revoked(l.c, now) {
				list = append(list, l.raw)
			}
		}
	}
	s.mu.Unlock()
	b, _ := json.Marshal(list)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Load adds the grants Save wrote that are still valid
func (s *Set) Load(path string, now time.Time) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var list []string
	if json.Unmarshal(b, &list) != nil {
		return
	}
	for _, g := range list {
		_, _ = s.Add(g, now)
	}
}

// Has reports whether user has a live grant
func (s *Set) Has(user string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live(user, now)
}

// HasContext is Has for an account named by its system user
func (s *Set) HasContext(ctx string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.ctx[ctx]
	return ok && s.live(u, now)
}

// Account returns the username of name, a username or an account's system user, "" when neither has a live grant
func (s *Set) Account(name string, now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live(name, now) {
		return name
	}
	if u, ok := s.ctx[name]; ok && s.live(u, now) {
		return u
	}
	return ""
}

// Users lists the accounts with a live grant
func (s *Set) Users(now time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for u := range s.m {
		if s.live(u, now) {
			out = append(out, u)
		}
	}
	return out
}
