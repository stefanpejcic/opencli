// ##############################################################################
// Script Name: internal/backupsv2/config.go
// Description: Settings of Backups v2, one file for the admin and one per reseller.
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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Dir is where the settings live, a var for tests
var Dir = "/etc/openpanel/backups/v2"

// Mask stands for a secret that is set, sent back it keeps the saved one
const Mask = "********"

type Destination struct {
	Type   string            `json:"type"`
	Values map[string]string `json:"values"`
}

type Retention struct {
	Mode    string `json:"mode"` // all, days, last or buckets
	Days    int    `json:"days"`
	Last    int    `json:"last"`
	Hourly  int    `json:"hourly"`
	Daily   int    `json:"daily"`
	Weekly  int    `json:"weekly"`
	Monthly int    `json:"monthly"`
	Yearly  int    `json:"yearly"`
}

type Include struct {
	Files     bool `json:"files"`
	Databases bool `json:"databases"`
	Emails    bool `json:"emails"`
	DNS       bool `json:"dns"`
	Vhosts    bool `json:"vhosts"`
	Crons     bool `json:"crons"`
}

var errNothing = errors.New("choose at least one thing to back up")

// Missing is what these backups leave out, in words for the administrator
func (i Include) Missing() []string {
	var out []string
	for _, x := range []struct {
		on   bool
		name string
	}{{i.Files, "files"}, {i.Databases, "databases"}, {i.Emails, "emails"}, {i.DNS, "DNS zones"}, {i.Vhosts, "web server settings"}, {i.Crons, "cron jobs"}} {
		if !x.on {
			out = append(out, x.name)
		}
	}
	return out
}

type Prune struct {
	EveryDays        int `json:"every_days"`
	MaxUnusedPercent int `json:"max_unused_percent"`
}

type Check struct {
	EveryDays   int `json:"every_days"`
	ReadPercent int `json:"read_percent"`
}

type Limits struct {
	UploadKiB   int    `json:"upload_kib"`
	DownloadKiB int    `json:"download_kib"`
	CPU         string `json:"cpu"`
	Memory      string `json:"memory"`
	Parallel    int    `json:"parallel"`
	LowPriority bool   `json:"low_priority"`
}

type Notify struct {
	URLs  []string `json:"urls"`
	Level string   `json:"level"`
}

type Config struct {
	Enabled         bool        `json:"enabled"`
	Destination     Destination `json:"destination"`
	Schedule        string      `json:"schedule"`
	Retention       Retention   `json:"retention"`
	Include         Include     `json:"include"`
	Exclude         []string    `json:"exclude"`
	IExclude        []string    `json:"iexclude"`
	ExcludeRegexp   string      `json:"exclude_regexp"`
	SkipIfUnchanged bool        `json:"skip_if_unchanged"`
	Prune           Prune       `json:"prune"`
	Check           Check       `json:"check"`
	Limits          Limits      `json:"limits"`
	Notify          Notify      `json:"notify"`
	// Needs is what is missing before the destination can work, ssh_key for SFTP
	Needs []string `json:"needs"`

	reseller string
	// moved is a destination that came with an account from another server
	moved bool
}

// Source says whose settings these are
func (c Config) Source() string {
	if c.reseller != "" {
		return "reseller"
	}
	return "admin"
}

