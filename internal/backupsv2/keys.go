// ##############################################################################
// Script Name: internal/backupsv2/keys.go
// Description: Keeps the repository folder and encryption key of every account.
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
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// KeysDir is inside /etc/openpanel/backups, which the system backup already takes
var KeysDir = "/etc/openpanel/backups/keys"

// Key opens one account's backups, without it they can't be read by anyone
type Key struct {
	Account  string `json:"account"`
	Folder   string `json:"folder"`
	Password string `json:"password"`
	Created  string `json:"created"`
}

func keyPath(ctx string) (string, error) {
	if !dirRe.MatchString(ctx) {
		return "", fmt.Errorf("invalid account name %q", ctx)
	}
	return filepath.Join(KeysDir, ctx+".json"), nil
}

// LoadKey reads an account's key, fs.ErrNotExist when it has none
func LoadKey(ctx string) (Key, error) {
	var k Key
	p, err := keyPath(ctx)
	if err != nil {
		return k, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return k, err
	}
	if err := json.Unmarshal(b, &k); err != nil {
		return k, fmt.Errorf("%s is damaged: %w", p, err)
	}
	if k.Password == "" || !dirRe.MatchString(k.Folder) {
		return k, fmt.Errorf("%s is damaged", p)
	}
	return k, nil
}

// EnsureKey returns the account's key and makes one only when there is none, a damaged file is never replaced
func EnsureKey(ctx string) (Key, error) {
	k, err := LoadKey(ctx)
	if !errors.Is(err, fs.ErrNotExist) {
		return k, err
	}
	p, err := keyPath(ctx)
	if err != nil {
		return k, err
	}
	raw := make([]byte, 36)
	if _, err := rand.Read(raw); err != nil {
		return k, err
	}
	// the random end keeps two servers, or a deleted and a new account, with one name out of each other's backups
	k = Key{Account: ctx, Folder: ctx + "-" + hex.EncodeToString(raw[:4]), Password: hex.EncodeToString(raw[4:]), Created: time.Now().UTC().Format(time.RFC3339)}
	if err := os.MkdirAll(KeysDir, 0o700); err != nil {
		return k, err
	}
	b, err := json.MarshalIndent(k, "", "  ")
	if err != nil {
		return k, err
	}
	tmp, err := os.CreateTemp(KeysDir, ".key-*")
	if err != nil {
		return k, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(b, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		return k, err
	}
	// link fails when another run was first, then its key is the one to use
	if err := os.Link(tmp.Name(), p); errors.Is(err, fs.ErrExist) {
		return LoadKey(ctx)
	} else if err != nil {
		return k, err
	}
	return k, nil
}
