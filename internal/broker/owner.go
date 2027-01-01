package broker

import (
	"errors"
	"reflect"
	"strings"

	"opencli/internal/grant"
	"opencli/internal/owner"
)

// ref is an argument that names something an account owns
type ref struct {
	kind string // user, domain, email, ftpuser
	val  string
}

func fnPtr(k kind) uintptr { return reflect.ValueOf(k).Pointer() }

// ownedKinds are the argument kinds that name an account's things, the rest (paths, quotas, words) don't
var ownedKinds = map[uintptr]string{}

func init() {
	ownedKinds[fnPtr(username)] = "user"
	ownedKinds[fnPtr(domain)] = "domain"
	ownedKinds[fnPtr(newDomain)] = "domain"
	ownedKinds[fnPtr(site)] = "domain"
	ownedKinds[fnPtr(email)] = "email"
	ownedKinds[fnPtr(ftpUser)] = "ftpuser"
}

// refs returns the owned arguments of the spec args match, in order
func refs(args []string) ([]ref, error) {
	specs := allowed[args[0]]
	for _, s := range specs {
		if s.match(args[1:]) != nil {
			continue
		}
		var out []ref
		a := args[1:]
		for i, k := range s.pos {
			if t, ok := ownedKinds[fnPtr(k)]; ok && !exempt(args[0], a, i) {
				out = append(out, ref{t, a[i]})
			}
		}
		rest := a[len(s.pos):]
		for i := 0; i < len(rest); i++ {
			if name, val, eq := strings.Cut(rest[i], "="); eq {
				if k := s.flags[name+"="]; k != nil {
					if t, ok := ownedKinds[fnPtr(k)]; ok {
						out = append(out, ref{t, val})
					}
				}
				continue
			}
			if k, ok := s.flags[rest[i]+" "]; ok && i+1 < len(rest) {
				if t, ok := ownedKinds[fnPtr(k)]; ok {
					out = append(out, ref{t, rest[i+1]})
				}
				i++
			}
		}
		return out, nil
	}
	return nil, errors.New("not allowed")
}

// exempt is an owned-looking argument that isn't the caller's own thing: a new account name, a forward's destination
func exempt(cmd string, a []string, i int) bool {
	switch {
	case cmd == "user-rename" && i == 1:
		return true
	case cmd == "email-setup" && len(a) > 1 && a[0] == "alias" && i == 3:
		return true
	}
	return false
}

// newDomainOK lists commands that may name a domain nobody owns yet
var newDomainOK = map[string]bool{"domains-add": true}

var domainOwner = owner.Domain

// freshOwner skips the cache, CheckOwner asks it again when a cached owner refused, the domain may have moved since
var freshOwner = owner.Fresh

// CheckOwner refuses a command that names things of more than one account, or of one without a live grant
func CheckOwner(args []string, set *grant.Set) error {
	err := checkOwner(args, set, domainOwner)
	if err != nil && err.Error() != "not allowed" {
		if err2 := checkOwner(args, set, freshOwner); err2 == nil {
			return nil
		}
	}
	return err
}

func checkOwner(args []string, set *grant.Set, domainOwner func(string) (string, error)) error {
	rs, err := refs(args)
	if err != nil {
		return err
	}
	// without it the list has every account's emails
	if (args[0] == "email-track" || args[0] == "email-ratelimit" || strings.HasPrefix(args[0], "backups-")) && len(rs) == 0 {
		return errors.New(args[0] + " needs an account")
	}
	owner := ""
	for _, r := range rs {
		var u string
		switch r.kind {
		case "user":
			// a username or the account's system user, both name the same account
			if u = set.Account(r.val, now()); u == "" {
				return errors.New("no login for " + short(r.val))
			}
		case "domain":
			d, _, _ := strings.Cut(r.val, "/")
			// no answer isn't the same as no owner, a taken domain would pass as a new one
			if u, err = domainOwner(d); err != nil {
				return errors.New("the owner of " + short(d) + " could not be looked up")
			}
			if u == "" {
				if newDomainOK[args[0]] {
					continue
				}
				return errors.New("domain " + short(d) + " has no owner")
			}
		case "email", "ftpuser":
			_, d, ok := strings.Cut(r.val, "@")
			if !ok {
				if r.kind == "ftpuser" {
					continue
				}
				return errors.New("bad address")
			}
			if u, err = domainOwner(d); err != nil {
				return errors.New("the owner of " + short(d) + " could not be looked up")
			}
			if u == "" {
				return errors.New("domain of " + short(r.val) + " has no owner")
			}
		}
		if owner != "" && u != owner {
			return errors.New("arguments of two accounts")
		}
		owner = u
	}
	if owner != "" && !set.Has(owner, now()) {
		return errors.New("no login for " + short(owner))
	}
	return nil
}
