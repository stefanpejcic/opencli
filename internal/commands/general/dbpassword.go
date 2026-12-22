// ##############################################################################
// Script Name: internal/commands/general/dbpassword.go
// Description: Change the password of the OpenPanel database (root and panel users in openpanel_mysql).
// Usage: opencli db-password [--password=<NEW_PASSWORD>] [--no-restart]
// Author: Stefan Pejcic
// Created: 29.11.2026
// Last Modified: 29.11.2026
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

package general

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"opencli/internal/adminsvc"
	"opencli/internal/cli"
	"opencli/internal/conf"
	"opencli/internal/db"
	"opencli/internal/paneldb"
	"opencli/internal/podman"
	"opencli/internal/sh"
)

func init() {
	cli.Register(&cli.Command{
		Name:  "db-password",
		Desc:  "Change the password of the OpenPanel database (root and panel users in openpanel_mysql).",
		Usage: "opencli db-password [--password=<NEW_PASSWORD>] [--no-restart]",
		Run:   dbPassword,
	})
}

const (
	dbpwContainerCnf = "/etc/openpanel/mysql/container_my.cnf"
	dbpwContainer    = "openpanel_mysql"
)

var (
	dbpwValid  = regexp.MustCompile(`^[A-Za-z0-9._-]{16,128}$`)
	dbpwCnfRe  = regexp.MustCompile(`(?m)^(\s*password\s*=\s*).*$`)
	dbpwUserRe = regexp.MustCompile(`(?m)^\s*user\s*=\s*(\S+)`)
)

func dbpwUsage() {
	fmt.Println("Usage: opencli db-password [--password=<NEW_PASSWORD>] [--no-restart]")
	fmt.Println()
	fmt.Println("Changes the password of the root and panel users of the OpenPanel database (openpanel_mysql)")
	fmt.Println("and updates /root/.env, /etc/my.cnf and " + dbpwContainerCnf + ".")
	fmt.Println()
	fmt.Println("  --password=<NEW_PASSWORD>  use this password instead of a random one (16-128 chars: A-Z a-z 0-9 . _ -)")
	fmt.Println("  --no-restart               don't recreate openpanel_mysql and openpanel or restart OpenAdmin")
}

func dbpwRandom() string {
	const chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 32)
	rand.Read(b)
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return string(b)
}

// sql goes over stdin and the password through env, so neither shows up in ps
func dbpwRootSQL(pass, sql string) (string, error) {
	return sh.C("podman", "exec", "-i", "-e", "MYSQL_PWD", dbpwContainer, "mariadb", "-uroot", "-N", "-B").
		Env("MYSQL_PWD=" + pass).Stdin(sql).NoErr().Out()
}

