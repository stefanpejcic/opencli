// Package owner looks up which account owns a domain, for the broker's and the system agent's grant checks
package owner

import (
	"strings"
	"sync"
	"time"

	"opencli/internal/db"
)

// Lookup reads the panel database, tests replace it
var Lookup = func(d string) string {
	return db.Value("SELECT u.username FROM domains d JOIN users u ON u.id = d.user_id WHERE d.domain_url = '" + db.Escape(d) + "' LIMIT 1")
}

var cache = struct {
	sync.Mutex
	m map[string]entry
}{m: map[string]entry{}}

type entry struct {
	user string
	at   time.Time
}

// TTL is how long an answer is reused, a domain moved to another account counts for its old owner that long
const TTL = 30 * time.Second

// Domain returns the account that owns d, "" for none
func Domain(d string) string {
	d = strings.ToLower(strings.TrimSuffix(d, "."))
	if d == "" || len(d) > 253 {
		return ""
	}
	cache.Lock()
	e, ok := cache.m[d]
	cache.Unlock()
	if ok && time.Since(e.at) < TTL {
		return e.user
	}
	return refresh(d)
}

// Fresh asks the database again, for an answer the cache may hold from before a domain moved
func Fresh(d string) string {
	d = strings.ToLower(strings.TrimSuffix(d, "."))
	if d == "" || len(d) > 253 {
		return ""
	}
	return refresh(d)
}

// refresh looks d up and keeps an owner, not a missing one: a domain added a moment later is found at once
func refresh(d string) string {
	u := Lookup(d)
	if u == "" {
		cache.Lock()
		delete(cache.m, d)
		cache.Unlock()
		return ""
	}
	cache.Lock()
	if len(cache.m) > 10000 {
		cache.m = map[string]entry{}
	}
	cache.m[d] = entry{u, time.Now()}
	cache.Unlock()
	return u
}

// Reset empties the cache, for tests
func Reset() {
	cache.Lock()
	cache.m = map[string]entry{}
	cache.Unlock()
}
