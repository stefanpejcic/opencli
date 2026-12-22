package broker

import (
	"bytes"
	"errors"
	"io"
	"strings"

	"opencli/internal/grant"
	"opencli/internal/owner"
)

// listsAll is a command that prints every account's addresses, the panel gets only those of accounts with a login
func listsAll(args []string) bool {
	if len(args) < 3 || args[0] != "email-setup" {
		return false
	}
	return args[2] == "list" || len(args) > 3 && args[2] == "restrict" && args[3] == "list"
}

// ownLines passes on the lines whose first address is at one of domains, and the ones without an address
type ownLines struct {
	w       io.Writer
	domains map[string]bool
	buf     []byte
}

// newOwnLines looks the domains up before the command runs, an unanswered lookup refuses it
func newOwnLines(w io.Writer, set *grant.Set) (*ownLines, error) {
	all, err := owner.All()
	if err != nil {
		return nil, errors.New("the owners of the domains could not be looked up")
	}
	live := map[string]bool{}
	for _, u := range set.Users(now()) {
		live[u] = true
	}
	o := &ownLines{w: w, domains: map[string]bool{}}
	for d, u := range all {
		if live[u] {
			o.domains[d] = true
		}
	}
	return o, nil
}

func (o *ownLines) keep(line []byte) bool {
	for _, f := range strings.Fields(string(line)) {
		if i := strings.LastIndexByte(f, '@'); i >= 0 {
			return o.domains[strings.ToLower(strings.TrimRight(f[i+1:], "/,;"))]
		}
	}
	return true
}

func (o *ownLines) Write(p []byte) (int, error) {
	o.buf = append(o.buf, p...)
	for {
		i := bytes.IndexByte(o.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		if o.keep(o.buf[:i]) {
			if _, err := o.w.Write(o.buf[:i+1]); err != nil {
				return 0, err
			}
		}
		o.buf = o.buf[i+1:]
	}
}

// Flush is for a last line without a newline
func (o *ownLines) Flush() {
	if len(o.buf) > 0 && o.keep(o.buf) {
		_, _ = o.w.Write(o.buf)
	}
	o.buf = nil
}
