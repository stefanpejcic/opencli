package grant

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// RevokedFile lists the logins that ended before their grant did, only root writes it, the agents read it
var RevokedFile = "/etc/openpanel/openpanel/grant.revoked/list.json"

// keepRevoked is how long an entry stays, a grant it stops has expired by then
const keepRevoked = TTL + time.Hour

// revokedList is keyed by sha256, it says nothing about who the logins belong to
type revokedList struct {
	// SID is when a login ends
	SID map[string]int64 `json:"sid"`
	// User ends every login an account made up to a time
	User map[string]revokedUser `json:"user"`
}

type revokedUser struct {
	Before int64 `json:"before"`
	// Keep is the one login it leaves out
	Keep string `json:"keep,omitempty"`
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func userHash(u string) string { return hash("user:" + strings.ToLower(u)) }

var revoked = struct {
	sync.Mutex
	path string
	fi   os.FileInfo
	l    *revokedList
}{}

func readRevoked(path string) (*revokedList, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	l := &revokedList{}
	if err := json.Unmarshal(b, l); err != nil {
		return nil, err
	}
	return l, nil
}

// current is the list, read again once the file changed. nil without an error is no file yet: nothing was revoked
func current() (*revokedList, error) {
	revoked.Lock()
	defer revoked.Unlock()
	if revoked.path != RevokedFile {
		revoked.path, revoked.fi, revoked.l = RevokedFile, nil, nil
	}
	fi, err := os.Stat(RevokedFile)
	if errors.Is(err, os.ErrNotExist) {
		revoked.fi, revoked.l = nil, nil
		return nil, nil
	}
	if err == nil && revoked.l != nil && os.SameFile(fi, revoked.fi) && fi.ModTime().Equal(revoked.fi.ModTime()) && fi.Size() == revoked.fi.Size() {
		return revoked.l, nil
	}
	if err == nil {
		var l *revokedList
		if l, err = readRevoked(RevokedFile); err == nil {
			revoked.fi, revoked.l = fi, l
			return l, nil
		}
	}
	if revoked.l != nil {
		return revoked.l, nil
	}
	return nil, err
}

// Revoked reports whether c's login was ended, true as well when the list can't be read
func Revoked(c Claims, now time.Time) bool {
	l, err := current()
	if err != nil {
		return true
	}
	if l == nil {
		return false
	}
	if at, ok := l.SID[hash(c.SID)]; ok && now.Unix() >= at {
		return true
	}
	u, ok := l.User[userHash(c.User)]
	return ok && c.IAt <= u.Before && u.Keep != hash(c.SID)
}

// Ending reports whether c's login has an end set, now or later: it gets no new grant
func Ending(c Claims) bool {
	l, err := current()
	if err != nil {
		return true
	}
	if l == nil {
		return false
	}
	_, ok := l.SID[hash(c.SID)]
	return ok
}

// After moves a new login past the second its account's logins were revoked in, it would count as one of them
func After(c Claims) Claims {
	if l, err := current(); err == nil && l != nil {
		if u, ok := l.User[userHash(c.User)]; ok && c.IAt <= u.Before {
			c.IAt = u.Before + 1
		}
	}
	return c
}

// RevokeSID ends one login at a time, an earlier end stays
func RevokeSID(sid string, at, now time.Time) error {
	return change(now, func(l *revokedList) { l.endSID(sid, at) })
}

// RevokeUser ends every login of user made until now. keep is one that ends at keepUntil instead, "" for none
func RevokeUser(user, keep string, keepUntil, now time.Time) error {
	return change(now, func(l *revokedList) {
		u := revokedUser{Before: max(now.Unix(), l.User[userHash(user)].Before)}
		if keep != "" {
			u.Keep = hash(keep)
			l.endSID(keep, keepUntil)
		}
		l.User[userHash(user)] = u
	})
}

// RevokeLogins is RevokeUser for a command that changed the account, which stays changed when this fails
func RevokeLogins(user string) {
	if err := RevokeUser(user, "", time.Time{}, time.Now()); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: the logins of '%s' could not be ended: %v\n", user, err)
	}
}

func (l *revokedList) endSID(sid string, at time.Time) {
	if old, ok := l.SID[hash(sid)]; !ok || at.Unix() < old {
		l.SID[hash(sid)] = at.Unix()
	}
}

// change rewrites the list under a lock, the broker and opencli both do it
func change(now time.Time, fn func(*revokedList)) error {
	dir := filepath.Dir(RevokedFile)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	l, err := readRevoked(RevokedFile)
	if errors.Is(err, os.ErrNotExist) {
		l = &revokedList{}
	} else if err != nil {
		return err
	}
	if l.SID == nil {
		l.SID = map[string]int64{}
	}
	if l.User == nil {
		l.User = map[string]revokedUser{}
	}
	cut := now.Add(-keepRevoked).Unix()
	for k, at := range l.SID {
		if at < cut {
			delete(l.SID, k)
		}
	}
	for k, u := range l.User {
		if u.Before < cut {
			delete(l.User, k)
		}
	}
	fn(l)
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	tmp := RevokedFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	// whatever the umask is, the agents have to read it
	if err := os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, RevokedFile)
}
