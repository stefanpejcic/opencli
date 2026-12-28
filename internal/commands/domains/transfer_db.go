// ##############################################################################
// Script Name: internal/commands/domains/transfer_db.go
// Description: Copies databases and their users between two accounts for domains-transfer.
// Usage: go test ./...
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

package domains

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"opencli/internal/db"
	"opencli/internal/podman"
	"opencli/internal/sh"
)

// swapped in tests
var (
	xferPodman  = podman.User
	xferCompose = podman.ComposeUser
)

const (
	xferDBAuth = `C=$(command -v mariadb || command -v mysql)
"$C" -uroot -e "SELECT 1" >/dev/null 2>&1 || export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"
`
	// over tcp, the image's first start also runs a temporary server that only listens on the socket
	xferDBReady = `A=$(command -v mariadb-admin || command -v mysqladmin); for i in $(seq 60); do "$A" ping -h 127.0.0.1 --silent && exit 0; sleep 1; done; exit 1`
	// the client takes its charset from the locale, containers have none
	xferDBQuery = xferDBAuth + `exec "$C" --default-character-set=utf8mb4 -uroot -N -B "$@"`
	// no locks, the website goes on during the first copy and is off during the last one
	xferDBDump = xferDBAuth + `D=$(command -v mariadb-dump || command -v mysqldump)
O="--single-transaction --skip-lock-tables --quick --routines --events --triggers --hex-blob"
"$D" --help 2>/dev/null | grep -q set-gtid-purged && O="$O --set-gtid-purged=OFF"
exec "$D" -uroot $O -- "$1"`
)

func xferMySQL(a *xferAccount) string {
	if a.env("MYSQL_TYPE") == "mariadb" {
		return "mariadb"
	}
	return "mysql"
}

func xferSQL(a *xferAccount, query string) (string, error) {
	var msg strings.Builder
	out, err := xferPodman(a.ctx, "exec", "-i", xferMySQL(a), "sh", "-c", xferDBQuery, "sh").Stdin(query).Stderr(&msg).Out()
	if err != nil {
		return "", fmt.Errorf("%v %s", err, strings.TrimSpace(msg.String()))
	}
	return out, nil
}

var xferDumpEnd = regexp.MustCompile(`-- Dump completed`)

// xferTail keeps the end of a dump, a cut off one has no last line
type xferTail struct {
	w io.Writer
	b []byte
}

func (t *xferTail) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	t.b = append(t.b, p[:n]...)
	if len(t.b) > 4096 {
		t.b = append([]byte{}, t.b[len(t.b)-1024:]...)
	}
	return n, err
}

// xferRewrite changes a dump for the new account. Views, triggers and routines get the new name of their user, with the old one they'd
// stop working. ALTER DATABASE around them has the old database name, the new account can have its own one with it.
// Only lines a dump has for the structure are looked at, rows start with INSERT or a bracket
type xferRewrite struct {
	w     io.Writer
	names *strings.Replacer
	mysql bool   // from MariaDB to MySQL
	line  []byte // the start of a line, or all of one that is changed
	pass  bool   // the rest of this line goes on as it is
}

func newXferRewrite(w io.Writer, d *xferDB, mysql bool) *xferRewrite {
	return &xferRewrite{w: w, mysql: mysql, names: strings.NewReplacer("DEFINER=`"+d.user+"`@", "DEFINER=`"+d.newUser+"`@", "ALTER DATABASE `"+d.name+"`", "ALTER DATABASE `"+d.newName+"`")}
}

var (
	xferDumpLines = []string{"CREATE ", "ALTER DATABASE ", "/*", "SET ", ") ", "  "}
	xferSQLMode   = regexp.MustCompile(`(?i)^(SET sql_mode\s*= ')([^']*)`)
	xferUCA1400   = regexp.MustCompile(`\butf8mb4_uca1400_(?:[a-z0-9]+_)*?(ai_ci|as_ci|as_cs|ai_cs)\b`)
)

// xferCollation is the closest one MySQL has, MariaDB's default isn't known there
func xferCollation(s string) string {
	return xferUCA1400.ReplaceAllStringFunc(s, func(c string) string {
		switch {
		case strings.HasSuffix(c, "as_cs"), strings.HasSuffix(c, "ai_cs"):
			return "utf8mb4_0900_as_cs"
		case strings.HasSuffix(c, "as_ci"):
			return "utf8mb4_0900_as_ci"
		}
		return "utf8mb4_0900_ai_ci"
	})
}

