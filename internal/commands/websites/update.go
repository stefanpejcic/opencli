// ##############################################################################
// Script Name: internal/commands/websites/update.go
// Description: Update WordPress core of a website to the newest version.
// Usage: opencli websites-update <SITE>
// Author: Stefan Pejcic
// Created: 25.12.2026
// Last Modified: 25.12.2026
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

package websites

import (
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/podman"
	"opencli/internal/redis"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "websites-update",
		Desc:  "Update WordPress core of a website to the newest version.",
		Usage: "opencli websites-update <SITE>",
		Run:   update,
	})
}

const (
	updateUsage = "Usage: opencli websites-update <SITE>"
	usersCore   = "/etc/openpanel/openpanel/core/users/"
)

var phpVersionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)

type updateSite struct {
	name, docroot, php, user, userID, context string
}

func update(args []string) int {
	if len(args) != 1 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		fmt.Println(updateUsage)
		return 1
	}
	db.Require()
	msg, err := updateWordPress(strings.TrimSuffix(sedHTTP(args[0]), "/"))
	if err != nil {
		fmt.Println("Error: " + err.Error())
		return 1
	}
	fmt.Println(msg)
	return 0
}

func findUpdateSite(name string) (updateSite, error) {
	rows := db.Rows("SELECT s.type, d.docroot, IFNULL(d.php_version, ''), u.username, u.id, IFNULL(u.server, '') FROM sites s JOIN domains d ON d.domain_id = s.domain_id JOIN users u ON u.id = d.user_id WHERE s.site_name = '" + db.Escape(name) + "' LIMIT 1;")
	if len(rows) == 0 || len(rows[0]) < 6 {
		return updateSite{}, errors.New("website " + name + " not found")
	}
	r := rows[0]
	if !strings.EqualFold(r[0], "wordpress") {
		return updateSite{}, errors.New(name + " is not a WordPress website")
	}
	s := updateSite{name: name, php: r[2], user: r[3], userID: r[4], context: r[5]}
	if strings.HasPrefix(s.user, "SUSPENDED_") {
		return s, errors.New("the owner of " + name + " is suspended")
	}
	if s.context == "" {
		s.context = s.user
	}
	var err error
	s.docroot, err = updateDocroot(r[1], name)
	return s, err
}

// updateDocroot adds the folder of a site like example.com/blog to its domain's docroot
func updateDocroot(docroot, site string) (string, error) {
	if _, folder, ok := strings.Cut(site, "/"); ok {
		docroot += "/" + folder
	}
	clean := path.Clean(docroot)
	if strings.Contains(docroot, "..") || (clean != "/var/www/html" && !strings.HasPrefix(clean, "/var/www/html/")) {
		return "", errors.New("invalid document root for " + site)
	}
	return clean, nil
}

// phpContainer is where the site's PHP runs, LiteSpeed has its own
func phpContainer(env []string, version string) (string, error) {
	get := func(key string) string {
		for _, l := range env {
			if v, ok := strings.CutPrefix(l, key+"="); ok {
				return strings.Trim(strings.TrimSpace(v), `"'`)
			}
		}
		return ""
	}
	if ws := get("WEB_SERVER"); ws == "openlitespeed" || ws == "litespeed" {
		return ws, nil
	}
	if version == "" {
		version = get("DEFAULT_PHP_VERSION")
	}
	if !phpVersionRe.MatchString(version) {
		return "", errors.New("PHP version of the website is not known")
	}
	return "php-fpm-" + version, nil
}

// updateError picks the "Error: ..." line of wp-cli, PHP warnings are often printed around it
func updateError(out string, err error) error {
	if errors.Is(err, sh.ErrTimeout) {
		return errors.New("the update took too long and was stopped")
	}
	last := ""
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if msg, ok := strings.CutPrefix(l, "Error: "); ok && msg != "" {
			return errors.New(msg)
		}
		if l != "" {
			last = l
		}
	}
	if last == "" {
		return err
	}
	return errors.New(last)
}

func updateWordPress(name string) (string, error) {
	s, err := findUpdateSite(name)
	if err != nil {
		return "", err
	}
	container, err := phpContainer(conf.Lines("/home/"+s.context+"/.env"), s.php)
	if err != nil {
		return "", err
	}
	if !podman.CtxIsRunning(s.context, container) {
		return "", errors.New("container " + container + " of user " + s.user + " is not running")
	}
	wp := func(timeout time.Duration, args ...string) *sh.Cmd {
		return podman.Ctx(s.context, append([]string{"exec", container, "php", "-d", "memory_limit=-1", "-d", "open_basedir=none", "-d", "disable_functions=",
			"-d", "display_errors=0", "-d", "error_log=/dev/null", "/usr/local/bin/wp", "--path=" + s.docroot, "--allow-root", "--skip-plugins", "--skip-themes"}, args...)...).Timeout(timeout)
	}
	version := func() string {
		v := strings.TrimSpace(wp(time.Minute, "core", "version").NoErr().Str())
		if scanVersion.MatchString(v) {
			return v
		}
		return ""
	}

	before := version()
	if before == "" {
		return "", errors.New("no working WordPress found in " + s.docroot)
	}
	out, err := wp(10*time.Minute, "core", "update").Combined()
	// a failed update can still leave new files, so the version is read again either way
	after := version()
	if after != "" {
		_ = db.Exec("UPDATE sites SET version = '" + db.Escape(after) + "' WHERE site_name = '" + db.Escape(name) + "' AND type = 'wordpress';")
		redis.DropKey("openpanel_cache_get_user_websites:"+s.userID, "openpanel_cache_wp_updates:"+s.context+":"+name)
	}
	if err != nil {
		return "", updateError(out, err)
	}
	if after == "" {
		return "", errors.New("WordPress does not answer after the update, check " + name)
	}
	if after == before {
		return name + " is up to date, WordPress " + after + " is the newest version for its PHP version.", nil
	}
	if out, err := wp(5*time.Minute, "core", "update-db").Combined(); err != nil {
		return "", fmt.Errorf("WordPress is updated to %s, but its database is not: %w", after, updateError(out, err))
	}
	logUpdate(s.user, "had WordPress website "+name+" updated from "+before+" to "+after+" by the administrator")
	return name + " updated from WordPress " + before + " to " + after + ".", nil
}

// logUpdate adds a line to the user's activity log, a missing log is left to the panel so root doesn't own it
func logUpdate(user, msg string) {
	f, err := os.OpenFile(usersCore+user+"/activity.log", os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s  127.0.0.1 User %s %s\n", time.Now().Format("2006-01-02 15:04:05"), user, msg)
}
