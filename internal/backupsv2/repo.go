// ##############################################################################
// Script Name: internal/backupsv2/repo.go
// Description: Turns a backup destination into a restic repository, over rclone where restic has no support of its own.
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
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
)

// Repo is where restic keeps one account's backups. Env has the passwords, they must never end up in arguments
type Repo struct {
	URL   string
	Env   map[string]string
	Args  []string
	Files map[string]string // content by name, mounted as /secrets
	Local string            // folder on this server mounted as /dest
}

// all v2 backups sit in this folder, next to the old archives
const repoFolder = "backups-v2"

var (
	dirRe       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	azureNameRe = regexp.MustCompile(`\{\{\s*\.AccountName\s*\}\}`)
)

// Repo builds the repository for one account folder
func (s Destination) Repo(dir string) (Repo, error) {
	if !dirRe.MatchString(dir) {
		return Repo{}, fmt.Errorf("invalid backup folder name %q", dir)
	}
	sub := repoFolder + "/" + dir
	switch s.Type {
	case "s3":
		return s.s3Repo(sub)
	case "azure":
		return s.azureRepo(sub)
	case "webdav":
		return s.webdavRepo(sub)
	case "ssh":
		return s.sshRepo(sub)
	case "dropbox":
		return s.dropboxRepo(sub)
	case "local":
		if err := s.need("LOCAL_PATH"); err != nil {
			return Repo{}, err
		}
		return Repo{URL: "/dest/" + sub, Local: s.Values["LOCAL_PATH"]}, nil
	case "b2":
		if err := s.need("B2_BUCKET", "B2_ACCOUNT_ID", "B2_ACCOUNT_KEY"); err != nil {
			return Repo{}, err
		}
		return Repo{URL: "b2:" + s.Values["B2_BUCKET"] + ":" + path.Join(strings.Trim(s.Values["B2_PATH"], "/"), sub),
			Env: map[string]string{"B2_ACCOUNT_ID": s.Values["B2_ACCOUNT_ID"], "B2_ACCOUNT_KEY": s.Values["B2_ACCOUNT_KEY"]}}, nil
	case "gcs":
		return s.gcsRepo(sub)
	}
	return Repo{}, ErrNoDestination
}

func (s Destination) on(key string) bool { v := s.Values[key]; return v == "true" || v == "1" }

// need returns the first of the keys that has no value
func (s Destination) need(keys ...string) error {
	for _, k := range keys {
		if s.Values[k] == "" {
			return errors.New(k + " is not set")
		}
	}
	return nil
}

func (s Destination) s3Repo(sub string) (Repo, error) {
	v := s.Values
	if v["AWS_IAM_ROLE_ENDPOINT"] != "" {
		return Repo{}, errors.New("AWS_IAM_ROLE_ENDPOINT is not supported, use an access key")
	}
	if err := s.need("AWS_S3_BUCKET_NAME", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"); err != nil {
		return Repo{}, err
	}
	endpoint, proto := v["AWS_ENDPOINT"], "https"
	if endpoint == "" {
		endpoint = "s3.amazonaws.com"
	}
	if v["AWS_ENDPOINT_PROTO"] == "http" {
		proto = "http"
	}
	r := Repo{
		URL: "s3:" + proto + "://" + path.Join(endpoint, v["AWS_S3_BUCKET_NAME"], strings.Trim(v["AWS_S3_PATH"], "/"), sub),
		Env: map[string]string{"AWS_ACCESS_KEY_ID": v["AWS_ACCESS_KEY_ID"], "AWS_SECRET_ACCESS_KEY": v["AWS_SECRET_ACCESS_KEY"]},
	}
	switch c := strings.ToUpper(v["AWS_STORAGE_CLASS"]); c {
	case "":
	case "STANDARD", "STANDARD_IA", "ONEZONE_IA", "INTELLIGENT_TIERING", "REDUCED_REDUNDANCY":
		r.Args = append(r.Args, "-o", "s3.storage-class="+c)
	default:
		// an archived object can't be read right away and every backup reads some
		return Repo{}, fmt.Errorf("storage class %s can't be used for incremental backups, pick STANDARD or STANDARD_IA", c)
	}
	if s.on("AWS_ENDPOINT_INSECURE") {
		r.Args = append(r.Args, "--insecure-tls")
	}
	if ca := v["AWS_ENDPOINT_CA_CERT"]; ca != "" {
		ca = strings.ReplaceAll(ca, `\n`, "\n")
		if b, _ := pem.Decode([]byte(ca)); b == nil {
			return Repo{}, errors.New("AWS_ENDPOINT_CA_CERT has to be the certificate itself, not a path")
		}
		r.Files = map[string]string{"ca.pem": ca}
		r.Args = append(r.Args, "--cacert", "/secrets/ca.pem")
	}
	return r, nil
}

