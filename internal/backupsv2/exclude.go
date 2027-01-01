// ##############################################################################
// Script Name: internal/backupsv2/exclude.go
// Description: Lists the files the old exclude regexp skips, in the form restic takes.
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
	"bufio"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
)

var resticEscape = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `$`, `$$`)

// WriteExcludes writes every file under root that re matches, as restic sees it under prefix. Restic has no regexps, only globs.
// A name restic can't read from a list is left out, so it's backed up rather than lost
func WriteExcludes(w io.Writer, root, prefix string, re *regexp.Regexp) (int, error) {
	if re == nil {
		return 0, nil
	}
	n, out := 0, bufio.NewWriter(w)
	// the root can be a link to an open folder
	top := root + "/."
	err := filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
		// files come and go on a live site
		if err != nil {
			if p == top {
				return err
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		name := prefix + strings.TrimPrefix(p, root)
		if !re.MatchString(name) || strings.ContainsAny(name, "\n\r") || name != strings.TrimSpace(name) {
			return nil
		}
		n++
		_, err = out.WriteString(resticEscape.Replace(name) + "\n")
		return err
	})
	if e := out.Flush(); err == nil {
		err = e
	}
	return n, err
}
