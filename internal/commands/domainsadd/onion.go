// ##############################################################################
// Script Name: internal/commands/domainsadd/onion.go
// Description: Tor (.onion) websites: makes and checks their keys, keeps them in the torrc of the account.
// Usage: opencli domains-add .onion <USERNAME>
// Author: Stefan Pejcic
// Created: 27.12.2026
// Last Modified: 27.12.2026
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

package domainsadd

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha3"
	"crypto/sha512"
	"encoding/base32"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/podman"
	"opencli/internal/rx"
	"opencli/internal/sh"
	"opencli/internal/tenantfs"
)

const (
	onionPubFile = "hs_ed25519_public_key"
	onionSecFile = "hs_ed25519_secret_key"
	onionPubHead = "== ed25519v1-public: type0 ==\x00\x00\x00"
	onionSecHead = "== ed25519v1-secret: type0 ==\x00\x00\x00"
)

// swapped in tests
var torHome = func(ctx string) string { return "/home/" + ctx }

var (
	onionB32     = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
	torrcDirRe   = rx.New(`^\s*HiddenServiceDir\s+\S*/hidden_service(?:/([^/\s]+))?/?\s*$`)
	torrcOtherRe = rx.New(`^\s*(HiddenService\w+\s.*)?$`)
)

func isOnion(domain string) bool { return strings.HasSuffix(domain, ".onion") }

// onionAddress is the address of a public key: base32(key, checksum, version 3)
func onionAddress(pub []byte) string {
	sum := sha3.Sum256(slices.Concat([]byte(".onion checksum"), pub, []byte{3}))
	return onionB32.EncodeToString(slices.Concat(pub, sum[:2], []byte{3})) + ".onion"
}

// validOnion is true only for v3 addresses, the 16 letter v2 ones are gone since Tor 0.4.6
func validOnion(domain string) bool {
	b, err := onionB32.DecodeString(strings.TrimSuffix(domain, ".onion"))
	return err == nil && len(b) == 35 && onionAddress(b[:32]) == domain
}

// newOnion makes the keys of a new address, in the format of Tor's own files
func newOnion() (domain string, pub, sec []byte, err error) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return "", nil, nil, err
	}
	key := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	// Tor keeps the expanded key, not the seed
	x := sha512.Sum512(seed)
	x[0] &= 248
	x[31] = x[31]&63 | 64
	return onionAddress(key), append([]byte(onionPubHead), key...), append([]byte(onionSecHead), x[:]...), nil
}

// checkOnionKeys makes sure Tor would serve domain with these files, it makes another address when they don't match
func checkOnionKeys(domain string, pub, sec []byte) error {
	if len(pub) != 64 || !bytes.HasPrefix(pub, []byte(onionPubHead)) {
		return errors.New(onionPubFile + " is not a Tor v3 public key")
	}
	if len(sec) != 96 || !bytes.HasPrefix(sec, []byte(onionSecHead)) {
		return errors.New(onionSecFile + " is not a Tor v3 secret key")
	}
	if a := onionAddress(pub[32:]); a != domain {
		return errors.New("the keys are for " + a + ", not for " + domain)
	}
	k, err := ecdh.X25519().NewPrivateKey(sec[32:64])
	if err != nil || !bytes.Equal(k.PublicKey().Bytes(), montgomeryU(pub[32:])) {
		return errors.New(onionSecFile + " doesn't belong to " + onionPubFile)
	}
	return nil
}

// montgomeryU turns an ed25519 public key into the x25519 one of the same secret, u = (1+y)/(1-y)
func montgomeryU(pub []byte) []byte {
	p := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	le := slices.Clone(pub)
	le[31] &= 127
	slices.Reverse(le)
	y, one := new(big.Int).SetBytes(le), big.NewInt(1)
	inv := new(big.Int).ModInverse(new(big.Int).Mod(new(big.Int).Sub(one, y), p), p)
	if inv == nil {
		return nil
	}
	u := new(big.Int).Mul(new(big.Int).Add(one, y), inv)
	out := u.Mod(u, p).FillBytes(make([]byte, 32))
	slices.Reverse(out)
	return out
}

// torrcWithout drops the block of one hidden service, name is empty for the old ones directly in hidden_service
func torrcWithout(torrc, name string) string {
	var out []string
	drop := false
	for _, l := range strings.Split(torrc, "\n") {
		if m := torrcDirRe.FindStringSubmatch(l); m != nil {
			drop = m[1] == name
		} else if !torrcOtherRe.MatchString(l) || strings.HasPrefix(strings.TrimSpace(l), "HiddenServiceDir") {
			drop = false
		}
		if !drop {
			out = append(out, l)
		}
		// the empty line under it belongs to it, the rest of the file doesn't
		drop = drop && strings.TrimSpace(l) != ""
	}
	return strings.Join(out, "\n")
}