// xferMode leaves out the SQL modes MySQL doesn't have, a trigger or routine with one of them stops the import
func xferMode(s string) string {
	m := xferSQLMode.FindStringSubmatch(s)
	if m == nil {
		return s
	}
	modes := slices.DeleteFunc(strings.Split(m[2], ","), func(v string) bool {
		return slices.Contains([]string{"NO_AUTO_CREATE_USER", "EMPTY_STRING_IS_NULL", "SIMULTANEOUS_ASSIGNMENT", "TIME_ROUND_FRACTIONAL"}, v)
	})
	return m[1] + strings.Join(modes, ",") + s[len(m[0]):]
}

func xferDumpLine(b []byte) bool {
	for _, p := range xferDumpLines {
		if n := min(len(p), len(b)); string(b[:n]) == p[:n] {
			return true
		}
	}
	return false
}

func (d *xferRewrite) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, eol := p, false
		if i := bytes.IndexByte(p, '\n'); i >= 0 {
			part, eol = p[:i+1], true
		}
		p = p[len(part):]
		if !d.pass {
			d.line = append(d.line, part...)
			candidate := xferDumpLine(d.line)
			if candidate && !eol {
				continue
			}
			part = d.line
			if candidate {
				s := d.names.Replace(string(part))
				if d.mysql {
					s = xferMode(xferCollation(s))
				}
				part = []byte(s)
			}
			d.line = nil
		}
		d.pass = !eol
		if _, err := d.w.Write(part); err != nil {
			return 0, err
		}
	}
	return n, nil
}

func (d *xferRewrite) flush() error {
	_, err := d.w.Write(d.line)
	d.line = nil
	return err
}

// xferPipe streams a dump into the import, both have to finish and the dump has to be whole
func xferPipe(from, to *sh.Cmd, d *xferDB, mysql bool) error {
	pr, pw := io.Pipe()
	res := make(chan error, 1)
	var msg, dmsg strings.Builder
	go func() {
		err := to.StdinReader(pr).NoOut().Stderr(&msg).Run()
		pr.CloseWithError(io.ErrClosedPipe)
		res <- err
	}()
	rw := newXferRewrite(pw, d, mysql)
	end := &xferTail{w: rw}
	err := from.Stdout(end).Stderr(&dmsg).Run()
	if err == nil {
		err = rw.flush()
	}
	if err == nil && !xferDumpEnd.Match(end.b) {
		err = errors.New("the dump is incomplete")
	}
	if err != nil {
		// an import that sees the end would look fine
		pw.CloseWithError(err)
	} else {
		pw.Close()
	}
	if ierr := <-res; ierr != nil {
		return fmt.Errorf("import failed: %v %s", ierr, strings.TrimSpace(msg.String()))
	}
	if err != nil {
		return fmt.Errorf("%v %s", err, strings.TrimSpace(dmsg.String()))
	}
	return nil
}

func xferQuote(s string) string { return "'" + db.Escape(s) + "'" }

// xferFree is name, or name_2 and so on when it's taken
func xferFree(name string, taken func(string) (bool, error)) (string, error) {
	for i := 1; i < 100; i++ {
		n := name
		if i > 1 {
			// 32 is the longest user name in MySQL
			n = fmt.Sprintf("%.29s_%d", name, i)
		}
		used, err := taken(n)
		if err != nil {
			return "", err
		}
		if !used {
			return n, nil
		}
	}
	return "", errors.New("no free name for " + name)
}

func xferStartMySQL(a *xferAccount) error {
	svc := xferMySQL(a)
	// up can recreate a running container, the account's other websites use it
	if !xferUp(a.ctx, svc) && !xferComposeUp(a, svc) || !xferPodman(a.ctx, "exec", svc, "sh", "-c", xferDBReady).Quiet().Timeout(2*time.Minute).OK() {
		return fmt.Errorf("%s of %s did not start", svc, a.name)
	}
	return nil
}

