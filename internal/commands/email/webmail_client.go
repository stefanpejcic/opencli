// ##############################################################################
// Script Name: internal/commands/email/webmail_client.go
// Description: Switch the webmail client users get between Roundcube and Golub.
// Usage: opencli email-webmail client [roundcube|golub]
// Author: Stefan Pejcic
// Created: 27.11.2026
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

package email

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"opencli/internal/conf"
	"opencli/internal/podman"
	"opencli/internal/sh"
	wm "opencli/internal/webmail"
)

var (
	golubEnvFile = mailDir + "/golub.env"
	golubSSOKey  = "/etc/openpanel/openpanel/golub_sso.key"
	dovecotKey   = "/etc/openpanel/openpanel/dovecot_master.key"
	brandAppsEnv = "/etc/openpanel/openpanel/brand-apps/brand.env"
	webmailYML   = srvCompose
)

// the panel logs into dovecot as <email>*openpanel for both clients
const dovecotMasterUser = "openpanel"

func wmClient(args []string) int {
	if len(args) == 0 {
		fmt.Println(wm.Service())
		return 0
	}
	to := args[0]
	if to != "roundcube" && to != "golub" {
		fmt.Println("Error: webmail client must be roundcube or golub.")
		return 1
	}
	if !conf.IsFile(srvCompose) {
		fmt.Println("Error: Mail server is not installed.")
		return 1
	}
	if to == "golub" {
		if !strings.Contains(conf.Read(srvCompose), "\n  golub:") {
			fmt.Printf("Error: %s has no golub service, run: opencli update\n", srvCompose)
			return 1
		}
		if err := golubWriteEnv(); err != nil {
			fmt.Printf("Error: %v\n", err)
			return 1
		}
		golubSyncRoundcube(srvCompose)
	}
	from := "golub"
	if to == "golub" {
		from = "roundcube"
	}

	// downloaded first, webmail is down only for the switch itself and stays as it is without internet
	if err := pullWebmail(to); err != nil {
		fmt.Printf("Error: %v. The webmail client was not changed.\n", err)
		return 1
	}

	was := wm.Service()
	// both listen on 8080, so the old one has to be gone first; plain podman, compose down and --force-recreate would take the mailserver with them
	sh.C("podman", "stop", "-t", "10", "openadmin_"+from).Quiet().Run()
	if err := keepRoundcubeDB(); err != nil {
		// removing roundcube now would lose its contacts and settings
		sh.C("podman", "start", "openadmin_"+from).Quiet().Run()
		fmt.Printf("Error: %v. The webmail client was not changed.\n", err)
		return 1
	}
	setWebmailClient(to)
	podman.ForceRemove("openadmin_" + from)
	podman.ForceRemove("openadmin_" + to)
	if !startWebmail(to) {
		podman.ForceRemove("openadmin_" + to)
		setWebmailClient(was)
		if was != to && startWebmail(was) {
			fmt.Printf("Error: %s did not start, so users still have %s. Try again with: opencli email-webmail client %s\n", to, was, to)
			return 1
		}
		fmt.Printf("Error: %s did not start, check: cd %s && podman-compose up -d --no-deps %s\n", to, mailDir, was)
		return 1
	}
	srvService("remove", wm.Name(from), "docker", "openadmin_"+from)
	srvService("add", wm.Name(to), "docker", "openadmin_"+to)
	fmt.Printf("Webmail client is now %s.\n", to)
	return 0
}

// startWebmail creates the client's container and is true when it runs and stays up, restart: always hides one that quits right away
func startWebmail(name string) bool {
	// a stopped mailserver has to come up with it
	up := []string{"up", "-d", name}
	if podman.IsRunning(container) {
		up = []string{"up", "-d", "--no-deps", name}
		if wrapper, err := podmanWithoutHashes(); err == nil {
			defer os.Remove(wrapper)
			up = append([]string{"--podman-path", wrapper}, up...)
		}
	}
	if sh.C("podman-compose", up...).Dir(mailDir).Timeout(180*time.Second).Quiet().Run() != nil || !waitRunning("openadmin_"+name, 30*time.Second) {
		return false
	}
	time.Sleep(3 * time.Second)
	restarts, err := sh.C("podman", "inspect", "-f", "{{.RestartCount}}", "openadmin_"+name).Out()
	return err == nil && strings.TrimSpace(restarts) == "0" && podman.IsRunning("openadmin_"+name)
}