// target is a fingerprint of where backups go, without the passwords
func (c Config) target(folder string) string {
	v := map[string]string{"type": c.Destination.Type, "folder": folder}
	for k, s := range c.Destination.Values {
		if !secretKeys[k] {
			v[k] = s
		}
	}
	b, _ := json.Marshal(v)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// For is the settings an account of this owner is backed up with, its reseller's own when they are on and the admin's otherwise
func For(owner string) (Config, bool, error) {
	if owner != "" {
		if c, ok, err := LoadConfig(owner); err != nil || (ok && c.Enabled) {
			return c, err == nil, err
		}
	}
	c, ok, err := LoadConfig("")
	return c, ok && err == nil && c.Destination.Type != "", err
}

// ForReading is where the account's existing backups are, they stay with the settings they were made with
func ForReading(ctx, owner string) (Config, bool, error) {
	from := ""
	switch LoadState(ctx).Source {
	case "kit":
		if c, ok := movedConfig(ctx); ok {
			return c, true, nil
		}
		return For(owner)
	case "reseller":
		from = owner
	case "admin":
	default:
		return ForAccount(ctx, owner)
	}
	c, ok, err := LoadConfig(from)
	if err != nil || (ok && c.Destination.Type != "") {
		return c, err == nil, err
	}
	return For(owner)
}

// Defaults is what a server that never saved anything shows
func Defaults() Config {
	return Config{
		Destination: Destination{Values: map[string]string{}},
		Schedule:    "0 3 * * *",
		Retention:   Retention{Mode: "days", Days: 14, Last: 7, Daily: 7, Weekly: 4, Monthly: 6},
		Include:     Include{true, true, true, true, true, true},
		Exclude:     []string{}, IExclude: []string{},
		Prune:  Prune{7, 10},
		Check:  Check{7, 5},
		Limits: Limits{CPU: "1.0", Memory: "1g", LowPriority: true},
		Notify: Notify{URLs: []string{}, Level: "error"},
		Needs:  []string{},
	}
}

// destKeys is every value a destination takes, anything else is refused
var destKeys = map[string][]string{
	"s3":      {"AWS_S3_BUCKET_NAME", "AWS_S3_PATH", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_ENDPOINT", "AWS_ENDPOINT_PROTO", "AWS_ENDPOINT_INSECURE", "AWS_ENDPOINT_CA_CERT", "AWS_STORAGE_CLASS"},
	"webdav":  {"WEBDAV_URL", "WEBDAV_PATH", "WEBDAV_USERNAME", "WEBDAV_PASSWORD", "WEBDAV_URL_INSECURE"},
	"ssh":     {"SSH_HOST_NAME", "SSH_PORT", "SSH_REMOTE_PATH", "SSH_USER", "SSH_IDENTITY", "SSH_HOST_PUBLIC_KEY"},
	"azure":   {"AZURE_STORAGE_ACCOUNT_NAME", "AZURE_STORAGE_PRIMARY_ACCOUNT_KEY", "AZURE_STORAGE_CONNECTION_STRING", "AZURE_STORAGE_CONTAINER_NAME", "AZURE_STORAGE_ENDPOINT", "AZURE_STORAGE_ACCESS_TIER"},
	"dropbox": {"DROPBOX_REMOTE_PATH", "DROPBOX_APP_KEY", "DROPBOX_APP_SECRET", "DROPBOX_REFRESH_TOKEN"},
	"local":   {"LOCAL_PATH"},
	"b2":      {"B2_BUCKET", "B2_PATH", "B2_ACCOUNT_ID", "B2_ACCOUNT_KEY"},
	"gcs":     {"GCS_BUCKET", "GCS_PATH", "GCS_CREDENTIALS"},
}

var secretKeys = map[string]bool{
	"AWS_SECRET_ACCESS_KEY": true, "WEBDAV_PASSWORD": true, "SSH_IDENTITY": true,
	"AZURE_STORAGE_PRIMARY_ACCOUNT_KEY": true, "AZURE_STORAGE_CONNECTION_STRING": true, "DROPBOX_APP_SECRET": true, "DROPBOX_REFRESH_TOKEN": true,
	"B2_ACCOUNT_KEY": true, "GCS_CREDENTIALS": true,
}

func configPath(reseller string) (string, error) {
	if reseller == "" {
		return Dir + "/admin.json", nil
	}
	if !dirRe.MatchString(reseller) {
		return "", fmt.Errorf("invalid reseller name %q", reseller)
	}
	return Dir + "/resellers/" + reseller + ".json", nil
}

// LoadConfig reads the admin's settings or a reseller's, ok is false when they were never saved
func LoadConfig(reseller string) (c Config, ok bool, err error) {
	c = Defaults()
	c.reseller = reseller
	p, err := configPath(reseller)
	if err != nil {
		return c, false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return c, false, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil {
		return c, false, fmt.Errorf("could not read the backup settings: %w", err)
	}
	return c, true, nil
}

// DecodeConfig reads settings sent by a form, masked secrets are taken from old
func DecodeConfig(data []byte, reseller string, old Config) (Config, error) {
	c := Defaults()
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, fmt.Errorf("the settings are not valid: %w", err)
	}
	c.reseller = reseller
	if c.Destination.Values == nil {
		c.Destination.Values = map[string]string{}
	}
	for k, v := range c.Destination.Values {
		if v != Mask {
			continue
		}
		if old.Destination.Type != c.Destination.Type || old.Destination.Values[k] == "" {
			return c, fmt.Errorf("%s has to be entered again", k)
		}
		c.Destination.Values[k] = old.Destination.Values[k]
	}
	if _, sent := c.Destination.Values["SSH_IDENTITY"]; !sent && c.Destination.Type == "ssh" && old.Destination.Type == "ssh" && old.Destination.Values["SSH_IDENTITY"] != "" {
		// a form that doesn't know about the key must not lose it
		c.Destination.Values["SSH_IDENTITY"] = old.Destination.Values["SSH_IDENTITY"]
	}
	c.Needs = c.Destination.needs()
	for i, u := range c.Notify.URLs {
		if !strings.HasSuffix(u, Mask) {
			continue
		}
		if i >= len(old.Notify.URLs) || maskURL(old.Notify.URLs[i]) != u {
			return c, errors.New("a notification address has to be entered again")
		}
		c.Notify.URLs[i] = old.Notify.URLs[i]
	}
	return c, c.Validate()
}

func maskURL(u string) string {
	scheme, _, _ := strings.Cut(u, "://")
	return scheme + "://" + Mask
}

// Masked is the copy that may leave the server's files
func (c Config) Masked() Config {
	v := map[string]string{}
	for k, s := range c.Destination.Values {
		if secretKeys[k] && s != "" {
			s = Mask
		}
		v[k] = s
	}
	c.Destination.Values = v
	urls := make([]string, len(c.Notify.URLs))
	for i, u := range c.Notify.URLs {
		urls[i] = maskURL(u)
	}
	c.Notify.URLs = urls
	return c
}

var (
	cpuRe    = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,2})?$`)
	memoryRe = regexp.MustCompile(`^[1-9][0-9]{0,6}[mMgG]$`)
	localNot = regexp.MustCompile(`^/(home|etc|proc|sys|dev|usr|boot|run|bin|sbin|lib|lib64|root|tmp|var/(mail|lib|log|run|tmp))(/|$)`)
)

// Validate refuses settings a run could not use, and what only the admin may set
func (c Config) Validate() error {
	if c.Destination.Type == "" {
		if c.Enabled {
			return ErrNoDestination
		}
	} else if _, ok := destKeys[c.Destination.Type]; !ok {
		return fmt.Errorf("unknown destination %q", c.Destination.Type)
	}
	if c.Enabled && c.Include == (Include{}) {
		return errNothing
	}
	for k, v := range c.Destination.Values {
		known := false
		for _, d := range destKeys[c.Destination.Type] {
			known = known || d == k
		}
		if !known {
			return fmt.Errorf("%s is not a setting of this destination", k)
		}
		multi := k == "SSH_IDENTITY" || k == "AWS_ENDPOINT_CA_CERT" || k == "GCS_CREDENTIALS"
		if strings.ContainsRune(v, 0) || (!multi && strings.ContainsAny(v, "\r\n")) {
			return fmt.Errorf("%s has characters that are not allowed", k)
		}
	}
	if c.Destination.Type == "local" {
		if c.reseller != "" {
			return errors.New("only the administrator can keep backups on this server")
		}
		p := c.Destination.Values["LOCAL_PATH"]
		if !filepath.IsAbs(p) || path.Clean(p) != strings.TrimRight(p, "/") || strings.ContainsAny(p, ":,") || localNot.MatchString(p) {
			return errors.New("LOCAL_PATH has to be a full path to a folder outside of the system and home folders")
		}
	}
	if c.Destination.Type != "" {
		// the key can be made after the server is saved, as long as nothing runs yet
		if _, err := c.Repo("check"); err != nil && (c.Enabled || !errors.Is(err, ErrNoSSHKey)) {
			return err
		}
	}
	if _, err := ParseSchedule(c.Schedule); err != nil {
		return err
	}
	r := c.Retention
	for _, n := range []int{r.Days, r.Last, r.Hourly, r.Daily, r.Weekly, r.Monthly, r.Yearly} {
		if n < 0 || n > 10000 {
			return errors.New("the number of backups to keep is not valid")
		}
	}
	if r.Mode != "all" && len(r.args()) == 0 {
		return errors.New("choose how many backups to keep")
	}
	for _, p := range append(append([]string{}, c.Exclude...), c.IExclude...) {
		if _, err := filepath.Match(p, "x"); err != nil || strings.TrimSpace(p) == "" || strings.ContainsAny(p, "\r\n\x00") || strings.HasPrefix(p, "!") {
			return fmt.Errorf("the exclusion %q is not valid", p)
		}
	}
	if _, err := regexp.Compile(c.ExcludeRegexp); err != nil {
		return fmt.Errorf("the exclude expression is not valid: %w", err)
	}
	if c.Prune.EveryDays < 1 || c.Prune.EveryDays > 365 || c.Prune.MaxUnusedPercent < 0 || c.Prune.MaxUnusedPercent > 100 {
		return errors.New("the cleanup settings are not valid")
	}
	if c.Check.EveryDays < 1 || c.Check.EveryDays > 365 || c.Check.ReadPercent < 0 || c.Check.ReadPercent > 100 {
		return errors.New("the check settings are not valid")
	}
	l := c.Limits
	if l.UploadKiB < 0 || l.DownloadKiB < 0 || l.Parallel < 0 || l.Parallel > 64 || !cpuRe.MatchString(l.CPU) || !memoryRe.MatchString(l.Memory) {
		return errors.New("the limits are not valid")
	}
	if f, _ := strconv.ParseFloat(l.CPU, 64); f <= 0 {
		return errors.New("the limits are not valid")
	}
	if d := Defaults().Limits; c.reseller != "" && (l.CPU != d.CPU || l.Memory != d.Memory || l.Parallel != 0) {
		return errors.New("only the administrator can change the CPU, memory and parallel limits")
	}
	if c.Notify.Level != "error" && c.Notify.Level != "info" {
		return errors.New("the notification level has to be error or info")
	}
	for _, u := range c.Notify.URLs {
		if _, err := notifyHost(u); err != nil {
			return err
		}
	}
	_, err := c.pins()
	return err
}

// SaveConfig writes validated settings, they have passwords so only root reads them
func SaveConfig(c Config) error {
	p, err := configPath(c.reseller)
	if err != nil {
		return err
	}
	if c.Needs = c.Destination.needs(); c.Needs == nil {
		c.Needs = []string{}
	}
	return writeJSON(p, c)
}

func writeJSON(p string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return replaceFile(p, append(b, '\n'))
}

// replaceFile never leaves half a file, only root can read it
func replaceFile(p string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

// Repo is the repository for one account folder at this destination
func (c Config) Repo(dir string) (Repo, error) {
	return c.Destination.Repo(dir)
}

// args are the restic forget flags, none means everything is kept
func (r Retention) args() []string {
	var out []string
	add := func(flag string, n int) {
		if n > 0 {
			out = append(out, flag, strconv.Itoa(n))
		}
	}
	switch r.Mode {
	case "days":
		if r.Days > 0 {
			out = append(out, "--keep-within", strconv.Itoa(r.Days)+"d")
		}
	case "last":
		add("--keep-last", r.Last)
	case "buckets":
		add("--keep-last", r.Last)
		add("--keep-hourly", r.Hourly)
		add("--keep-daily", r.Daily)
		add("--keep-weekly", r.Weekly)
		add("--keep-monthly", r.Monthly)
		add("--keep-yearly", r.Yearly)
	}
	return out
}

// FromOld turns a backup.env into new settings, off until the admin looks at them. Notes say what has to be done by hand, readKey finds the SSH key
func FromOld(content, schedule string, readKey func(path string) (string, error)) (c Config, notes []string, err error) {
	c = Defaults()
	s, err := Parse(content)
	if err != nil && !errors.Is(err, ErrNoDestination) {
		return c, nil, err
	}
	c.Destination.Type = s.Target
	for _, k := range destKeys[s.Target] {
		if v := s.values[k]; v != "" {
			c.Destination.Values[k] = v
		}
	}
	if s.Target == "ssh" {
		if f := s.IdentityFile(); f != "" {
			k, err := readKey(f)
			if err == nil {
				k, err = sshKey(k)
			}
			if err == nil {
				c.Destination.Values["SSH_IDENTITY"] = k
			} else {
				notes = append(notes, "The old SSH key was not taken over, "+err.Error()+".")
			}
		}
		if c.Needs = c.Destination.needs(); c.Needs != nil {
			notes = append(notes, "SFTP backups log in with a key only, make one and add it to the server.")
		}
	}
	for _, t := range s.Ignored {
		notes = append(notes, "Only one destination is used, "+t+" was left out.")
	}
	c.Retention = Retention{Mode: "all"}
	if s.KeepDays > 0 {
		c.Retention = Retention{Mode: "days", Days: s.KeepDays}
	}
	if s.Exclude != nil {
		c.ExcludeRegexp = s.Exclude.String()
	}
	for _, u := range s.NotifyURLs {
		if _, err := notifyHost(u); err != nil {
			notes = append(notes, "A "+strings.SplitN(u, ":", 2)[0]+" notification address is not supported and was left out.")
			continue
		}
		c.Notify.URLs = append(c.Notify.URLs, u)
	}
	c.Notify.Level = s.NotifyLevel
	// February 31st is how the old schedule says off
	if _, err := ParseSchedule(schedule); err == nil && schedule != "59 23 31 2 *" {
		c.Schedule = schedule
	}
	if err := c.Validate(); err != nil {
		notes = append(notes, "Not ready yet: "+err.Error()+".")
	}
	return c, notes, nil
}