func dbPassword(args []string) int {
	newPass := ""
	noRestart := false
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "--password="):
			newPass = strings.TrimPrefix(a, "--password=")
		case a == "--no-restart":
			noRestart = true
		case a == "-h" || a == "--help":
			dbpwUsage()
			return 0
		default:
			dbpwUsage()
			return 1
		}
	}
	if os.Geteuid() != 0 {
		fmt.Println("[✘] Run this command as root.")
		return 1
	}
	if newPass == "" {
		newPass = dbpwRandom()
	} else if !dbpwValid.MatchString(newPass) {
		fmt.Println("[✘] Password must be 16-128 characters and only contain A-Z a-z 0-9 . _ -")
		return 1
	}

	oldPass := conf.Env(conf.RootEnv, "MYSQL_ROOT_PASSWORD")
	if oldPass == "" {
		fmt.Println("[✘] MYSQL_ROOT_PASSWORD not found in " + conf.RootEnv)
		return 1
	}
	if newPass == oldPass {
		fmt.Println("[✘] New password is the same as the current one.")
		return 1
	}
	if _, err := dbpwRootSQL(oldPass, "SELECT 1"); err != nil {
		fmt.Println("[✘] Can't log in to " + dbpwContainer + " as root with MYSQL_ROOT_PASSWORD from " + conf.RootEnv + ", is the container running?")
		return 1
	}

	panelUser := "panel"
	if m := dbpwUserRe.FindStringSubmatch(conf.Read(db.ConfigFile)); m != nil {
		panelUser = m[1]
	}
	// the OpenPanel container has its own user since 2.0.40, it gets its own new password below and never root's
	ownUser := paneldb.Limited()
	out, err := dbpwRootSQL(oldPass, "SELECT user, host FROM mysql.user WHERE user IN ('root', '"+db.Escape(panelUser)+"')")
	if err != nil {
		fmt.Println("[✘] Failed to list database users.")
		return 1
	}
	accounts := db.Split(out)

	hostCnf := db.ConfigFile
	if p, err := filepath.EvalSymlinks(db.ConfigFile); err == nil {
		hostCnf = p
	}
	files := []string{conf.RootEnv, hostCnf}
	if !ownUser {
		files = append(files, dbpwContainerCnf)
	}
	backup := map[string]string{}
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil {
			backup[f] = string(b)
		}
	}

	alter := func(pass string) error {
		var b strings.Builder
		for _, a := range accounts {
			if len(a) < 2 {
				continue
			}
			fmt.Fprintf(&b, "ALTER USER '%s'@'%s' IDENTIFIED BY '%s';\n", db.Escape(a[0]), db.Escape(a[1]), db.Escape(pass))
		}
		b.WriteString("FLUSH PRIVILEGES;\n")
		cur := oldPass
		if pass == oldPass {
			cur = newPass
		}
		_, err := dbpwRootSQL(cur, b.String())
		return err
	}
	rollback := func(reason string) int {
		fmt.Println("[✘] " + reason + ", restoring the previous password")
		alter(oldPass)
		for f, c := range backup {
			conf.WriteInPlace(f, c)
		}
		return 1
	}

	if err := alter(newPass); err != nil {
		fmt.Println("[✘] Failed to change the password in " + dbpwContainer + ", nothing was changed.")
		return 1
	}
	fmt.Printf("[✔] Password changed for %d database account(s)\n", len(accounts))

	// in place, the cnf files are bind mounted into the containers
	for _, f := range files {
		c, ok := backup[f]
		if !ok {
			continue
		}
		if f == conf.RootEnv {
			c = dbpwEnvSet(c, newPass)
		} else {
			c = dbpwCnfRe.ReplaceAllString(c, "${1}"+newPass)
		}
		if err := conf.WriteInPlace(f, c); err != nil {
			return rollback("Failed to write " + f)
		}
		fmt.Println("[✔] Updated " + f)
	}

	if db.Value("SELECT 1") != "1" {
		return rollback("Can't connect with the new password from " + db.ConfigFile)
	}

	if ownUser {
		if _, err := paneldb.Ensure(true); err != nil {
			fmt.Println("[!] OpenPanel's own database user kept its password: " + err.Error())
		} else {
			fmt.Println("[✔] New password for OpenPanel's own database user in " + dbpwContainerCnf)
		}
	}

	if noRestart {
		fmt.Println("[!] Skipped restarts, recreate openpanel_mysql and restart openpanel and admin to apply it everywhere")
		return 0
	}

	// the env only matters on first init, recreate so exec sees the new MYSQL_ROOT_PASSWORD, podman-compose 1.0.x only recreates with --force-recreate and openpanel --requires it so both go down and up
	recreate := "podman rm -f --depend " + dbpwContainer + " && cd /root && podman-compose up -d openpanel"
	if sh.C("podman", "rm", "-f", "--depend", dbpwContainer).Quiet().Run() != nil ||
		sh.C("podman-compose", "up", "-d", "openpanel").Dir("/root").Quiet().Run() != nil {
		fmt.Println("[✘] Failed to recreate " + dbpwContainer + " and openpanel, run: " + recreate)
		return 1
	}
	ok := false
	for i := 0; i < 30; i++ {
		env := strings.TrimSpace(sh.C("podman", "exec", dbpwContainer, "printenv", "MYSQL_ROOT_PASSWORD").NoErr().Str())
		if _, err := dbpwRootSQL(newPass, "SELECT 1"); err == nil && env == newPass {
			ok = true
			break
		}
		time.Sleep(2 * time.Second)
	}
	if !ok {
		fmt.Println("[✘] " + dbpwContainer + " didn't come back with the new password, check: podman logs " + dbpwContainer)
		return 1
	}
	fmt.Println("[✔] Recreated " + dbpwContainer)

	rc := 0
	if podman.IsRunning("openpanel") {
		fmt.Println("[✔] Restarted OpenPanel")
	} else {
		fmt.Println("[✘] OpenPanel is not running, run: cd /root && podman-compose up -d openpanel")
		rc = 1
	}
	if r := adminsvc.Reload(); r != adminsvc.Failed {
		fmt.Println("[✔] " + adminsvc.Message(r))
	} else {
		fmt.Println("[✘] " + adminsvc.Message(r))
		rc = 1
	}
	return rc
}

// older installs also have a separate MYSQL_PASSWORD, keep both in sync
func dbpwEnvSet(content, pass string) string {
	lines := strings.Split(content, "\n")
	for i, l := range lines {
		for _, k := range []string{"MYSQL_ROOT_PASSWORD=", "MYSQL_PASSWORD="} {
			if strings.HasPrefix(l, k) {
				v := strings.TrimPrefix(l, k)
				q := ""
				if len(v) > 0 && (v[0] == '"' || v[0] == '\'') {
					q = v[:1]
				}
				lines[i] = k + q + pass + q
			}
		}
	}
	return strings.Join(lines, "\n")
}
