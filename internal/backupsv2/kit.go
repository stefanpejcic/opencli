// ##############################################################################
// Script Name: internal/backupsv2/kit.go
// Description: Hands an account's backups to another server and takes them over: key, destination and state.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 01.01.2027
// Last Modified: 01.01.2027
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

package backupsv2

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Kit is everything another server needs to read and continue an account's backups. It opens them, so it only goes over stdin and stdout
type Kit struct {
	Version  int        `json:"version"`
	Account  KitAccount `json:"account"`
	Source   string     `json:"source"`
	Settings Config     `json:"settings"`
	Key      *Key       `json:"key"`
	Enrolled Enrolled   `json:"enrolled"`
	Deleted  string     `json:"deleted,omitempty"`
}

type KitAccount struct {
	Username string `json:"username"`
	Context  string `json:"context"`
	Owner    string `json:"owner"`
	Plan     string `json:"plan"`
}

// Moved is how the account was before it was handed to another server
type Moved struct {
	At      time.Time `json:"at"`
	Enabled bool      `json:"enabled"`
	Paused  bool      `json:"paused"`
}

var ErrMoved = errors.New("the backups of this account were handed over to another server")

// MakeKit has no key when the account was never backed up
func MakeKit(a KitAccount) (Kit, error) {
	k := Kit{Version: 1, Account: a, Source: "none", Settings: Defaults(), Enrolled: LoadEnrolled(a.Context)}
	if m := k.Enrolled.Moved; m != nil {
		k.Enrolled.Enabled, k.Enrolled.Paused, k.Enrolled.Moved = m.Enabled, m.Paused, nil
	}
	key, err := LoadKey(a.Context)
	if errors.Is(err, fs.ErrNotExist) {
		return k, nil
	}
	if err != nil {
		return k, err
	}
	c, ok, err := ForReading(a.Context, a.Owner)
	if err != nil {
		return k, err
	}
	if ok {
		k.Source, k.Settings = c.Source(), c
	}
	k.Key = &key
	return k, nil
}

// ReadKit checks a kit that came from another server
func ReadKit(b []byte) (Kit, error) {
	k := Kit{Settings: Defaults()}
	if err := json.Unmarshal(b, &k); err != nil || k.Version != 1 {
		return k, errors.New("this is not a backup kit")
	}
	if !dirRe.MatchString(k.Account.Context) || len(k.Account.Context) > 64 {
		return k, errors.New("the kit has no valid account")
	}
	if k.Source == "reseller" {
		if !dirRe.MatchString(k.Account.Owner) {
			return k, errors.New("the kit has no valid owner")
		}
		k.Settings.reseller = k.Account.Owner
	}
	if k.Key == nil {
		return k, nil
	}
	if k.Key.Password == "" || strings.ContainsAny(k.Key.Password, "\r\n\x00") || !dirRe.MatchString(k.Key.Folder) || (k.Key.Account != "" && !dirRe.MatchString(k.Key.Account)) {
		return k, errors.New("the key in the kit is not valid")
	}
	if k.Key.Account == "" {
		k.Key.Account = k.Account.Context
	}
	if k.Settings.Destination.Type == "" {
		return k, errors.New("the kit has no destination")
	}
	return k, k.Settings.Validate()
}

// Handoff stops the account's backups here. What runs is told to stop, a restore is left to finish
func Handoff(a KitAccount, wait time.Duration) (Kit, error) {
	e := LoadEnrolled(a.Context)
	if e.Moved == nil {
		// first, so nothing new starts while we wait
		e.Moved = &Moved{time.Now(), e.Enabled, e.Paused}
		e.Enabled, e.Paused = false, false
		if err := SaveEnrolled(a.Context, e); err != nil {
			return Kit{}, err
		}
	}
	for end := time.Now().Add(wait); ; time.Sleep(time.Second) {
		r := LoadState(a.Context).Busy()
		if r == nil {
			break
		}
		if time.Now().After(end) {
			UndoHandoff(a.Context)
			return Kit{}, ErrBusy
		}
		if r.Action != "restore" && r.Action != "recover" {
			Cancel(a.Context)
		}
	}
	k, err := MakeKit(a)
	if err != nil {
		UndoHandoff(a.Context)
	}
	return k, err
}

// UndoHandoff puts the account back as it was, false when it was not handed over
func UndoHandoff(ctx string) (bool, error) {
	e := LoadEnrolled(ctx)
	if e.Moved == nil {
		return false, nil
	}
	e.Enabled, e.Paused, e.Moved = e.Moved.Enabled, e.Moved.Paused, nil
	return true, SaveEnrolled(ctx, e)
}

func movedPath(ctx string) string { return Dir + "/moved/" + ctx + ".json" }

// movedConfig is the destination that came with a kit
func movedConfig(ctx string) (Config, bool) {
	var k Kit
	k.Settings = Defaults()
	if !dirRe.MatchString(ctx) || readJSON(movedPath(ctx), &k) != nil || k.Settings.Destination.Type == "" {
		return Config{}, false
	}
	c := k.Settings
	c.moved = true
	if k.Source == "reseller" {
		c.reseller = k.Account.Owner
	}
	return c, true
}

