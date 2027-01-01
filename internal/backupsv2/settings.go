// ##############################################################################
// Script Name: internal/backupsv2/settings.go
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
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Settings is what backups-config import takes over from a backup.env, nothing else reads that file
type Settings struct {
	Target      string // s3, ssh or azure
	Unsupported string // WebDAV or Dropbox, only the old backups can use them
	KeepDays    int    // 0 keeps everything
	Exclude     *regexp.Regexp
	NotifyURLs  []string
	NotifyLevel string   // error or info
	Ignored     []string // other destinations in the same file, only the first one is used
	values      map[string]string
}

var ErrNoDestination = errors.New("no backup destination is set")

// the key that says a destination is really set up, the template ships defaults like SSH_PORT on their own
var targets = []struct{ name, key string }{
	{"s3", "AWS_S3_BUCKET_NAME"}, {"ssh", "SSH_HOST_NAME"},
	{"azure", "AZURE_STORAGE_CONTAINER_NAME"},
}

func parseEnv(content string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[strings.TrimSpace(k)] = v
	}
	return out
}

// Parse reads a backup.env, a bad value is an error so nobody's backups are quietly kept for a different time
func Parse(content string) (Settings, error) {
	v := parseEnv(content)
	s := Settings{values: v, NotifyLevel: "error"}
	for _, t := range targets {
		switch {
		case v[t.key] == "":
		case s.Target == "":
			s.Target = t.name
		default:
			s.Ignored = append(s.Ignored, t.name)
		}
	}
	switch {
	case v["WEBDAV_URL"] != "":
		s.Unsupported = "WebDAV"
	case v["DROPBOX_REFRESH_TOKEN"] != "":
		s.Unsupported = "Dropbox"
	}
	if d := v["BACKUP_RETENTION_DAYS"]; d != "" {
		n, err := strconv.Atoi(d)
		if err != nil {
			return s, fmt.Errorf("BACKUP_RETENTION_DAYS is not a number: %s", d)
		}
		// the old backups kept everything for -1 and removed all but the newest for 0
		switch {
		case n == 0:
			s.KeepDays = 1
		case n > 0:
			s.KeepDays = n
		}
	}
	if re := v["BACKUP_EXCLUDE_REGEXP"]; re != "" {
		var err error
		if s.Exclude, err = regexp.Compile(re); err != nil {
			return s, fmt.Errorf("BACKUP_EXCLUDE_REGEXP is not valid: %w", err)
		}
	}
	for _, u := range strings.Split(v["NOTIFICATION_URLS"], ",") {
		if u = strings.TrimSpace(u); u != "" {
			s.NotifyURLs = append(s.NotifyURLs, u)
		}
	}
	if v["NOTIFICATION_LEVEL"] == "info" {
		s.NotifyLevel = "info"
	}
	if s.Target == "" {
		return s, ErrNoDestination
	}
	return s, nil
}

// IdentityFile is the SSH key path as the old backup container saw it, empty when there is none
func (s Settings) IdentityFile() string {
	if s.Target != "ssh" {
		return ""
	}
	return s.values["SSH_IDENTITY_FILE"]
}