func (r *xferRun) prepareDatabases() error {
	if len(r.p.dbs) == 0 {
		return nil
	}
	if err := xferStartMySQL(r.p.to); err != nil {
		return err
	}
	users := map[string]string{}
	for _, d := range r.p.dbs {
		var err error
		if d.newName, err = xferFree(d.name, func(n string) (bool, error) {
			out, err := xferSQL(r.p.to, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = "+xferQuote(n))
			return out != "0", err
		}); err != nil {
			return err
		}
		// two databases can have the same user
		if d.newUser = users[d.user]; d.newUser == "" {
			if d.newUser, err = xferFree(d.user, func(n string) (bool, error) {
				out, err := xferSQL(r.p.to, "SELECT COUNT(*) FROM mysql.user WHERE user = "+xferQuote(n))
				return out != "0", err
			}); err != nil {
				return err
			}
			users[d.user] = d.newUser
			r.st.NewUsers = append(r.st.NewUsers, d.newUser)
			if err := r.save(); err != nil {
				return err
			}
			r.undo(func() { xferSQL(r.p.to, "DROP USER IF EXISTS "+xferQuote(d.newUser)+"@'%'") })
			if _, err := xferSQL(r.p.to, "CREATE USER "+xferQuote(d.newUser)+"@'%' IDENTIFIED BY "+xferQuote(d.pass)); err != nil {
				return fmt.Errorf("the user %s was not created: %v", d.newUser, err)
			}
		}
		r.st.NewDBs = append(r.st.NewDBs, d.newName)
		if err := r.save(); err != nil {
			return err
		}
		r.undo(func() { xferSQL(r.p.to, "DROP DATABASE IF EXISTS `"+d.newName+"`") })
		// the first copy also shows whether this server takes the dump, before anything is stopped
		if err := r.copyDatabase(d); err != nil {
			return err
		}
	}
	return nil
}

func (r *xferRun) copyDatabase(d *xferDB) error {
	r.log("  %s", d.name)
	charset, err := xferSQL(r.p.from, "SELECT CONCAT(default_character_set_name, ' COLLATE ', default_collation_name) FROM information_schema.schemata WHERE schema_name = "+xferQuote(d.name))
	if err != nil {
		return err
	}
	if charset == "" {
		return fmt.Errorf("the database %s does not exist", d.name)
	}
	mysql := xferMySQL(r.p.from) == "mariadb" && xferMySQL(r.p.to) == "mysql"
	if mysql {
		charset = xferCollation(charset)
	}
	// _ and % are wildcards in a grant
	grant := strings.NewReplacer("_", `\_`, "%", `\%`).Replace(d.newName)
	if _, err := xferSQL(r.p.to, "DROP DATABASE IF EXISTS `"+d.newName+"`; CREATE DATABASE `"+d.newName+"` CHARACTER SET "+charset+
		"; GRANT ALL PRIVILEGES ON `"+grant+"`.* TO "+xferQuote(d.newUser)+"@'%'"); err != nil {
		return fmt.Errorf("the database %s was not created: %v", d.newName, err)
	}
	if err := xferPipe(xferPodman(r.p.from.ctx, "exec", xferMySQL(r.p.from), "sh", "-c", xferDBDump, "sh", d.name),
		xferPodman(r.p.to.ctx, "exec", "-i", xferMySQL(r.p.to), "sh", "-c", xferDBQuery, "sh", d.newName), d, mysql); err != nil {
		return fmt.Errorf("the database %s was not copied: %v", d.name, err)
	}
	return nil
}

// configure points the copied websites at their new database names, user and server
func (r *xferRun) configure() error {
	a, b := xferMySQL(r.p.from), xferMySQL(r.p.to)
	root := r.p.to.volume("html_data")
	for _, d := range r.p.dbs {
		if a == b && d.name == d.newName && d.user == d.newUser {
			continue
		}
		for _, f := range d.files {
			c := xferConfigs[f.conf]
			if err := xferEdit(root, root+strings.TrimPrefix(f.path, xferWebRoot), func(s string) string {
				s = xferSet(c.name, s, d.name, d.newName)
				s = xferSet(c.user, s, d.user, d.newUser)
				if a != b {
					for _, port := range []string{"", ":3306"} {
						s = xferSet(c.host, s, a+port, b+port)
					}
				}
				return s
			}); err != nil {
				return fmt.Errorf("%s: %v", f.path, err)
			}
		}
	}
	return nil
}