func (s Destination) azureRepo(sub string) (Repo, error) {
	v := s.Values
	name, key, suffix := v["AZURE_STORAGE_ACCOUNT_NAME"], v["AZURE_STORAGE_PRIMARY_ACCOUNT_KEY"], ""
	if c := v["AZURE_STORAGE_CONNECTION_STRING"]; c != "" {
		name, key = "", ""
		for _, part := range strings.Split(c, ";") {
			k, val, _ := strings.Cut(part, "=")
			switch k {
			case "AccountName":
				name = val
			case "AccountKey":
				key = val
			case "EndpointSuffix":
				suffix = val
			case "BlobEndpoint":
				return Repo{}, errors.New("a connection string with BlobEndpoint is not supported, use the account name and key")
			}
		}
	} else if e := azureNameRe.ReplaceAllLiteralString(v["AZURE_STORAGE_ENDPOINT"], name); e != "" {
		u, err := url.Parse(e)
		rest, ok := "", false
		if err == nil {
			rest, ok = strings.CutPrefix(u.Host, name+".blob.")
		}
		if !ok || u.Scheme != "https" || strings.Trim(u.Path, "/") != "" {
			return Repo{}, fmt.Errorf("AZURE_STORAGE_ENDPOINT %s is not supported", e)
		}
		suffix = rest
	}
	if err := s.need("AZURE_STORAGE_CONTAINER_NAME"); err != nil {
		return Repo{}, err
	}
	if name == "" || key == "" {
		return Repo{}, errors.New("the Azure account name or key is not set")
	}
	r := Repo{URL: "azure:" + v["AZURE_STORAGE_CONTAINER_NAME"] + ":/" + sub, Env: map[string]string{"AZURE_ACCOUNT_NAME": name, "AZURE_ACCOUNT_KEY": key}}
	if suffix != "" && suffix != "core.windows.net" {
		r.Env["AZURE_ENDPOINT_SUFFIX"] = suffix
	}
	switch t := v["AZURE_STORAGE_ACCESS_TIER"]; strings.ToLower(t) {
	case "":
	case "hot", "cool", "cold":
		r.Args = append(r.Args, "-o", "azure.access-tier="+strings.ToUpper(t[:1])+strings.ToLower(t[1:]))
	default:
		return Repo{}, fmt.Errorf("access tier %s can't be used for incremental backups, pick Hot, Cool or Cold", t)
	}
	return r, nil
}

func (s Destination) gcsRepo(sub string) (Repo, error) {
	if err := s.need("GCS_BUCKET", "GCS_CREDENTIALS"); err != nil {
		return Repo{}, err
	}
	var k struct {
		Type     string `json:"type"`
		TokenURI string `json:"token_uri"`
		Project  string `json:"project_id"`
	}
	// the other kinds of credentials can name a command to run or any address to ask for a token
	if json.Unmarshal([]byte(s.Values["GCS_CREDENTIALS"]), &k) != nil || k.Type != "service_account" || k.TokenURI != "https://oauth2.googleapis.com/token" {
		return Repo{}, errors.New("GCS_CREDENTIALS has to be the JSON key of a service account")
	}
	return Repo{URL: "gs:" + s.Values["GCS_BUCKET"] + ":/" + path.Join(strings.Trim(s.Values["GCS_PATH"], "/"), sub),
		Env:   map[string]string{"GOOGLE_PROJECT_ID": k.Project, "GOOGLE_APPLICATION_CREDENTIALS": "/secrets/gcs.json"},
		Files: map[string]string{"gcs.json": s.Values["GCS_CREDENTIALS"]}}, nil
}