// torrcWithoutAll drops every hidden service, other settings stay
func torrcWithoutAll(torrc string) string {
	for _, l := range strings.Split(torrc, "\n") {
		if m := torrcDirRe.FindStringSubmatch(l); m != nil {
			torrc = torrcWithout(torrc, m[1])
		}
	}
	return torrc
}

// ForgetOnions takes the hidden services out of the torrc of a restored account, domains-add puts back the ones it gets.
// Without this Tor would also announce an address that stayed with another account. The keys are kept.
func ForgetOnions(ctx string) error { return editTorrc(ctx, torrcWithoutAll) }

// HasOnions says if the account's Tor has anything to serve
func HasOnions(ctx string) bool {
	home := torHome(ctx)
	b, _ := tenantfs.Read(home, home+"/tor/torrc")
	return torrcWithoutAll(string(b)) != string(b)
}

func torrcWith(torrc, name, webServer string) string {
	torrc = torrcWithout(torrc, name)
	if torrc != "" && !strings.HasSuffix(torrc, "\n") {
		torrc += "\n"
	}
	return torrc + "HiddenServiceDir /var/lib/tor/hidden_service/" + name + "/\nHiddenServicePort 80 " + webServer + ":80\n\n"
}

// editTorrc changes the torrc of the account, the tor container can write there so it's never followed as a link
func editTorrc(ctx string, fn func(string) string) error {
	home := torHome(ctx)
	file := home + "/tor/torrc"
	st, err := os.Lstat(file)
	if err == nil && st.IsDir() {
		// podman-compose makes a folder when tor starts without the file, then the container has to be made again too
		if d, derr := tenantfs.OpenDir(home, home+"/tor"); derr == nil {
			d.Remove("torrc")
			d.Close()
		}
		_, err = os.Lstat(file)
	}
	if errors.Is(err, fs.ErrNotExist) {
		if s := fn(""); s != "" {
			return tenantfs.Write(home, file, 0o600, []byte(s))
		}
		return nil
	}
	return tenantfs.Edit(home, file, func(b []byte) ([]byte, error) { return []byte(fn(string(b))), nil })
}

// readOnionKeys are the keys an account already has for domain, like after a restore
func readOnionKeys(ctx, domain string) (pub, sec []byte, ok bool) {
	home := torHome(ctx)
	dir := home + "/tor/hidden_service/" + strings.TrimSuffix(domain, ".onion")
	pub, err := tenantfs.Read(home, dir+"/"+onionPubFile)
	if err != nil {
		return nil, nil, false
	}
	sec, err = tenantfs.Read(home, dir+"/"+onionSecFile)
	return pub, sec, err == nil
}

// setupOnion writes the keys and torrc for domain, undo takes back only what it added
func setupOnion(ctx, domain, webServer string, pub, sec []byte) (undo func(), err error) {
	home, name := torHome(ctx), strings.TrimSuffix(domain, ".onion")
	st, err := os.Stat(home)
	if err != nil {
		return nil, err
	}
	sys := st.Sys().(*syscall.Stat_t)
	owner := strconv.Itoa(int(sys.Uid)) + ":" + strconv.Itoa(int(sys.Gid))
	services := home + "/tor/hidden_service"
	dir := services + "/" + name
	_, statErr := os.Lstat(dir)
	existed := statErr == nil
	undo = func() {
		editTorrc(ctx, func(s string) string { return torrcWithout(s, name) })
		if !existed {
			removeOnionDir(home, name)
		}
	}
	if err := tenantfs.Mkdir(home, dir+"/authorized_clients"); err != nil {
		return undo, err
	}
	for _, d := range []string{home + "/tor", services} {
		if err := tenantfs.Chown(home, d, owner); err != nil {
			return undo, err
		}
	}
	for file, b := range map[string][]byte{onionPubFile: pub, onionSecFile: sec, "hostname": []byte(domain + "\n")} {
		if err := tenantfs.Write(home, dir+"/"+file, 0o600, b); err != nil {
			return undo, err
		}
	}
	if err := tenantfs.ChownR(home, dir, owner); err != nil {
		return undo, err
	}
	// Tor doesn't start when a folder is open to others
	for _, d := range []string{services, dir, dir + "/authorized_clients"} {
		r, err := tenantfs.OpenDir(home, d)
		if err != nil {
			return undo, err
		}
		err = r.Chmod(".", 0o700)
		r.Close()
		if err != nil {
			return undo, err
		}
	}
	return undo, editTorrc(ctx, func(s string) string { return torrcWith(s, name, webServer) })
}

func removeOnionDir(home, name string) error {
	r, err := tenantfs.OpenDir(home, home+"/tor/hidden_service")
	if err != nil {
		return err
	}
	defer r.Close()
	return r.RemoveAll(name)
}

