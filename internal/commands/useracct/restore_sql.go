// ##############################################################################
// Script Name: internal/commands/useracct/restore_sql.go
// Description: Reads the INSERT rows of a backup archive as plain values, so archive SQL never runs as written.
// Usage: used by opencli user-restore
// Author: Stefan Pejcic
// Created: 11.12.2026
// Last Modified: 11.12.2026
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

package useracct

import (
	"errors"
	"regexp"
	"strings"
)

// sqlVal is one literal from an archive row, null or a decoded string/number
type sqlVal struct {
	null bool
	num  bool
	s    string
}

// SQL renders the value back as a literal that can't end the string early
func (v sqlVal) SQL() string {
	if v.null {
		return "NULL"
	}
	if v.num {
		return v.s
	}
	return sqlQuote(v.s)
}

// sqlQuote escapes everything the client or server could read as something other than string data
func sqlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case 0:
			b.WriteString(`\0`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case 0x1a:
			b.WriteString(`\Z`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// sqlInsert is one INSERT of an archive file, columns as written and every row as values
type sqlInsert struct {
	table string
	cols  []string
	rows  [][]sqlVal
}

var (
	sqlIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	sqlNumRe   = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
	errSQL     = errors.New("archive SQL is not a plain INSERT")
)

type sqlLexer struct {
	s string
	i int
}

func (l *sqlLexer) space() {
	for l.i < len(l.s) {
		c := l.s[l.i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			l.i++
			continue
		}
		// -- comment lines, like the sites.sql header
		if strings.HasPrefix(l.s[l.i:], "--") {
			if j := strings.IndexByte(l.s[l.i:], '\n'); j >= 0 {
				l.i += j + 1
				continue
			}
			l.i = len(l.s)
			continue
		}
		return
	}
}

func (l *sqlLexer) eat(c byte) bool {
	l.space()
	if l.i < len(l.s) && l.s[l.i] == c {
		l.i++
		return true
	}
	return false
}

func (l *sqlLexer) word(w string) bool {
	l.space()
	if len(l.s)-l.i >= len(w) && strings.EqualFold(l.s[l.i:l.i+len(w)], w) {
		l.i += len(w)
		return true
	}
	return false
}

// ident reads a name, plain or in backticks, and only takes letters, digits and _
func (l *sqlLexer) ident() (string, error) {
	l.space()
	quoted := l.eat('`')
	start := l.i
	for l.i < len(l.s) {
		c := l.s[l.i]
		if c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			l.i++
			continue
		}
		break
	}
	name := l.s[start:l.i]
	if quoted && !l.eat('`') {
		return "", errSQL
	}
	if !sqlIdentRe.MatchString(name) {
		return "", errSQL
	}
	return name, nil
}

// value reads NULL, a number or a quoted string, nothing else is accepted
func (l *sqlLexer) value() (sqlVal, error) {
	l.space()
	if l.i >= len(l.s) {
		return sqlVal{}, errSQL
	}
	if l.s[l.i] == '\'' {
		l.i++
		var b strings.Builder
		for l.i < len(l.s) {
			c := l.s[l.i]
			l.i++
			switch c {
			case '\\':
				if l.i >= len(l.s) {
					return sqlVal{}, errSQL
				}
				e := l.s[l.i]
				l.i++
				switch e {
				case '0':
					b.WriteByte(0)
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case 'b':
					b.WriteByte('\b')
				case 'Z':
					b.WriteByte(0x1a)
				case '%', '_':
					b.WriteByte('\\')
					b.WriteByte(e)
				default:
					b.WriteByte(e)
				}
			case '\'':
				if l.i < len(l.s) && l.s[l.i] == '\'' {
					b.WriteByte('\'')
					l.i++
					continue
				}
				return sqlVal{s: b.String()}, nil
			default:
				b.WriteByte(c)
			}
		}
		return sqlVal{}, errSQL
	}
	start := l.i
	for l.i < len(l.s) && strings.IndexByte(",) \t\r\n", l.s[l.i]) < 0 {
		l.i++
	}
	tok := l.s[start:l.i]
	if strings.EqualFold(tok, "NULL") {
		return sqlVal{null: true}, nil
	}
	if sqlNumRe.MatchString(tok) {
		return sqlVal{num: true, s: tok}, nil
	}
	return sqlVal{}, errSQL
}

// tuples reads (v, v, ...), (v, ...) up to an optional ; and a trailing comma before it
func (l *sqlLexer) tuples() ([][]sqlVal, error) {
	var rows [][]sqlVal
	for {
		if !l.eat('(') {
			if len(rows) == 0 {
				return nil, errSQL
			}
			break
		}
		var row []sqlVal
		for {
			v, err := l.value()
			if err != nil {
				return nil, err
			}
			row = append(row, v)
			if l.eat(',') {
				continue
			}
			if l.eat(')') {
				break
			}
			return nil, errSQL
		}
		rows = append(rows, row)
		if !l.eat(',') {
			break
		}
	}
	l.eat(';')
	return rows, nil
}

// parseInserts reads a file made only of INSERT INTO t (cols) VALUES (...); statements, anything else is refused
func parseInserts(s string) ([]sqlInsert, error) {
	l := &sqlLexer{s: s}
	var out []sqlInsert
	for {
		l.space()
		if l.i >= len(l.s) {
			return out, nil
		}
		if !l.word("INSERT") || !l.word("INTO") {
			return nil, errSQL
		}
		table, err := l.ident()
		if err != nil {
			return nil, err
		}
		if !l.eat('(') {
			return nil, errSQL
		}
		var cols []string
		for {
			c, err := l.ident()
			if err != nil {
				return nil, err
			}
			cols = append(cols, c)
			if l.eat(',') {
				continue
			}
			if l.eat(')') {
				break
			}
			return nil, errSQL
		}
		if !l.word("VALUES") {
			return nil, errSQL
		}
		rows, err := l.tuples()
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if len(r) != len(cols) {
				return nil, errSQL
			}
		}
		out = append(out, sqlInsert{table: table, cols: cols, rows: rows})
	}
}

// parseTuples reads bare (v, ...) rows, sites.sql has no INSERT line
func parseTuples(s string) ([][]sqlVal, error) {
	l := &sqlLexer{s: s}
	l.space()
	if l.i >= len(l.s) || l.s[l.i] == ';' {
		return nil, nil
	}
	return l.tuples()
}

// buildInsert writes the row back with only columns the table really has, set overrides or adds values
func buildInsert(table string, cols []string, row []sqlVal, allowed map[string]bool, set map[string]sqlVal) string {
	var names, vals []string
	seen := map[string]bool{}
	for i, c := range cols {
		lc := strings.ToLower(c)
		if !allowed[lc] || seen[lc] {
			continue
		}
		seen[lc] = true
		v := row[i]
		if o, ok := set[lc]; ok {
			v = o
		}
		names = append(names, "`"+lc+"`")
		vals = append(vals, v.SQL())
	}
	for c, v := range set {
		if !seen[c] && allowed[c] {
			names = append(names, "`"+c+"`")
			vals = append(vals, v.SQL())
		}
	}
	return "INSERT INTO `" + table + "` (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(vals, ", ") + ");"
}

// nullWords turns 'NULL' strings back into NULL, the backup writes mariadb's NULL inside quotes
func nullWords(row []sqlVal) []sqlVal {
	out := make([]sqlVal, len(row))
	for i, v := range row {
		if !v.null && !v.num && v.s == "NULL" {
			v = sqlVal{null: true}
		}
		out[i] = v
	}
	return out
}
