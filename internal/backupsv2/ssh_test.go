// ##############################################################################
// Script Name: internal/backupsv2/ssh_test.go
// Description: Reads the settings of the old backups (backup.env) for Backups v2.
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
	"crypto/ed25519"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"net/netip"
	"os"
	"strings"
	"testing"
)

func testKey(t *testing.T) string {
	_, k, _ := ed25519.GenerateKey(nil)
	b, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b}))
}

func sftp(t *testing.T, change map[string]string) Destination {
	d := Destination{"ssh", map[string]string{"SSH_HOST_NAME": "sftp.example.com", "SSH_USER": "bk", "SSH_PORT": "23", "SSH_REMOTE_PATH": "backups", "SSH_HOST_PUBLIC_KEY": "ssh-ed25519 AAAA host", "SSH_IDENTITY": testKey(t)}}
	for k, v := range change {
		d.Values[k] = v
	}
	return d
}

func TestSSHRepo(t *testing.T) {
	d := sftp(t, nil)
	r, err := d.Repo("acc-1")
	if err != nil || r.URL != "sftp://bk@sftp.example.com:23/backups/backups-v2/acc-1" || r.Files["known_hosts"] != "backup ssh-ed25519 AAAA\n" || r.Files["id"] != d.Values["SSH_IDENTITY"] {
		t.Fatalf("%v %+v", err, r)
	}
	args := strings.Join(r.Args, " ")
	for _, want := range []string{"-F none", "StrictHostKeyChecking=yes", "BatchMode=yes", "/secrets/known_hosts", "-i /secrets/id"} {
		if !strings.Contains(args, want) {
			t.Errorf("no %s in %s", want, args)
		}
	}
	if strings.Contains(args, "example.com") || len(r.Env) != 0 {
		t.Errorf("settings are in the arguments: %s", args)
	}
	for p, want := range map[string]string{"/srv/b": "sftp://bk@sftp.example.com:23//srv/b/backups-v2/acc-1", "a b?c#d%": "sftp://bk@sftp.example.com:23/a%20b%3Fc%23d%25/backups-v2/acc-1", "-oProxyCommand=x": "sftp://bk@sftp.example.com:23/-oProxyCommand=x/backups-v2/acc-1"} {
		if r, err := sftp(t, map[string]string{"SSH_REMOTE_PATH": p}).Repo("acc-1"); err != nil || r.URL != want {
			t.Errorf("%s: %s %v", p, r.URL, err)
		}
	}
	if r, err := sftp(t, map[string]string{"SSH_HOST_NAME": "2001:db8::1"}).Repo("a"); err != nil || !strings.HasPrefix(r.URL, "sftp://bk@[2001:db8::1]:23/") {
		t.Errorf("%s %v", r.URL, err)
	}
}

// nothing from the settings may turn into an ssh option or one more argument
func TestSSHArguments(t *testing.T) {
	for key, list := range map[string][]string{
		"SSH_HOST_NAME":       {"-oProxyCommand=id", "h -oProxyCommand=id", "a@b", "h:22", "h;id", "$(id)", "h/../x", "h\nx", "fe80::1%-oProxyCommand", "h.", ".h"},
		"SSH_USER":            {"-oProxyCommand=id", "u v", "u@h", "u;id", "`id`", "u/x", "u\tx", "u:p"},
		"SSH_PORT":            {"0", "65536", "22 -oX=y", "-1", "+22", "022", "ssh", "22\n"},
		"SSH_REMOTE_PATH":     {"~/x", "a\nb", "a\x00b"},
		"SSH_HOST_PUBLIC_KEY": {"", "ssh-ed25519", "ssh-ed25519 !!", "@cert-authority AAAA", "* AAAA", "-o AAAA"},
	} {
		for _, v := range list {
			c := Defaults()
			c.Enabled, c.Destination = true, sftp(t, map[string]string{key: v})
			if _, err := c.Repo("a"); err == nil {
				t.Errorf("%s %q was taken", key, v)
			}
			if c.Validate() == nil {
				t.Errorf("%s %q can be saved", key, v)
			}
			sshTool = func([]string, map[string]string, string, string, ...string) (string, string, int) {
				t.Errorf("ssh was started with %s %q", key, v)
				return "", "", 1
			}
			if _, err := c.SSHInstall("pw"); err == nil {
				t.Errorf("install with %s %q", key, v)
			}
		}
	}
}

