// ##############################################################################
// Script Name: internal/phplisten/depends_test.go
// Description: Tests for the php-fpm entry in depends_on of the webservers.
// Usage: go test ./internal/phplisten
// Author: Stefan Pejcic
// Created: 18.12.2026
// Last Modified: 18.12.2026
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

package phplisten

import (
	"strings"
	"testing"
)

const dependsBase = `services:
  nginx:
    image: nginx
    depends_on:
      - "php-fpm-${DEFAULT_PHP_VERSION:-8.2}"
    networks:
      - www

  varnish:
    depends_on:
      - "${WEB_SERVER:-nginx}"
  apache:
    image: httpd
    depends_on:
    - php-fpm-8.5
    - redis
  openresty:
    depends_on:
      php-fpm-8.5:
        condition: service_started
    image: openresty
networks:
  www:
`

const dependsNone = `services:
  nginx:
    image: nginx
    networks:
      - www

  varnish:
    depends_on:
      - "${WEB_SERVER:-nginx}"
  apache:
    image: httpd
    depends_on:
    - redis
  openresty:
    image: openresty
networks:
  www:
`

func TestDependsOnPHP(t *testing.T) {
	run := func(s string, want bool) (string, bool) {
		l, changed := dependsOnPHP(strings.Split(s, "\n"), want)
		return strings.Join(l, "\n"), changed
	}
	got, changed := run(dependsBase, false)
	if !changed || got != dependsNone {
		t.Errorf("remove, changed=%v:\n%s", changed, got)
	}
	if again, changed := run(got, false); changed || again != got {
		t.Error("removing twice changed the file")
	}
	// 4 spaces like a yaml dumper writes it
	four := "services:\n    apache:\n        depends_on:\n            - php-fpm-8.5\n        image: httpd\n    redis:\n        image: redis\n"
	if got, _ := run(four, false); got != strings.Replace(four, "        depends_on:\n            - php-fpm-8.5\n", "", 1) {
		t.Errorf("4 spaces:\n%s", got)
	}
	one := "services:\n  nginx:\n    image: nginx\n\n  redis:\n    image: redis\n"
	added, changed := run(one, true)
	if !changed || !strings.Contains(added, "    image: nginx\n    depends_on:\n      - \"php-fpm-${DEFAULT_PHP_VERSION:-8.2}\"\n\n  redis:") {
		t.Errorf("add:\n%s", added)
	}
	if _, changed := run(added, true); changed {
		t.Error("adding twice changed the file")
	}
}
