// ##############################################################################
// Script Name: internal/backupsv2/ssh.go
// Description: SFTP destinations: the login key, the server check and putting the key on the server.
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
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"opencli/internal/sh"
)

var (
	ErrNoHostKey = errors.New("SSH_HOST_PUBLIC_KEY is not set, the server can't be verified")
	ErrNoSSHKey  = errors.New("there is no SSH key yet, make one and add it to the server")

	sshHostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	sshUserRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]{0,63}$`)
	hostKeyRe = regexp.MustCompile(`^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp(256|384|521))$`)
)

// sshCommon has nothing from the settings in it. HostKeyAlias finds the server's key whatever its name or port is
const sshCommon = "-F none -o StrictHostKeyChecking=yes -o HostKeyAlias=backup -o UserKnownHostsFile=/secrets/known_hosts -o GlobalKnownHostsFile=/dev/null" +
	" -o CheckHostIP=no -o UpdateHostKeys=no -o ConnectTimeout=20 -o ServerAliveInterval=30 -o ServerAliveCountMax=4 -o ForwardAgent=no"

const sshWithKey = sshCommon + " -o BatchMode=yes -o IdentitiesOnly=yes -o PreferredAuthentications=publickey -i /secrets/id"

type sshServer struct{ host, user, port, knownHosts string }

// sshServer checks everything that gets near the ssh command, a name like -oProxyCommand=x would be an option there
func (s Destination) sshServer() (sshServer, error) {
	v := s.Values
	out := sshServer{host: strings.Trim(v["SSH_HOST_NAME"], "[]"), user: v["SSH_USER"], port: v["SSH_PORT"]}
	if err := s.need("SSH_HOST_NAME", "SSH_USER"); err != nil {
		return out, err
	}
	if ip, err := netip.ParseAddr(out.host); (err != nil || ip.Zone() != "") && !sshHostRe.MatchString(out.host) {
		return out, errors.New("SSH_HOST_NAME is not a valid address")
	}
	if !sshUserRe.MatchString(out.user) {
		return out, errors.New("SSH_USER is not a valid username")
	}
	if out.port == "" {
		out.port = "22"
	}
	if n, err := strconv.Atoi(out.port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != out.port {
		return out, errors.New("SSH_PORT is not a valid port")
	}
	if p := v["SSH_REMOTE_PATH"]; strings.HasPrefix(p, "~") || strings.ContainsFunc(p, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return out, errors.New("SSH_REMOTE_PATH is not valid, leave out the / in front for a folder in the user's home")
	}
	key := strings.Fields(v["SSH_HOST_PUBLIC_KEY"])
	if len(key) < 2 {
		return out, ErrNoHostKey
	}
	if _, err := base64.StdEncoding.DecodeString(key[1]); err != nil || !hostKeyRe.MatchString(key[0]) {
		return out, errors.New("SSH_HOST_PUBLIC_KEY is not valid")
	}
	out.knownHosts = "backup " + key[0] + " " + key[1] + "\n"
	return out, nil
}

func (s Destination) sshRepo(sub string) (Repo, error) {
	srv, err := s.sshServer()
	if err != nil {
		return Repo{}, err
	}
	key, err := sshKey(s.Values["SSH_IDENTITY"])
	if err != nil {
		return Repo{}, err
	}
	// a path without a slash in front is under the user's home, the old backups did the same
	u := url.URL{Scheme: "sftp", User: url.User(srv.user), Host: net.JoinHostPort(srv.host, srv.port), Path: "/" + path.Join(s.Values["SSH_REMOTE_PATH"], sub)}
	return Repo{URL: u.String(), Args: []string{"-o", "sftp.args=" + sshWithKey}, Files: map[string]string{"id": key, "known_hosts": srv.knownHosts}}, nil
}

// sshKey is a private key the way ssh reads it, one with a passphrase is refused since nobody is there to type it
func sshKey(key string) (string, error) {
	key = strings.TrimSpace(strings.ReplaceAll(key, "\r\n", "\n"))
	if key == "" {
		return "", ErrNoSSHKey
	}
	b, _ := pem.Decode([]byte(key + "\n"))
	if b == nil || !strings.HasSuffix(b.Type, "PRIVATE KEY") {
		return "", errors.New("SSH_IDENTITY is not a private key")
	}
	locked := b.Type == "ENCRYPTED PRIVATE KEY" || strings.Contains(b.Headers["Proc-Type"], "ENCRYPTED")
	if b.Type == "OPENSSH PRIVATE KEY" {
		rest, ok := bytes.CutPrefix(b.Bytes, []byte("openssh-key-v1\x00"))
		if !ok || len(rest) < 4 || uint64(binary.BigEndian.Uint32(rest)) > uint64(len(rest)-4) {
			return "", errors.New("SSH_IDENTITY is damaged")
		}
		locked = string(rest[4:4+binary.BigEndian.Uint32(rest)]) != "none"
	}
	if locked {
		return "", errors.New("the SSH key has a passphrase, backups need a key without one")
	}
	return key + "\n", nil
}

// needs is what an SFTP destination still waits for
func (s Destination) needs() []string {
	if s.Type == "ssh" && s.Values["SSH_IDENTITY"] == "" {
		return []string{"ssh_key"}
	}
	return nil
}

// sshTool runs a shell script of ours in the image, files go to /secrets and everything else in as arguments or stdin. Swapped in tests
var sshTool = func(hosts []string, files map[string]string, stdin, script string, args ...string) (string, string, int) {
	dir, err := secretsDir("", files)
	if err != nil {
		return "", err.Error(), 1
	}
	defer os.RemoveAll(dir)
	name := "backupsv2-ssh-" + strconv.Itoa(os.Getpid())
	run := []string{"run", "--rm", "--replace", "-i", "--name", name, "--log-driver", "none", "--cap-drop", "all", "--security-opt", "no-new-privileges", "--security-opt", "label=disable",
		"--memory", "256m", "--pids-limit", "50", "-v", dir + ":/secrets"}
	for _, h := range hosts {
		run = append(run, "--add-host", h)
	}
	run = append(append(run, "--entrypoint", "", Image, "sh", "-c", script, "sh"), args...)
	containers.Store(name, true)
	defer containers.Delete(name)
	var out bytes.Buffer
	var errText tail
	code := sh.C("podman", run...).StdinReader(strings.NewReader(stdin)).Stdout(&out).Stderr(&errText).Timeout(3 * time.Minute).Code()
	return out.String(), errText.String(), code
}

// secretsDir writes files only root can read, in the account's folder or in /run
func secretsDir(parent string, files map[string]string) (string, error) {
	if parent == "" {
		parent = "/run"
	}
	dir, err := os.MkdirTemp(parent, "secrets-")
	if err != nil {
		return "", err
	}
	for n, body := range files {
		if err := os.WriteFile(dir+"/"+n, []byte(body), 0o600); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
}

// SSHKey returns the public key of the settings and makes the pair first when there is none, changed says the settings have to be saved
func (c *Config) SSHKey() (public string, changed bool, err error) {
	d := &c.Destination
	if d.Type != "" && d.Type != "ssh" {
		return "", false, errors.New("the destination is not SFTP")
	}
	key := d.Values["SSH_IDENTITY"]
	if key == "" {
		out, errText, code := sshTool(nil, nil, "", `ssh-keygen -q -t ed25519 -N '' -C openpanel-backups -f /secrets/id >&2 && cat /secrets/id`)
		if code != 0 {
			return "", false, errors.New("the key could not be made: " + lastLine(errText, "ssh-keygen failed"))
		}
		d.Type, key, changed = "ssh", out, true
	}
	if key, err = sshKey(key); err != nil {
		return "", false, err
	}
	out, errText, code := sshTool(nil, map[string]string{"id": key}, "", `ssh-keygen -y -P '' -f /secrets/id`)
	f := strings.Fields(out)
	if code != 0 || len(f) < 2 {
		return "", false, errors.New("the SSH key could not be read: " + lastLine(errText, "ssh-keygen failed"))
	}
	d.Values["SSH_IDENTITY"] = key
	return f[0] + " " + f[1] + " openpanel-backups", changed, nil
}

// installScript adds the key over sftp, storage servers often have no shell. Arguments: host, user, port, public key. The password comes on stdin and stays in memory
const installScript = `
IFS= read -r OP_PASS; export OP_PASS
printf '#!/bin/sh\nprintf "%%s\\n" "$OP_PASS"\n' > /tmp/askpass && chmod 700 /tmp/askpass
export SSH_ASKPASS=/tmp/askpass SSH_ASKPASS_REQUIRE=force
host=$1 user=$2 port=$3 key=$4
with_pass() {
	sftp -q ` + sshCommon + ` -o BatchMode=no -o PubkeyAuthentication=no -o PreferredAuthentications=password,keyboard-interactive -o NumberOfPasswordPrompts=1 \
		-P "$port" -b - -- "$user@$host"
}
list=$(printf '%s\n' '-mkdir .ssh' 'ls -1a .ssh' | with_pass) || exit 10
new=1; : > /tmp/keys
if printf '%s\n' "$list" | grep -q 'authorized_keys$'; then
	new=0
	printf '%s\n' 'get .ssh/authorized_keys /tmp/keys' | with_pass >/dev/null || exit 11