// Install makes an account here continue the kit's backups. undo takes all of it back
func (k Kit) Install(ctx string) (note string, undo func(), err error) {
	undo = func() {}
	p, err := keyPath(ctx)
	if err != nil {
		return "", undo, err
	}
	if k.Key == nil {
		return "", undo, errors.New("the kit has no key, the account was never backed up")
	}
	if LoadState(ctx).Busy() != nil {
		return "", undo, ErrBusy
	}
	stamp := time.Now().Format("20060102-150405")
	var back []func()
	undo = func() {
		for i := len(back) - 1; i >= 0; i-- {
			back[i]()
		}
	}
	fail := func(err error) (string, func(), error) { undo(); return "", func() {}, err }
	aside := func(from, to string) error {
		if err := os.Rename(from, to); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		back = append(back, func() { os.RemoveAll(from); os.Rename(to, from) })
		return nil
	}
	old, err := LoadKey(ctx)
	same := err == nil && old.Folder == k.Key.Folder && old.Password == k.Key.Password
	if !same {
		if !errors.Is(err, fs.ErrNotExist) {
			// another key opens other backups, or it is damaged, neither is ours to throw away
			kept := p + ".old-" + stamp
			if err := aside(p, kept); err != nil {
				return fail(err)
			}
			note = "The account had another key, it was kept as " + kept + "."
		}
		back = append(back, func() { os.RemoveAll(accountState(ctx)) })
		if err := aside(accountState(ctx), accountState(ctx)+".old-"+stamp); err != nil {
			return fail(err)
		}
		if err := writeJSON(p, k.Key); err != nil {
			return fail(err)
		}
		back = append(back, func() { os.Remove(p) })
	}
	before := LoadEnrolled(ctx)
	hadMoved, _ := os.ReadFile(movedPath(ctx))
	back = append(back, func() {
		SaveEnrolled(ctx, before)
		if hadMoved == nil {
			os.Remove(movedPath(ctx))
		} else {
			replaceFile(movedPath(ctx), hadMoved)
		}
	})
	// without the key, one copy of it is enough
	dest := k
	dest.Key = nil
	if err := writeJSON(movedPath(ctx), dest); err != nil {
		return fail(err)
	}
	s := LoadState(ctx)
	s.Source = "kit"
	if err := writeJSON(accountState(ctx)+"/state.json", s); err != nil {
		return fail(err)
	}
	e := k.Enrolled
	e.Moved, e.Since = nil, time.Now()
	if err := SaveEnrolled(ctx, e); err != nil {
		return fail(err)
	}
	return note, undo, nil
}

// DropOldState removes the file lists of the key that was replaced, they can be made again with it
func DropOldState(ctx string) {
	old, _ := filepath.Glob(accountState(ctx) + ".old-*")
	for _, d := range old {
		os.RemoveAll(d)
	}
}

func deletedDir() string { return Dir + "/deleted" }

// Retire is for a deleted account. Its key goes to the deleted ones, a new account with that name must not open its backups
func Retire(k Kit) error {
	ctx := k.Account.Context
	p, err := keyPath(ctx)
	if err != nil {
		return err
	}
	if k.Key != nil {
		k.Deleted = time.Now().UTC().Format(time.RFC3339)
		if err := writeJSON(deletedDir()+"/"+k.Key.Folder+".json", k); err != nil {
			return err
		}
	}
	// a key that could not be read stays, under a name no account has
	if _, err := LoadKey(ctx); err != nil && !errors.Is(err, fs.ErrNotExist) {
		os.Rename(p, p+".old-"+time.Now().Format("20060102-150405"))
	}
	for _, f := range []string{p, AccountDir() + "/" + ctx + ".json", movedPath(ctx)} {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return os.RemoveAll(accountState(ctx))
}

// DeletedKits are the kits of deleted accounts, newest last
func DeletedKits() []Kit {
	out := []Kit{}
	files, _ := filepath.Glob(deletedDir() + "/*.json")
	for _, f := range files {
		k := Kit{Settings: Defaults()}
		if readJSON(f, &k) == nil {
			out = append(out, k)
		}
	}
	return out
}

// Unretire forgets a deleted account that is back
func Unretire(folder string) {
	if dirRe.MatchString(folder) {
		os.Remove(deletedDir() + "/" + folder + ".json")
	}
}

// ForAccount is For, and the destination that came with the account when this server has none
func ForAccount(ctx, owner string) (Config, bool, error) {
	c, ok, err := For(owner)
	if !ok && err == nil {
		if m, found := movedConfig(ctx); found {
			return m, true, nil
		}
	}
	return c, ok, err
}

// Adopted is called after a good backup with this server's own settings, the ones from the other server are not needed any more
func (j *Job) Adopted() {
	if !j.Config.moved {
		os.Remove(movedPath(j.Ctx))
	}
}

// host is the name the backups are made under, it stays when the account comes back under another one
func (j *Job) host() string {
	if j.key.Account != "" {
		return j.key.Account
	}
	return j.Ctx
}

// Extract writes the account's own data from a backup into dir
func (j *Job) Extract(s Snapshot, dir string) error {
	if _, err := j.restic(call{mounts: []string{dir + ":/out"}}, "restore", s.ID+":/backup/account", "--target", "/out"); err != nil {
		return err
	}
	if _, err := os.Stat(dir + "/manifest.env"); err != nil {
		return fmt.Errorf("backup %.8s has no account data, it can't bring a deleted account back", s.ID)
	}
	return nil
}