// podmanWithoutHashes keeps the mailserver running: podman-compose 1.3 ignores --no-deps and recreates it after any change in the file, without hashes it sees no change
func podmanWithoutHashes() (string, error) {
	f, err := os.CreateTemp("/root", ".podman-")
	if err != nil {
		return "", err
	}
	_, err = f.WriteString("#!/bin/sh\n[ \"$1\" = ps ] && case \"$*\" in *config-hash*) exit 0;; esac\nexec podman \"$@\"\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o700)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return f.Name(), err
}

func waitRunning(name string, max time.Duration) bool {
	for end := time.Now().Add(max); time.Now().Before(end); time.Sleep(time.Second) {
		if podman.IsRunning(name) {
			return true
		}
	}
	return false
}

// pullWebmail downloads the client's image when the server doesn't have it yet
func pullWebmail(name string) error {
	image := composeImage(conf.Read(srvCompose), name)
	if image == "" || sh.C("podman", "image", "exists", image).Quiet().OK() {
		return nil
	}
	fmt.Printf("Downloading %s...\n", image)
	if sh.C("podman", "pull", "-q", image).Timeout(10*time.Minute).Quiet().Run() != nil {
		return fmt.Errorf("%s could not be downloaded", image)
	}
	return nil
}

// composeImage is the image: line of a service, "" when it has none or a variable in it
func composeImage(text, service string) string {
	in := false
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") && !strings.HasPrefix(t, "#") && t != "":
			in = strings.TrimSpace(strings.SplitN(t, "#", 2)[0]) == service+":"
		case in && strings.HasPrefix(t, "image:"):
			f := strings.Fields(strings.TrimPrefix(t, "image:"))
			if len(f) == 0 || strings.Contains(f[0], "$") {
				return ""
			}
			name := strings.Trim(f[0], `"'`)
			// without a registry podman asks which one
			if host, _, ok := strings.Cut(name, "/"); ok && !strings.ContainsAny(host, ".:") && host != "localhost" {
				name = "docker.io/" + name
			}
			return name
		}
	}
	return ""
}

func setWebmailClient(name string) {
	if srvHasLine(srvEnv, "WEBMAIL_CLIENT=") {
		srvSedLine(srvEnv, "WEBMAIL_CLIENT", name, false)
		return
	}
	srvAppend(srvEnv, "WEBMAIL_CLIENT="+name)
}

// golubSyncRoundcube copies roundcube's hostname, TLS and IP pin to golub, left on mailserver without TLS it can't log in once dovecot has a cert (#1421), only factory values are changed
func golubSyncRoundcube(file string) {
	text := conf.Read(file)
	val := func(key string) string {
		for _, l := range strings.Split(text, "\n") {
			if j := strings.Index(l, key+"="); j >= 0 {
				return strings.Trim(strings.TrimSpace(l[j+len(key)+1:]), `"'`)
			}
		}
		return ""
	}
	host, ok := strings.CutPrefix(val("ROUNDCUBEMAIL_DEFAULT_HOST"), "ssl://")
	if !ok || host == "" || val("GOLUB_IMAP_HOST") != "mailserver" || val("GOLUB_IMAP_TLS") != "none" ||
		val("GOLUB_SMTP_HOST") != "mailserver" || val("GOLUB_SMTP_TLS") != "none" {
		return
	}
	srvSedKey(file, "GOLUB_IMAP_HOST", host)
	srvSedKey(file, "GOLUB_SMTP_HOST", host)
	srvSedKey(file, "GOLUB_IMAP_TLS", "implicit")
	srvSedKey(file, "GOLUB_SMTP_TLS", "implicit")
	// the pin opencli domain wrote under roundcube, copied under golub when it has none
	conf.SedFile(file, func(lines []string) []string {
		var pin []string
		for i, l := range lines {
			if strings.HasSuffix(l, "extra_hosts: # opencli domain") && i+1 < len(lines) {
				pin = lines[i : i+2]
				break
			}
		}
		if pin == nil {
			return lines
		}
		var out []string
		for i, l := range lines {
			out = append(out, l)
			if strings.Contains(l, "container_name: openadmin_golub") && (i+1 >= len(lines) || !strings.Contains(lines[i+1], "extra_hosts:")) {
				out = append(out, pin...)
			}
		}
		return out
	})
	fmt.Printf("Golub connects to %s with TLS, like Roundcube.\n", host)
}

// golubWriteEnv is golubEnv with the master login set up in a mail server that already runs
func golubWriteEnv() error {
	master, err := golubEnv()
	if err == nil && !ensureDovecotMaster(master) {
		fmt.Println("Warning: could not set the dovecot master user, logging in from OpenPanel will not work until the mailserver is running.")
	}
	return err
}