func TestSSHKeyWithPassphrase(t *testing.T) {
	openssh := func(kind string) string {
		b := append([]byte("openssh-key-v1\x00"), binary.BigEndian.AppendUint32(nil, uint32(len(kind)))...)
		return string(pem.EncodeToMemory(&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: append(b, kind+"rest"...)}))
	}
	if _, err := sshKey(strings.ReplaceAll(openssh("none"), "\n", "\r\n")); err != nil {
		t.Error(err)
	}
	for _, k := range []string{openssh("aes256-ctr"), "-----BEGIN ENCRYPTED PRIVATE KEY-----\nAAAA\n-----END ENCRYPTED PRIVATE KEY-----", "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,00\n\nAAAA\n-----END RSA PRIVATE KEY-----"} {
		if _, err := sshKey(k); err == nil || !strings.Contains(err.Error(), "passphrase") {
			t.Errorf("%v", err)
		}
	}
	if _, err := sshKey("ssh-ed25519 AAAA"); err == nil {
		t.Error("a public key was taken")
	}
	c := Defaults()
	c.Destination = sftp(t, map[string]string{"SSH_PASSWORD": "x"})
	if c.Validate() == nil {
		t.Error("a password can be saved")
	}
}

func TestSSHInstall(t *testing.T) {
	Dir = t.TempDir()
	made, pass := testKey(t), ""
	var hosts []string
	var all strings.Builder
	sshTool = func(h []string, files map[string]string, stdin, script string, args ...string) (string, string, int) {
		switch {
		case strings.Contains(script, "-t ed25519"):
			return made, "", 0
		case strings.Contains(script, "-y"):
			return "ssh-ed25519 BBBB\n", "", 0
		}
		pass, hosts = stdin, h
		all.WriteString(script + strings.Join(args, " "))
		for _, f := range files {
			all.WriteString(f)
		}
		return "", "bk@sftp.example.com: Permission denied, tried S3cret-pw", 10
	}
	c := Defaults()
	c.Destination = sftp(t, map[string]string{"SSH_IDENTITY": ""})
	if err := c.Validate(); err != nil {
		t.Errorf("the server can't be saved before the key: %v", err)
	}
	on := c
	on.Enabled = true
	if !errors.Is(on.Validate(), ErrNoSSHKey) {
		t.Error("backups can be turned on without a key")
	}
	changed, err := c.SSHInstall("S3cret-pw")
	if !changed || err == nil || strings.Contains(err.Error(), "S3cret-pw") || pass != "S3cret-pw\n" || strings.Contains(all.String(), "S3cret-pw") {
		t.Errorf("%v %v %q", changed, err, pass)
	}
	if err := SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(Dir + "/admin.json"); strings.Contains(string(b), "S3cret-pw") || !strings.Contains(string(b), `"needs": []`) {
		t.Errorf("%s", b)
	}
	// a form without the key field keeps the key
	back, err := DecodeConfig([]byte(`{"destination":{"type":"ssh","values":{"SSH_HOST_NAME":"sftp.example.com","SSH_USER":"bk","SSH_HOST_PUBLIC_KEY":"ssh-ed25519 AAAA"}}}`), "", c)
	if err != nil || back.Destination.Values["SSH_IDENTITY"] != made {
		t.Errorf("%v", err)
	}
	old := lookupHost
	defer func() { lookupHost = old }()
	lookupHost = func(string) ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.0.0.9")}, nil }
	c.reseller, pass = "bob", ""
	if _, err := c.SSHInstall("S3cret-pw"); err == nil || pass != "" {
		t.Error("a reseller's password went to a private address")
	}
	lookupHost = func(string) ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil }
	if c.SSHInstall("S3cret-pw"); pass == "" || len(hosts) != 1 || hosts[0] != "sftp.example.com:8.8.8.8" {
		t.Errorf("not pinned: %v", hosts)
	}
}

func TestImportSSH(t *testing.T) {
	env := "SSH_HOST_NAME=sftp.example.com\nSSH_USER=bk\nSSH_HOST_PUBLIC_KEY=ssh-ed25519 AAAA\nSSH_PASSWORD=S3cret-pw\n"
	c, _, err := FromOld(env, "", nil)
	if err != nil || len(c.Needs) != 1 || c.Needs[0] != "ssh_key" || c.Destination.Values["SSH_USER"] != "bk" || c.Destination.Values["SSH_PASSWORD"] != "" {
		t.Errorf("%v %+v", err, c)
	}
	good := testKey(t)
	c, notes, _ := FromOld(env+"SSH_IDENTITY_FILE=/var/www/html/id\n", "", func(string) (string, error) { return good, nil })
	if len(c.Needs) != 0 || c.Destination.Values["SSH_IDENTITY"] != good || len(notes) != 0 {
		t.Errorf("%v %+v", notes, c)
	}
	c, _, _ = FromOld(env+"SSH_IDENTITY_FILE=/var/www/html/id\n", "", func(string) (string, error) {
		return "-----BEGIN ENCRYPTED PRIVATE KEY-----\nAAAA\n-----END ENCRYPTED PRIVATE KEY-----", nil
	})
	if len(c.Needs) != 1 || c.Destination.Values["SSH_IDENTITY"] != "" {
		t.Errorf("a locked key was taken: %+v", c)
	}
}