// rcloneRepo defines the remote over env, so there is no rclone.conf with passwords to clean up
func rcloneRepo(kind, dir string, opts map[string]string) Repo {
	r := Repo{URL: "rclone:dest:" + dir, Env: map[string]string{"RCLONE_CONFIG_DEST_TYPE": kind, "RCLONE_CONFIG": "/dev/null"}}
	for k, v := range opts {
		if v != "" {
			r.Env["RCLONE_CONFIG_DEST_"+strings.ToUpper(k)] = v
		}
	}
	return r
}

func (s Destination) webdavRepo(sub string) (Repo, error) {
	v := s.Values
	if u, err := url.Parse(v["WEBDAV_URL"]); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Repo{}, errors.New("WEBDAV_URL is not a valid address")
	}
	pass, err := obscure(v["WEBDAV_PASSWORD"])
	if err != nil {
		return Repo{}, err
	}
	r := rcloneRepo("webdav", path.Join(strings.Trim(v["WEBDAV_PATH"], "/"), sub), map[string]string{
		"url": v["WEBDAV_URL"], "vendor": "other", "user": v["WEBDAV_USERNAME"], "pass": pass,
	})
	if s.on("WEBDAV_URL_INSECURE") {
		r.Env["RCLONE_NO_CHECK_CERTIFICATE"] = "true"
	}
	return r, nil
}

func (s Destination) dropboxRepo(sub string) (Repo, error) {
	v := s.Values
	if err := s.need("DROPBOX_APP_KEY", "DROPBOX_APP_SECRET", "DROPBOX_REFRESH_TOKEN"); err != nil {
		return Repo{}, err
	}
	// already expired, so rclone gets a fresh one with the refresh token
	token, err := json.Marshal(map[string]string{"access_token": "-", "token_type": "bearer", "refresh_token": v["DROPBOX_REFRESH_TOKEN"], "expiry": "2000-01-01T00:00:00Z"})
	if err != nil {
		return Repo{}, err
	}
	return rcloneRepo("dropbox", path.Join(strings.Trim(strings.TrimSpace(v["DROPBOX_REMOTE_PATH"]), "/"), sub), map[string]string{
		"client_id": v["DROPBOX_APP_KEY"], "client_secret": v["DROPBOX_APP_SECRET"], "token": string(token),
	}), nil
}

// rclone's own fixed key, it only hides a password from a glance and isn't a secret
var rcloneKey = []byte{
	0x9c, 0x93, 0x5b, 0x48, 0x73, 0x0a, 0x55, 0x4d, 0x6b, 0xfd, 0x7c, 0x63, 0xc8, 0x86, 0xa9, 0x2b,
	0xd3, 0x90, 0x19, 0x8e, 0xb8, 0x12, 0x8a, 0xfb, 0xf4, 0xde, 0x16, 0x2b, 0x8b, 0x95, 0xf6, 0x38,
}

// obscure is `rclone obscure`, rclone takes passwords only in this form
func obscure(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	block, err := aes.NewCipher(rcloneKey)
	if err != nil {
		return "", err
	}
	out := make([]byte, aes.BlockSize+len(s))
	if _, err := rand.Read(out[:aes.BlockSize]); err != nil {
		return "", err
	}
	cipher.NewCTR(block, out[:aes.BlockSize]).XORKeyStream(out[aes.BlockSize:], []byte(s))
	return base64.RawURLEncoding.EncodeToString(out), nil
}
