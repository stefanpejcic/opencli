// Package owner looks up which account owns a domain, for the broker's and the system agent's grant checks
package owner

import (
	"strings"
	"sync"
	"time"

	"opencli/internal/db"
)

// Lookup reads the panel database, tests replace it. An error is not the same as a domain nobody owns
var Lookup = func(d string) (string, error) {
	out, err := db.Cmd("SELECT u.username FROM domains d JOIN users u ON u.id = d.user_id WHERE d.domain_url = '"+db.Escape(d)+"' LIMIT 1", "-N", "-B").NoErr().Out()
	return strings.TrimSpace(out), err
}

// LookupAll reads every domain with its owner, tests replace it
var LookupAll = func() ([][]string, error) {
	out, err := db.Cmd("SELECT d.domain_url, u.username FROM domains d JOIN users u ON u.id = d.user_id", "-N", "-B").NoErr().Out()
	return db.Split(out), err
}

// All returns the owner of every domain, lower case
func All() (map[string]string, error) {
	rows, err := LookupAll()
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(rows))
	for _, r := range rows {
		if len(r) == 2 {
			m[strings.ToLower(r[0])] = r[1]
		}
	}
	return m, nil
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

// Domain returns the account that owns d, "" for none, an error when the database didn't answer
func Domain(d string) (string, error) {
	d = strings.ToLower(strings.TrimSuffix(d, "."))
	if d == "" || len(d) > 253 {
		return "", nil
	}
	cache.Lock()
	e, ok := cache.m[d]
	cache.Unlock()
	if ok && time.Since(e.at) < TTL {
		return e.user, nil
	}
	return refresh(d)
}

// Fresh asks the database again, for an answer the cache may hold from before a domain moved
func Fresh(d string) (string, error) {
	d = strings.ToLower(strings.TrimSuffix(d, "."))
	if d == "" || len(d) > 253 {
		return "", nil
	}
	return refresh(d)
}

// refresh looks d up and keeps an owner, not a missing one: a domain added a moment later is found at once
func refresh(d string) (string, error) {
	u, err := Lookup(d)
	if err != nil {
		return "", err
	}
	if u == "" {
		cache.Lock()
		delete(cache.m, d)
		cache.Unlock()
		return "", nil
	}
	cache.Lock()
	if len(cache.m) > 10000 {
		cache.m = map[string]entry{}
	}
	cache.m[d] = entry{u, time.Now()}
	cache.Unlock()
	return u, nil
}

// Reset empties the cache, for tests
func Reset() {
	cache.Lock()
	cache.m = map[string]entry{}
	cache.Unlock()
}