fi
blob=$(printf '%s' "$key" | cut -d' ' -f2)
if ! grep -qF "$blob" /tmp/keys; then
	[ -s /tmp/keys ] && [ -n "$(tail -c1 /tmp/keys)" ] && echo >> /tmp/keys
	printf '%s\n' "$key" >> /tmp/keys
	{
		echo 'put /tmp/keys .ssh/authorized_keys'
		[ $new = 1 ] && printf '%s\n' '-chmod 600 .ssh/authorized_keys' '-chmod 700 .ssh'
	} | with_pass >/dev/null || exit 12
fi
unset OP_PASS SSH_ASKPASS SSH_ASKPASS_REQUIRE
echo pwd | sftp -q ` + sshWithKey + ` -P "$port" -b - -- "$user@$host" >/dev/null || exit 13
`

// SSHInstall logs in with a password once, adds the public key and checks that the key is enough from then on
func (c *Config) SSHInstall(password string) (changed bool, err error) {
	if password == "" || strings.ContainsAny(password, "\x00\r\n") {
		return false, errors.New("the password is empty or has a line break")
	}
	if c.Destination.Type != "ssh" {
		return false, errors.New("save the SFTP server in the settings first")
	}
	srv, err := c.Destination.sshServer()
	if err != nil {
		return false, err
	}
	hosts, err := c.pins()
	if err != nil {
		return false, err
	}
	public, changed, err := c.SSHKey()
	if err != nil {
		return false, err
	}
	host := srv.host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	_, errText, code := sshTool(hosts, map[string]string{"id": c.Destination.Values["SSH_IDENTITY"], "known_hosts": srv.knownHosts}, password+"\n", installScript, host, srv.user, srv.port, public)
	if code == 0 {
		return changed, nil
	}
	errText = strings.ReplaceAll(errText, password, Mask)
	why := lastLine(errText, "the connection failed")
	if m := sshReason.FindString(errText); m != "" {
		why = m
	}
	switch code {
	case 10:
		return changed, errors.New("could not log in with the password: " + why)
	case 13:
		return changed, errors.New("the key was added but the server doesn't take it: " + why)
	}
	return changed, errors.New("the key could not be added: " + why)
}

// sftp adds "Connection closed" after the line that says why
var sshReason = regexp.MustCompile(`(?m)^.*(?:Permission denied|verification failed|refused|timed out).*$`)

var sshSaid = regexp.MustCompile(`(?m)^subprocess ssh: (.+)$`)

// sshError is what ssh said, restic itself only knows that the connection ended
func sshError(s string) string {
	m := sshSaid.FindAllStringSubmatch(s, -1)
	for _, l := range slices.Backward(m) {
		if t := strings.TrimSpace(l[1]); t != "" && !strings.HasPrefix(t, "@") {
			return t
		}
	}
	return ""
}
