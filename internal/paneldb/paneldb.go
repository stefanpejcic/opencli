// ##############################################################################
// Script Name: internal/paneldb/paneldb.go
// Description: The OpenPanel container's own login to the panel database, without the password hashes and 2FA keys.
// Usage: paneldb.Ensure(false)
// Author: Stefan Pejcic
// Created: 22.12.2026
// Last Modified: 22.12.2026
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

// Package paneldb gives the OpenPanel container a database user of its own. It used to have the root password of
// openpanel_mysql, so a panel that was taken over could set any account's password and log in as it: this user can't read
// password hashes and 2FA keys, and changes to logins go through the broker
package paneldb

import (
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/sh"
)

const (
	// User is the name the panel looks for in its my.cnf to know that logins are the broker's
	User      = "openpanel_ui"
	Container = "openpanel_mysql"
	// PwdView changes with an account's password and doesn't give the hash away, API tokens are tied to it
	PwdView = "users_pwd"
)

// Cnf is mounted into the OpenPanel container as /etc/my.cnf, tests change it
var Cnf = "/etc/openpanel/mysql/container_my.cnf"

var (
	userRe = regexp.MustCompile(`(?m)^(\s*user\s*=\s*)(\S*).*$`)
	passRe = regexp.MustCompile(`(?m)^(\s*password\s*=\s*)(\S*).*$`)
)

// secretColumns of users stay out of the panel's reach
var secretColumns = map[string]bool{"password": true, "otp_secret": true}

// sql goes over stdin and the password through env, so neither shows up in ps
var run = func(user, pass, sql string) (string, error) {
	return sh.C("podman", "exec", "-i", "-e", "MYSQL_PWD", Container, "mariadb", "-u"+user, "-N", "-B").
		Env("MYSQL_PWD=" + pass).Stdin(sql).NoErr().Out()
}

var rootPass = func() string { return conf.Env(conf.RootEnv, "MYSQL_ROOT_PASSWORD") }

// Limited reports whether the container logs in as its own user
func Limited() bool {
	m := userRe.FindStringSubmatch(conf.Read(Cnf))
	return m != nil && m[2] == User
}

func random() (string, error) {
	const chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 40)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return string(b), nil
}

// grants is what the panel may do, columns are those of users, tables the ones this database has
func grants(columns []string, tables map[string]bool) string {
	var open []string
	for _, c := range columns {
		if !secretColumns[c] {
			open = append(open, "`"+c+"`")
		}
	}
	to := "'" + User + "'@'%'"
	var b strings.Builder
	fmt.Fprintf(&b, "GRANT SELECT (%s) ON `%s`.`users` TO %s;\n", strings.Join(open, ","), db.Database, to)
	for _, g := range []struct{ table, privs string }{
		{PwdView, "SELECT"},
		{"plans", "SELECT"},
		// who owns a domain decides what the broker does for an account, so only opencli writes it
		{"domains", "SELECT"},
		{"sites", "SELECT, INSERT, UPDATE, DELETE"},
		// taking a token or a passkey away is fine, a new one needs the broker
		{"mcp_tokens", "SELECT, DELETE, UPDATE (`last_used_at`,`allowed_features`)"},
		{"user_passkeys", "SELECT, DELETE, UPDATE (`sign_count`,`last_used_at`,`backup_eligible`)"},
	} {
		if tables[g.table] {
			fmt.Fprintf(&b, "GRANT %s ON `%s`.`%s` TO %s;\n", g.privs, db.Database, g.table, to)
		}
	}
	return b.String()
}

// Ensure makes the user, or brings its rights up to date, and puts it in the container's my.cnf. rotate gives it a new
// password. changed is true when the my.cnf changed, a running OpenPanel uses it from its next start
func Ensure(rotate bool) (changed bool, err error) {
	root := rootPass()
	if root == "" {
		return false, errors.New("MYSQL_ROOT_PASSWORD not found in " + conf.RootEnv)
	}
	cnf := conf.Read(Cnf)
	um, pm := userRe.FindStringSubmatch(cnf), passRe.FindStringSubmatch(cnf)
	if um == nil || pm == nil {
		return false, errors.New("no user and password in " + Cnf)
	}
	pass := pm[2]
	if um[2] != User || rotate || pass == "" || pass == root {
		if pass, err = random(); err != nil {
			return false, err
		}
	}

	// the view first, it's in the grants
	view := fmt.Sprintf("CREATE OR REPLACE SQL SECURITY DEFINER VIEW `%s`.`%s` AS SELECT id, SHA2(password,256) AS fp FROM `%s`.`users`;\n", db.Database, PwdView, db.Database)
	if _, err := run("root", root, view); err != nil {
		return false, errors.New("can't log in to " + Container + " as root or make the " + PwdView + " view")
	}
	out, err := run("root", root, "SELECT table_name, column_name FROM information_schema.columns WHERE table_schema = '"+db.Database+"' ORDER BY table_name, ordinal_position;")
	if err != nil {
		return false, errors.New("can't read the tables of " + db.Database)
	}
	var columns []string
	tables := map[string]bool{}
	for _, r := range db.Split(out) {
		if len(r) < 2 {
			continue
		}
		tables[r[0]] = true
		if r[0] == "users" {
			columns = append(columns, r[1])
		}
	}
	if len(columns) == 0 {
		return false, errors.New("no users table in " + db.Database)
	}

	to := "'" + User + "'@'%'"
	sql := "CREATE USER IF NOT EXISTS " + to + " IDENTIFIED BY '" + db.Escape(pass) + "';\n" +
		"ALTER USER " + to + " IDENTIFIED BY '" + db.Escape(pass) + "';\n" +
		"REVOKE ALL PRIVILEGES, GRANT OPTION FROM " + to + ";\n" + grants(columns, tables)
	if _, err := run("root", root, sql); err != nil {
		return false, errors.New("could not set up " + User + " in " + Container)
	}
	// only a login that works goes into the file
	if _, err := run(User, pass, "SELECT id, username FROM `"+db.Database+"`.`users` LIMIT 1;"); err != nil {
		return false, errors.New(User + " can't log in to " + Container)
	}
	if _, err := run(User, pass, "SELECT password FROM `"+db.Database+"`.`users` LIMIT 1;"); err == nil {
		return false, errors.New(User + " can still read password hashes")
	}
	return write(cnf, User, pass)
}

// Off puts the login OpenPanel had before back, for a version older than 2.0.40
func Off() (bool, error) {
	root := rootPass()
	if root == "" {
		return false, errors.New("MYSQL_ROOT_PASSWORD not found in " + conf.RootEnv)
	}
	return write(conf.Read(Cnf), "panel", root)
}

// write is in place, the file is mounted into the container
func write(cnf, user, pass string) (bool, error) {
	n := userRe.ReplaceAllString(cnf, "${1}"+user)
	n = passRe.ReplaceAllString(n, "${1}"+pass)
	if n == cnf {
		return false, nil
	}
	return true, conf.WriteInPlace(Cnf, n)
}
