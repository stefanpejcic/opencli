// ##############################################################################
// Script Name: internal/commands/websites/update_test.go
// Description: Tests for websites-update
// Usage: go test ./internal/commands/websites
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
	"testing"

	"opencli/internal/sh"
)

func TestUpdateDocroot(t *testing.T) {
	for _, c := range []struct{ docroot, site, want string }{
		{"/var/www/html/a.com", "a.com", "/var/www/html/a.com"},
		{"/var/www/html/a.com/", "a.com/blog", "/var/www/html/a.com/blog"},
		{"/var/www/html/a.com", "a.com/../b.com", ""},
		{"/etc", "a.com", ""},
		{"/var/www/html2", "a.com", ""},
	} {
		got, err := updateDocroot(c.docroot, c.site)
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%s %s: got %q, %v", c.docroot, c.site, got, err)
		}
	}
}

func TestPHPContainer(t *testing.T) {
	for _, c := range []struct {
		env           []string
		version, want string
	}{
		{[]string{`WEB_SERVER="nginx"`, `DEFAULT_PHP_VERSION="8.4"`}, "8.1", "php-fpm-8.1"},
		{[]string{`WEB_SERVER="nginx"`, `DEFAULT_PHP_VERSION="8.4"`}, "", "php-fpm-8.4"},
		{[]string{`WEB_SERVER="openlitespeed"`}, "8.1", "openlitespeed"},
		{[]string{"WEB_SERVER=litespeed --privileged"}, "", ""},
		{nil, "8.1 x", ""},
	} {
		got, err := phpContainer(c.env, c.version)
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%v %q: got %q, %v", c.env, c.version, got, err)
		}
	}
}

func TestUpdateError(t *testing.T) {
	exit := errors.New("exit status 1")
	for _, c := range []struct {
		out  string
		err  error
		want string
	}{
		{"PHP Warning: x\nError: Could not create directory.\nmore", exit, "Could not create directory."},
		{"something broke\n\n", exit, "something broke"},
		{"", exit, "exit status 1"},
		{"Downloading", sh.ErrTimeout, "the update took too long and was stopped"},
	} {
		if got := updateError(c.out, c.err).Error(); got != c.want {
			t.Errorf("%q: got %q", c.out, got)
		}
	}
}