// deleteOnion removes one hidden service and says if the account has any left
func deleteOnion(ctx, domain string) (left bool, err error) {
	home := torHome(ctx)
	services := home + "/tor/hidden_service"
	names := []string{strings.TrimSuffix(domain, ".onion")}
	// older versions had the first one directly in hidden_service and the next ones in 1, 2, 3
	ents, _ := os.ReadDir(services)
	for _, e := range ents {
		if e.IsDir() && onionHost(home, services+"/"+e.Name()) == domain {
			names = append(names, e.Name())
		}
	}
	if onionHost(home, services) == domain {
		if r, oerr := tenantfs.OpenDir(home, services); oerr == nil {
			for _, f := range []string{onionPubFile, onionSecFile, "hostname"} {
				r.Remove(f)
			}
			r.Close()
		}
		names = append(names, "")
	}
	err = editTorrc(ctx, func(s string) string {
		for _, n := range names {
			s = torrcWithout(s, n)
		}
		left = strings.Contains("\n"+s, "\nHiddenServiceDir")
		return s
	})
	for _, n := range names {
		if n != "" {
			if rerr := removeOnionDir(home, n); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) && err == nil {
				err = rerr
			}
		}
	}
	return left, err
}

func onionHost(home, dir string) string {
	b, _ := tenantfs.Read(home, dir+"/hostname")
	return strings.TrimSpace(string(b))
}

// startTor applies the torrc, Tor gives up when the webserver's name doesn't resolve so that one has to run first
func startTor(ctx, webServer string) {
	for range 150 {
		if podman.CtxIsRunning(ctx, webServer) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if podman.CtxIsRunning(ctx, "tor") && podman.User(ctx, "restart", "tor").Quiet().OK() {
		return
	}
	// one made while torrc was missing has a folder in its place and never starts again
	podman.User(ctx, "rm", "-f", "tor").Quiet().Run()
	podman.ComposeUserRetry(ctx, true, "-f", "/home/"+ctx+"/docker-compose.yml", "up", "-d", "--no-deps", "tor")
}

func stopTor(ctx string) { podman.User(ctx, "rm", "-f", "tor").Quiet().Run() }

// prepareOnion settles the address and keys before anything is changed
func (j *addJob) prepareOnion() {
	if j.domain == ".onion" {
		if j.hsPub != "" || j.hsSec != "" {
			j.die("--" + onionPubFile + " and --" + onionSecFile + " are for an address you already have, give that address instead of .onion")
		}
		domain, pub, sec, err := newOnion()
		if err != nil {
			j.die("Keys for the .onion address could not be made: " + err.Error())
		}
		j.domain, j.onionPub, j.onionSec = domain, pub, sec
		j.log("Generated " + domain)
	}
	if !isOnion(strings.ToLower(j.domain)) {
		if j.hsPub != "" || j.hsSec != "" {
			j.die("--" + onionPubFile + " and --" + onionSecFile + " are only for .onion domains.")
		}
		return
	}
	j.onion = true
	j.domain = strings.ToLower(j.domain)
	if !validOnion(j.domain) {
		if len(strings.TrimSuffix(j.domain, ".onion")) == 56 {
			j.die(j.domain + " is mistyped, its checksum doesn't match. To make a new address use .onion as the domain.")
		}
		j.die(j.domain + " is not a v3 .onion address, those have 56 characters. To make a new one use .onion as the domain.")
	}
}

// loadOnionKeys runs once the account is known
func (j *addJob) loadOnionKeys() {
	if !j.onion || j.onionPub != nil {
		return
	}
	if j.hsPub == "" && j.hsSec == "" {
		pub, sec, ok := readOnionKeys(j.ctx, j.domain)
		if !ok {
			j.die("Both --" + onionPubFile + " and --" + onionSecFile + " are required for " + j.domain + ". To make a new address use .onion as the domain.")
		}
		j.onionPub, j.onionSec = pub, sec
	} else {
		j.readUserKeys()
	}
	if err := checkOnionKeys(j.domain, j.onionPub, j.onionSec); err != nil {
		j.die("Can't add " + j.domain + ": " + err.Error() + ".")
	}
}

// the panel used to write the file with 4 spaces
var torService = regexp.MustCompile(`(?m)^ {2,4}tor:`)

func (j *addJob) setupOnion() {
	if !j.onion {
		return
	}
	if !torService.MatchString(conf.Read(torHome(j.ctx) + "/docker-compose.yml")) {
		j.die("There is no tor service in docker-compose.yml of " + j.user + ".")
	}
	undo, err := setupOnion(j.ctx, j.domain, j.webServer, j.onionPub, j.onionSec)
	j.undo = undo
	if err != nil {
		j.die("Tor could not be set up for " + j.domain + ": " + err.Error())
	}
}

func (j *addJob) torTask(t addTask) {
	t.log("Starting Tor when " + j.webServer + " is running")
	sh.Opencli("domains-add-bg", "tor", j.ctx, j.webServer).Quiet().Background()
}