// golubEnv keeps the session key so users stay logged in, and refreshes the rest on every switch
func golubEnv() (string, error) {
	sso, err := keyFile(golubSSOKey)
	if err != nil {
		return "", fmt.Errorf("SSO key %s: %w", golubSSOKey, err)
	}
	master, err := keyFile(dovecotKey)
	if err != nil {
		return "", fmt.Errorf("dovecot master key %s: %w", dovecotKey, err)
	}
	secret, _ := conf.Raw(golubEnvFile, "GOLUB_SECRET_KEY")
	if strings.TrimSpace(secret) == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		secret = base64.StdEncoding.EncodeToString(b)
	}
	content := "GOLUB_SECRET_KEY=" + strings.TrimSpace(secret) + "\n" +
		"GOLUB_SSO_SECRET=" + sso + "\n" +
		"GOLUB_MASTER_USER=" + dovecotMasterUser + "\n" +
		"GOLUB_MASTER_PASSWORD=" + master + "\n" + golubBrand()
	tmp := golubEnvFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return "", err
	}
	return master, os.Rename(tmp, golubEnvFile)
}

// golubBrand is the name, logos and icon from Settings > OpenPanel > Branding, OpenAdmin keeps them in brand-apps.
// Golub doesn't start when it can't read a logo, so a logo needs the mount in compose.yml and the file
func golubBrand() string {
	out := ""
	if !conf.IsFile(brandAppsEnv) {
		// written by hand, kept
		for _, l := range conf.Lines(golubEnvFile) {
			if strings.HasPrefix(l, "GOLUB_BRAND_") {
				out += l + "\n"
			}
		}
		return out
	}
	if v, _ := conf.Raw(golubEnvFile, "GOLUB_BRAND_ACCENT"); v != "" {
		out += "GOLUB_BRAND_ACCENT=" + v + "\n"
	}
	if v, _ := conf.Raw(brandAppsEnv, "NAME"); v != "" {
		out += "GOLUB_BRAND_NAME=" + v + "\n"
	}
	if !strings.Contains(conf.Read(webmailYML), "/brand-apps:/brand") {
		return out
	}
	logo := false
	for _, k := range []string{"LOGO", "LOGO_DARK", "ICON"} {
		v, _ := conf.Raw(brandAppsEnv, k)
		if v == "" || !conf.IsFile(filepath.Join(filepath.Dir(brandAppsEnv), filepath.Base(v))) || (k == "LOGO_DARK" && !logo) {
			continue
		}
		logo = logo || k == "LOGO"
		out += "GOLUB_BRAND_" + k + "=" + v + "\n"
	}
	return out
}

// KeyFile is keyFile for panel-svc, which hands the panel tokens made with these keys instead of the keys
func KeyFile(path string) (string, error) { return keyFile(path) }

// GolubSSOKey and DovecotKey are the keys panel-svc signs and logs in with, only root reads them
func GolubSSOKey() string { return golubSSOKey }
func DovecotKey() string  { return dovecotKey }

// keyFile reads a random hex key, making it on first use; O_EXCL so a racing panel can't write a different one
func keyFile(path string) (string, error) {
	if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) != "" {
		return strings.TrimSpace(string(b)), nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	key := hex.EncodeToString(buf)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, os.ErrExist) {
		b, rerr := os.ReadFile(path)
		return strings.TrimSpace(string(b)), rerr
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	_, err = f.WriteString(key)
	return key, err
}

// writeDovecotMaster adds the master user before the first start, the mail server reads the file once and then waits for a mailbox
func writeDovecotMaster(file, pass string) error {
	if strings.Contains("\n"+conf.Read(file), "\n"+dovecotMasterUser+"|") {
		return nil
	}
	hash, err := sh.C("openssl", "passwd", "-6", "-stdin").Stdin(pass + "\n").Out()
	if err != nil {
		return err
	}
	if !strings.HasPrefix(hash, "$6$") {
		return errors.New("openssl made no SHA-512 hash")
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	_, err = f.WriteString(dovecotMasterUser + "|{SHA512-CRYPT}" + strings.TrimSpace(hash) + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// ensureDovecotMaster is what the panel does on startup, needed here when the key was just made
func ensureDovecotMaster(pass string) bool {
	if !podman.IsRunning(container) {
		return false
	}
	out, err := sh.C("podman", "exec", container, "setup", "dovecot-master", "list").Out()
	exists := err == nil && strings.Contains(out, dovecotMasterUser)
	check := `h=$(grep "^` + dovecotMasterUser + `|" /tmp/docker-mailserver/dovecot-masters.cf | cut -d"|" -f2-); [ -n "$h" ] && doveadm pw -t "$h" -p "$1" >/dev/null 2>&1`
	if exists && sh.C("podman", "exec", container, "sh", "-c", check, "sh", pass).Quiet().OK() {
		// dovecot misses one that was added before the first mailbox, a changed checksum makes the mail server load it
		sh.C("podman", "exec", container, "sh", "-c", `grep -q "^`+dovecotMasterUser+`:" /etc/dovecot/masterdb || `+strings.Replace(suForceReload, "postfix-accounts", "dovecot-masters", 1)).Quiet().Run()
		return true
	}
	action := "add"
	if exists {
		action = "update"
	}
	return sh.C("podman", "exec", container, "setup", "dovecot-master", action, dovecotMasterUser, pass).Quiet().OK()
}
